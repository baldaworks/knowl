package llmstxt

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

const snapshotVersion = 1

type getter interface {
	Get(ctx context.Context, raw, origin string, allowed []string, limit int64, budget *Budget, headers http.Header) (Response, error)
}

type Adapter struct {
	root     string
	client   getter
	pageSize int
}

func NewAdapter(root string, client *Client) *Adapter {
	if client == nil {
		client = NewClient()
	}
	return &Adapter{root: root, client: client, pageSize: 256}
}

type snapshot struct {
	Version        int                `json:"version"`
	Digest         string             `json:"digest"`
	ManifestDigest string             `json:"manifest_digest"`
	Documents      []snapshotDocument `json:"documents"`
}
type snapshotDocument struct {
	Ref                         knowl.DocumentRef `json:"ref"`
	Title, URI, MediaType, Blob string
}
type cursor struct {
	Version  int    `json:"version"`
	Snapshot string `json:"snapshot"`
	Offset   int    `json:"offset"`
}
type cacheMeta struct {
	URL, FinalURL, MediaType, ETag, LastModified, Blob, BodyDigest string
}

func (a *Adapter) PrepareSnapshot(ctx context.Context, source knowl.Source, _ string) (app.SnapshotPreparation, error) {
	if source.Type != knowl.SourceTypeLLMSTxt || source.Config.LLMSTxt == nil || a.root == "" {
		return app.SnapshotPreparation{}, app.ErrSourceInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, ScanTimeout)
	defer cancel()
	config := source.Config.LLMSTxt
	budget := NewBudget(TotalLimit)
	manifest, err := a.fetchManifest(ctx, config.URL, config.URL, config.AllowedHosts, budget)
	if err != nil {
		return app.SnapshotPreparation{}, err
	}
	entries, err := ParseManifest(manifest.Body, manifest.URL.String(), source.Sync.MaxDocuments)
	if err != nil {
		return app.SnapshotPreparation{}, err
	}
	documents, cacheWrites, err := a.fetchDocuments(ctx, source.ID, entries, config.URL, config.AllowedHosts, budget)
	if err != nil {
		return app.SnapshotPreparation{}, err
	}
	verified, err := a.fetchManifest(ctx, config.URL, config.URL, config.AllowedHosts, budget)
	if err != nil {
		return app.SnapshotPreparation{}, err
	}
	firstDigest, secondDigest := sha256.Sum256(manifest.Body), sha256.Sum256(verified.Body)
	if firstDigest != secondDigest {
		return app.SnapshotPreparation{}, fail(ClassUnstableSnapshot, nil)
	}
	for _, candidate := range cacheWrites {
		if candidate.response.URL != nil {
			if err := a.writeCache(source.ID, candidate.raw, candidate.response); err != nil {
				return app.SnapshotPreparation{}, err
			}
		}
	}
	snap, err := a.publish(source.ID, firstDigest, documents)
	if err != nil {
		return app.SnapshotPreparation{}, err
	}
	token, err := encodeCursor(cursor{Version: snapshotVersion, Snapshot: snap.Digest})
	if err != nil {
		return app.SnapshotPreparation{}, err
	}
	return app.SnapshotPreparation{PageToken: token, Checkpoint: snap.Digest}, nil
}

type cacheCandidate struct {
	raw      string
	response Response
}

func (a *Adapter) fetchDocuments(ctx context.Context, sourceID knowl.SourceID, entries []Entry, origin string, allowed []string, budget *Budget) ([]knowl.Document, []cacheCandidate, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	documents := make([]knowl.Document, len(entries))
	cacheWrites := make([]cacheCandidate, len(entries))
	jobs := make(chan int)
	var workers sync.WaitGroup
	var failure error
	var failureOnce sync.Once
	worker := func() {
		defer workers.Done()
		for index := range jobs {
			response, shouldCache, err := a.fetchDocument(ctx, sourceID, entries[index], origin, allowed, budget)
			if err == nil {
				documents[index], err = DocumentFrom(entries[index], response)
				if shouldCache {
					cacheWrites[index] = cacheCandidate{raw: entries[index].URL, response: response}
				}
			}
			if err != nil {
				failureOnce.Do(func() { failure = err; cancel() })
				return
			}
		}
	}
	count := min(MaxConcurrency, len(entries))
	workers.Add(count)
	for range count {
		go worker()
	}
sendLoop:
	for index := range entries {
		select {
		case jobs <- index:
		case <-ctx.Done():
			break sendLoop
		}
	}
	close(jobs)
	workers.Wait()
	if failure != nil {
		return nil, nil, failure
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	seen := make(map[knowl.DocumentID]struct{}, len(documents))
	for _, document := range documents {
		if _, duplicate := seen[document.ExternalID]; duplicate {
			return nil, nil, fail(ClassInvalidManifest, nil)
		}
		seen[document.ExternalID] = struct{}{}
	}
	return documents, cacheWrites, nil
}

func (a *Adapter) List(ctx context.Context, source knowl.Source, pageToken string) (knowl.DocumentPage, error) {
	if err := ctx.Err(); err != nil {
		return knowl.DocumentPage{}, err
	}
	if pageToken == "" {
		prepared, err := a.PrepareSnapshot(ctx, source, "")
		if err != nil {
			return knowl.DocumentPage{}, err
		}
		pageToken = prepared.PageToken
	}
	c, err := decodeCursor(pageToken)
	if err != nil {
		return knowl.DocumentPage{}, err
	}
	snap, err := a.load(source.ID, c.Snapshot)
	if err != nil {
		return knowl.DocumentPage{}, err
	}
	if c.Offset < 0 || c.Offset > len(snap.Documents) {
		return knowl.DocumentPage{}, app.ErrSourceInvalid
	}
	end := min(c.Offset+a.pageSize, len(snap.Documents))
	page := knowl.DocumentPage{Documents: make([]knowl.DocumentRef, end-c.Offset)}
	for i := c.Offset; i < end; i++ {
		page.Documents[i-c.Offset] = snap.Documents[i].Ref
	}
	if end < len(snap.Documents) {
		page.NextPageToken, err = encodeCursor(cursor{Version: snapshotVersion, Snapshot: c.Snapshot, Offset: end})
	}
	return page, err
}

func (a *Adapter) Fetch(ctx context.Context, source knowl.Source, ref knowl.DocumentRef) (knowl.Document, error) {
	if err := ctx.Err(); err != nil {
		return knowl.Document{}, err
	}
	snapshotID := ref.Metadata["snapshot"]
	snap, err := a.load(source.ID, snapshotID)
	if err != nil {
		return knowl.Document{}, err
	}
	for _, item := range snap.Documents {
		if item.Ref.ExternalID == ref.ExternalID && item.Ref.Revision == ref.Revision {
			body, readErr := os.ReadFile(filepath.Join(a.snapshotDir(source.ID, snapshotID), item.Blob))
			if readErr != nil {
				return knowl.Document{}, readErr
			}
			return knowl.Document{DocumentRef: item.Ref, Title: item.Title, URI: item.URI, MediaType: item.MediaType, Content: body}, nil
		}
	}
	return knowl.Document{}, app.ErrSourceNotFound
}

func (a *Adapter) fetchManifest(ctx context.Context, raw, origin string, allowed []string, budget *Budget) (Response, error) {
	response, err := a.client.Get(ctx, raw, origin, allowed, ManifestLimit, budget, http.Header{"Accept": {"text/markdown, text/plain;q=0.9"}, "Accept-Encoding": {"identity"}})
	if err != nil {
		return Response{}, err
	}
	media, _, parseErr := mime.ParseMediaType(response.Header.Get(headerContentType))
	if parseErr != nil || (media != mediaMarkdown && media != mediaPlain) {
		return Response{}, fail(ClassInvalidManifest, parseErr)
	}
	return response, nil
}

func (a *Adapter) fetchDocument(ctx context.Context, sourceID knowl.SourceID, entry Entry, origin string, allowed []string, budget *Budget) (Response, bool, error) {
	headers := make(http.Header)
	meta, body, cacheErr := a.readCache(sourceID, entry.URL)
	if cacheErr != nil {
		return Response{}, false, fail(ClassHTTPTransient, cacheErr)
	}
	if meta.ETag != "" {
		headers.Set("If-None-Match", meta.ETag)
	}
	if meta.LastModified != "" {
		headers.Set("If-Modified-Since", meta.LastModified)
	}
	response, err := fetchRepresentationConditional(ctx, a.client, entry, origin, allowed, budget, meta.FinalURL, headers)
	if err != nil {
		return Response{}, false, err
	}
	if response.Status == http.StatusNotModified {
		if meta.FinalURL == "" || response.URL == nil || response.URL.String() != meta.FinalURL {
			return Response{}, false, fail(ClassHTTPTransient, nil)
		}
		parsed, parseErr := url.Parse(meta.FinalURL)
		if parseErr != nil || parsed.Scheme != schemeHTTPS || parsed.Host == "" {
			return Response{}, false, fail(ClassHTTPTransient, nil)
		}
		return Response{URL: parsed, Status: http.StatusOK, Header: http.Header{headerContentType: {meta.MediaType}}, Body: body}, false, nil
	}
	return response, true, nil
}

func (a *Adapter) publish(sourceID knowl.SourceID, manifestDigest [32]byte, documents []knowl.Document) (snapshot, error) {
	sort.Slice(documents, func(i, j int) bool { return documents[i].URI < documents[j].URI })
	hash := sha256.New()
	hash.Write(manifestDigest[:])
	for _, document := range documents {
		hash.Write([]byte(document.URI))
		hash.Write([]byte(document.Revision))
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	dir := a.snapshotDir(sourceID, digest)
	if existing, err := a.load(sourceID, digest); err == nil {
		return existing, nil
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return snapshot{}, err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dir), ".snapshot-")
	if err != nil {
		return snapshot{}, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	snap := snapshot{Version: snapshotVersion, Digest: digest, ManifestDigest: hex.EncodeToString(manifestDigest[:]), Documents: make([]snapshotDocument, 0, len(documents))}
	for index, document := range documents {
		blob := fmt.Sprintf("%05d.md", index)
		if err := os.WriteFile(filepath.Join(tmp, blob), document.Content, 0o600); err != nil {
			return snapshot{}, err
		}
		document.Metadata["snapshot"] = digest
		snap.Documents = append(snap.Documents, snapshotDocument{Ref: document.DocumentRef, Title: document.Title, URI: document.URI, MediaType: document.MediaType, Blob: blob})
	}
	encoded, _ := json.Marshal(snap)
	if err := os.WriteFile(filepath.Join(tmp, "snapshot.json"), encoded, 0o600); err != nil {
		return snapshot{}, err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return snapshot{}, err
	}
	if err := os.Rename(tmp, dir); err != nil && !errors.Is(err, os.ErrExist) {
		return snapshot{}, err
	}
	return snap, nil
}

func (a *Adapter) snapshotDir(sourceID knowl.SourceID, digest string) string {
	return filepath.Join(a.root, string(sourceID), "snapshots", digest)
}
func (a *Adapter) load(sourceID knowl.SourceID, digest string) (snapshot, error) {
	if len(digest) != 64 {
		return snapshot{}, app.ErrSourceInvalid
	}
	body, err := os.ReadFile(filepath.Join(a.snapshotDir(sourceID, digest), "snapshot.json"))
	if err != nil {
		return snapshot{}, err
	}
	var snap snapshot
	if json.Unmarshal(body, &snap) != nil || snap.Version != snapshotVersion || snap.Digest != digest {
		return snapshot{}, app.ErrSourceInvalid
	}
	return snap, nil
}
func encodeCursor(value cursor) (string, error) {
	body, err := json.Marshal(value)
	return base64.RawURLEncoding.EncodeToString(body), err
}
func decodeCursor(token string) (cursor, error) {
	body, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return cursor{}, app.ErrSourceInvalid
	}
	var value cursor
	if json.Unmarshal(body, &value) != nil || value.Version != snapshotVersion || len(value.Snapshot) != 64 {
		return cursor{}, app.ErrSourceInvalid
	}
	return value, nil
}

func (a *Adapter) cacheDir(sourceID knowl.SourceID, raw string) string {
	digest := sha256.Sum256([]byte(raw))
	return filepath.Join(a.root, string(sourceID), "http-cache", hex.EncodeToString(digest[:]))
}
func (a *Adapter) readCache(sourceID knowl.SourceID, raw string) (cacheMeta, []byte, error) {
	dir := a.cacheDir(sourceID, raw)
	data, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if _, statErr := os.Stat(dir); errors.Is(statErr, os.ErrNotExist) {
				return cacheMeta{}, nil, nil
			}
		}
		return cacheMeta{}, nil, app.ErrSourceInvalid
	}
	var meta cacheMeta
	if json.Unmarshal(data, &meta) != nil || meta.URL != raw || meta.FinalURL == "" || meta.BodyDigest == "" || meta.Blob != meta.BodyDigest+".md" {
		return cacheMeta{}, nil, app.ErrSourceInvalid
	}
	finalURL, parseErr := url.Parse(meta.FinalURL)
	if parseErr != nil || finalURL.Scheme != schemeHTTPS || finalURL.Host == "" || finalURL.User != nil || finalURL.Fragment != "" {
		return cacheMeta{}, nil, app.ErrSourceInvalid
	}
	digestBytes, decodeErr := hex.DecodeString(meta.BodyDigest)
	if decodeErr != nil || len(digestBytes) != sha256.Size {
		return cacheMeta{}, nil, app.ErrSourceInvalid
	}
	body, err := os.ReadFile(filepath.Join(dir, meta.Blob))
	if err != nil {
		return cacheMeta{}, nil, app.ErrSourceInvalid
	}
	bodyDigest := sha256.Sum256(body)
	if !equalDigest(bodyDigest[:], digestBytes) {
		return cacheMeta{}, nil, app.ErrSourceInvalid
	}
	media, _, mediaErr := mime.ParseMediaType(meta.MediaType)
	if mediaErr != nil || (media != mediaMarkdown && media != mediaPlain) {
		return cacheMeta{}, nil, app.ErrSourceInvalid
	}
	return meta, body, nil
}
func (a *Adapter) writeCache(sourceID knowl.SourceID, raw string, response Response) error {
	dir := a.cacheDir(sourceID, raw)
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dir), ".cache-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	bodyDigest := sha256.Sum256(response.Body)
	blob := hex.EncodeToString(bodyDigest[:]) + ".md"
	if err := os.WriteFile(filepath.Join(tmp, blob), response.Body, 0o600); err != nil {
		return err
	}
	meta := cacheMeta{URL: raw, FinalURL: response.URL.String(), MediaType: response.Header.Get(headerContentType), ETag: response.Header.Get("ETag"), LastModified: response.Header.Get("Last-Modified"), Blob: blob, BodyDigest: hex.EncodeToString(bodyDigest[:])}
	encoded, _ := json.Marshal(meta)
	if err := os.WriteFile(filepath.Join(tmp, "meta.json"), encoded, 0o600); err != nil {
		return err
	}
	_ = os.RemoveAll(dir)
	return os.Rename(tmp, dir)
}

func equalDigest(left, right []byte) bool {
	if len(left) != len(right) {
		return false
	}
	var difference byte
	for index := range left {
		difference |= left[index] ^ right[index]
	}
	return difference == 0
}

var _ app.SourceAdapter = (*Adapter)(nil)
var _ app.SnapshotSourceAdapter = (*Adapter)(nil)

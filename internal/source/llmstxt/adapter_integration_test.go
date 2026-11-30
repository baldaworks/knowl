package llmstxt

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	types "github.com/baldaworks/knowl/pkg/knowl/types"
)

type conditionalSite struct {
	mu                   sync.Mutex
	manifest             string
	body                 []byte
	forceNotModified     bool
	entryCalls           int
	articleCalls         int
	articleBodyWrites    int
	entryIfNoneMatch     string
	entryIfModifiedSince string
	lastIfNoneMatch      string
	lastIfModifiedSince  string
}

func (site *conditionalSite) serveHTTP(writer http.ResponseWriter, request *http.Request) {
	site.mu.Lock()
	defer site.mu.Unlock()
	switch request.URL.Path {
	case "/llms.txt":
		writer.Header().Set(headerContentType, mediaMarkdown)
		_, _ = writer.Write([]byte(site.manifest))
	case "/entry":
		site.entryCalls++
		site.entryIfNoneMatch = request.Header.Get("If-None-Match")
		site.entryIfModifiedSince = request.Header.Get("If-Modified-Since")
		writer.Header().Set(headerContentType, "text/html")
		_, _ = writer.Write([]byte(`<html><head><link rel="alternate" type="text/markdown" href="/entry.md"></head></html>`))
	case "/entry.md":
		site.articleCalls++
		site.lastIfNoneMatch = request.Header.Get("If-None-Match")
		site.lastIfModifiedSince = request.Header.Get("If-Modified-Since")
		if site.forceNotModified || (site.lastIfNoneMatch == `"article-v1"` && site.lastIfModifiedSince == "Mon, 30 Nov 2026 12:00:00 GMT") {
			writer.WriteHeader(http.StatusNotModified)
			return
		}
		writer.Header().Set(headerContentType, mediaMarkdown)
		writer.Header().Set("ETag", `"article-v1"`)
		writer.Header().Set("Last-Modified", "Mon, 30 Nov 2026 12:00:00 GMT")
		site.articleBodyWrites += len(site.body)
		_, _ = writer.Write(site.body)
	default:
		http.NotFound(writer, request)
	}
}

func newConditionalAdapter(t *testing.T) (*Adapter, types.Source, *conditionalSite, string) {
	t.Helper()
	site := &conditionalSite{manifest: "## Docs\n- [Entry](entry)\n", body: []byte("---\ntitle: Entry\n---\n# Accepted bytes\n")}
	certificate, leaf := newTLSCertificate(t, tlsFixtureHost)
	server := httptest.NewUnstartedServer(http.HandlerFunc(site.serveHTTP))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	serverURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	hostURL := "https://" + net.JoinHostPort(tlsFixtureHost, serverURL.Port())
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	client := &Client{
		Resolver: resolverFunc(func(_ context.Context, host string) ([]net.IPAddr, error) {
			if host != tlsFixtureHost {
				return nil, errors.New("unexpected host")
			}
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		}),
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		},
		TLSConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		Timeout:   time.Second,
	}
	root := t.TempDir()
	source := types.Source{
		ID: "conditional", Type: types.SourceTypeLLMSTxt,
		Config: types.SourceConfig{LLMSTxt: &types.LLMSTxtSourceConfig{URL: hostURL + "/llms.txt"}},
		Sync:   types.SourceSyncPolicy{MaxDocuments: 10},
	}
	return NewAdapter(root, client), source, site, root
}

func snapshotDocumentContent(t *testing.T, adapter *Adapter, source types.Source, prepared app.SnapshotPreparation) types.Document {
	t.Helper()
	page, err := adapter.List(t.Context(), source, prepared.PageToken)
	if err != nil || len(page.Documents) != 1 {
		t.Fatalf("list documents=%d error=%v", len(page.Documents), err)
	}
	document, err := adapter.Fetch(t.Context(), source, page.Documents[0])
	if err != nil {
		t.Fatal(err)
	}
	return document
}

func TestAdapterConditionalCachePersistsAcrossRestartAndAlternate(t *testing.T) {
	adapter, source, site, root := newConditionalAdapter(t)
	first, err := adapter.PrepareSnapshot(t.Context(), source, "")
	if err != nil {
		t.Fatal(err)
	}
	firstDocument := snapshotDocumentContent(t, adapter, source, first)

	restarted := NewAdapter(root, adapter.client.(*Client))
	second, err := restarted.PrepareSnapshot(t.Context(), source, "")
	if err != nil {
		t.Fatal(err)
	}
	secondDocument := snapshotDocumentContent(t, restarted, source, second)

	site.mu.Lock()
	entryCalls, articleCalls := site.entryCalls, site.articleCalls
	bodyWrites := site.articleBodyWrites
	ifNoneMatch, ifModifiedSince := site.lastIfNoneMatch, site.lastIfModifiedSince
	entryIfNoneMatch, entryIfModifiedSince := site.entryIfNoneMatch, site.entryIfModifiedSince
	site.mu.Unlock()
	if first.Checkpoint != second.Checkpoint || firstDocument.Revision != secondDocument.Revision {
		t.Fatalf("revision drift: first=%q/%q second=%q/%q", first.Checkpoint, firstDocument.Revision, second.Checkpoint, secondDocument.Revision)
	}
	if string(firstDocument.Content) != string(site.body) || string(secondDocument.Content) != string(site.body) {
		t.Fatal("304 did not reuse byte-exact accepted content")
	}
	if firstDocument.URI != source.Config.LLMSTxt.URL[:len(source.Config.LLMSTxt.URL)-len("llms.txt")]+"entry.md" || secondDocument.URI != firstDocument.URI {
		t.Fatalf("alternate canonical URI first=%q second=%q", firstDocument.URI, secondDocument.URI)
	}
	if entryCalls != 2 || articleCalls != 2 || bodyWrites != len(site.body) {
		t.Fatalf("entry_calls=%d article_calls=%d network_body_bytes=%d", entryCalls, articleCalls, bodyWrites)
	}
	if ifNoneMatch != `"article-v1"` || ifModifiedSince != "Mon, 30 Nov 2026 12:00:00 GMT" {
		t.Fatalf("conditional headers etag=%q modified=%q", ifNoneMatch, ifModifiedSince)
	}
	if entryIfNoneMatch != "" || entryIfModifiedSince != "" {
		t.Fatalf("alternate validators leaked to canonical entry: etag=%q modified=%q", entryIfNoneMatch, entryIfModifiedSince)
	}
}

func TestAdapterConditionalCacheFailsClosed(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(t *testing.T, adapter *Adapter, source types.Source, site *conditionalSite)
	}{
		{name: "missing blob", mutate: func(t *testing.T, adapter *Adapter, source types.Source, _ *conditionalSite) {
			meta, _, err := adapter.readCache(source.ID, adapterEntryURL(source))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(adapter.cacheDir(source.ID, adapterEntryURL(source)), meta.Blob)); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "corrupt blob", mutate: func(t *testing.T, adapter *Adapter, source types.Source, _ *conditionalSite) {
			meta, _, err := adapter.readCache(source.ID, adapterEntryURL(source))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(adapter.cacheDir(source.ID, adapterEntryURL(source)), meta.Blob), []byte("corrupt"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "missing metadata", mutate: func(t *testing.T, adapter *Adapter, source types.Source, _ *conditionalSite) {
			if err := os.Remove(filepath.Join(adapter.cacheDir(source.ID, adapterEntryURL(source)), "meta.json")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "corrupt metadata", mutate: func(t *testing.T, adapter *Adapter, source types.Source, _ *conditionalSite) {
			if err := os.WriteFile(filepath.Join(adapter.cacheDir(source.ID, adapterEntryURL(source)), "meta.json"), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "mismatched metadata", mutate: func(t *testing.T, adapter *Adapter, source types.Source, _ *conditionalSite) {
			dir := adapter.cacheDir(source.ID, adapterEntryURL(source))
			data, err := os.ReadFile(filepath.Join(dir, "meta.json"))
			if err != nil {
				t.Fatal(err)
			}
			var meta cacheMeta
			if err := json.Unmarshal(data, &meta); err != nil {
				t.Fatal(err)
			}
			if meta.BodyDigest[0] == '0' {
				meta.BodyDigest = "1" + meta.BodyDigest[1:]
			} else {
				meta.BodyDigest = "0" + meta.BodyDigest[1:]
			}
			encoded, _ := json.Marshal(meta)
			if err := os.WriteFile(filepath.Join(dir, "meta.json"), encoded, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "missing cache and unsolicited 304", mutate: func(t *testing.T, adapter *Adapter, source types.Source, site *conditionalSite) {
			if err := os.RemoveAll(adapter.cacheDir(source.ID, adapterEntryURL(source))); err != nil {
				t.Fatal(err)
			}
			site.mu.Lock()
			site.forceNotModified = true
			site.mu.Unlock()
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			adapter, source, site, _ := newConditionalAdapter(t)
			if _, err := adapter.PrepareSnapshot(t.Context(), source, ""); err != nil {
				t.Fatal(err)
			}
			test.mutate(t, adapter, source, site)
			if _, err := adapter.PrepareSnapshot(t.Context(), source, ""); err == nil {
				t.Fatal("corrupt or missing cache was accepted")
			}
		})
	}
}

func adapterEntryURL(source types.Source) string {
	base, _ := url.Parse(source.Config.LLMSTxt.URL)
	return base.ResolveReference(&url.URL{Path: "/entry"}).String()
}

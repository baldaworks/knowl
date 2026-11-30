package llmstxt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"mime"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/parser"
	"golang.org/x/net/html"
)

const acceptMarkdown = "text/markdown, text/plain;q=0.9, text/html;q=0.5"

type Entry struct{ URL, Title string }

// ParseManifest extracts only links nested in list items under H2 sections.
func ParseManifest(body []byte, manifestURL string, maxDocuments int) ([]Entry, error) {
	if len(body) > int(ManifestLimit) || !utf8.Valid(body) || maxDocuments < 1 {
		return nil, fail(ClassInvalidManifest, nil)
	}
	base, err := url.Parse(manifestURL)
	if err != nil {
		return nil, fail(ClassInvalidManifest, err)
	}
	if declared, found, err := declaredBaseURL(body); err != nil {
		return nil, err
	} else if found {
		base = declared
	}
	tree := parser.New().Parse(body)
	inH2 := false
	entries := map[string]Entry{}
	err = ast.Walk(tree, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		if heading, ok := node.(*ast.Heading); ok {
			inH2 = heading.Level == 2
			return ast.WalkContinue, nil
		}
		link, ok := node.(*ast.Link)
		if !ok || !inH2 || !insideListItem(node) {
			return ast.WalkContinue, nil
		}
		reference, parseErr := url.Parse(link.Destination.Value(body))
		if parseErr != nil {
			return ast.WalkStop, fail(ClassInvalidManifest, parseErr)
		}
		resolved := base.ResolveReference(reference)
		canonical, canonicalErr := canonicalResourceURL(resolved)
		if canonicalErr != nil {
			return ast.WalkStop, canonicalErr
		}
		if path.Base(resolved.Path) == "llms-full.txt" {
			return ast.WalkSkipChildren, nil
		}
		title := strings.TrimSpace(nodeText(link, body))
		if title == "" {
			title = path.Base(resolved.Path)
		}
		candidate := Entry{URL: canonical, Title: title}
		if old, exists := entries[canonical]; !exists || candidate.Title < old.Title {
			entries[canonical] = candidate
		}
		return ast.WalkSkipChildren, nil
	})
	if err != nil {
		return nil, err
	}
	if len(entries) > maxDocuments {
		return nil, fail(ClassLimit, nil)
	}
	result := make([]Entry, 0, len(entries))
	for _, entry := range entries {
		result = append(result, entry)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].URL < result[j].URL })
	return result, nil
}

func declaredBaseURL(body []byte) (*url.URL, bool, error) {
	var found *url.URL
	for _, line := range bytes.Split(body, []byte{'\n'}) {
		value := strings.TrimSpace(string(line))
		if !strings.HasPrefix(strings.ToLower(value), "base url:") {
			continue
		}
		parsed, err := url.Parse(strings.TrimSpace(value[len("Base URL:"):]))
		if err != nil || parsed.Scheme != schemeHTTPS || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" || found != nil {
			return nil, false, fail(ClassInvalidManifest, err)
		}
		found = parsed
	}
	return found, found != nil, nil
}

func insideListItem(node ast.Node) bool {
	for parent := node.Parent(); parent != nil; parent = parent.Parent() {
		if _, ok := parent.(*ast.ListItem); ok {
			return true
		}
		if _, ok := parent.(*ast.Heading); ok {
			return false
		}
	}
	return false
}

func nodeText(node ast.Node, source []byte) string {
	var out strings.Builder
	_ = ast.Walk(node, func(child ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering {
			if text, ok := child.(*ast.Text); ok {
				out.Write(text.Value.Bytes(source))
			}
		}
		return ast.WalkContinue, nil
	})
	return out.String()
}

func canonicalResourceURL(value *url.URL) (string, error) {
	if value == nil || value.Scheme != schemeHTTPS || value.Host == "" || value.User != nil {
		return "", fail(ClassForbiddenTarget, nil)
	}
	value = cloneURL(value)
	value.Fragment = ""
	value.Scheme = schemeHTTPS
	host, hostErr := canonicalHostname(value.Hostname())
	if hostErr != nil || netIP(host) {
		return "", fail(ClassForbiddenTarget, nil)
	}
	port := value.Port()
	value.Host = host
	if port != "" && port != "443" {
		value.Host = host + ":" + port
	}
	value.Path = path.Clean("/" + value.Path)
	value.RawPath = ""
	return value.String(), nil
}

func cloneURL(value *url.URL) *url.URL { cloned := *value; return &cloned }
func netIP(host string) bool {
	return strings.Contains(host, ":") || (host != "" && strings.Count(host, ".") == 3 && func() bool {
		for _, part := range strings.Split(host, ".") {
			if part == "" {
				return false
			}
			for _, r := range part {
				if r < '0' || r > '9' {
					return false
				}
			}
		}
		return true
	}())
}

// FetchRepresentation retrieves exact UTF-8 Markdown/plain bytes, following one HTML-declared Markdown alternate.
func FetchRepresentation(ctx context.Context, client getter, entry Entry, origin string, allowed []string, budget *Budget, validators http.Header) (Response, error) {
	return fetchRepresentationConditional(ctx, client, entry, origin, allowed, budget, entry.URL, validators)
}

func fetchRepresentationConditional(ctx context.Context, client getter, entry Entry, origin string, allowed []string, budget *Budget, validatorURL string, validators http.Header) (Response, error) {
	headersFor := func(raw string) http.Header {
		var headers http.Header
		if raw == validatorURL {
			headers = validators.Clone()
		}
		if headers == nil {
			headers = make(http.Header)
		}
		headers.Set("Accept", acceptMarkdown)
		headers.Set("Accept-Encoding", "identity")
		return headers
	}
	response, err := client.Get(ctx, entry.URL, origin, allowed, DocumentLimit, budget, headersFor(entry.URL))
	if err != nil || response.Status == http.StatusNotModified {
		return response, err
	}
	media, _, parseErr := mime.ParseMediaType(response.Header.Get(headerContentType))
	if parseErr != nil {
		return Response{}, fail(ClassUnsupportedMedia, parseErr)
	}
	switch strings.ToLower(media) {
	case mediaMarkdown, mediaPlain:
		if !utf8.Valid(response.Body) {
			return Response{}, fail(ClassUnsupportedMedia, nil)
		}
		return response, nil
	case "text/html":
		alternate, altErr := markdownAlternateResponse(response)
		if altErr != nil {
			return Response{}, altErr
		}
		alt, getErr := client.Get(ctx, alternate, origin, allowed, DocumentLimit, budget, headersFor(alternate))
		if getErr != nil || alt.Status == http.StatusNotModified {
			return alt, getErr
		}
		altMedia, _, mediaErr := mime.ParseMediaType(alt.Header.Get(headerContentType))
		if mediaErr != nil || (altMedia != mediaMarkdown && altMedia != mediaPlain) || !utf8.Valid(alt.Body) {
			return Response{}, fail(ClassUnsupportedMedia, mediaErr)
		}
		return alt, nil
	default:
		return Response{}, fail(ClassUnsupportedMedia, nil)
	}
}

func markdownAlternateResponse(response Response) (string, error) {
	candidates := map[string]struct{}{}
	for _, value := range response.Header.Values("Link") {
		for _, item := range strings.Split(value, ",") {
			parts := strings.Split(item, ";")
			if len(parts) < 2 {
				continue
			}
			target := strings.Trim(strings.TrimSpace(parts[0]), "<>")
			attributes := strings.ToLower(strings.Join(parts[1:], ";"))
			if strings.Contains(attributes, `rel="alternate"`) && strings.Contains(attributes, `type="`+mediaMarkdown+`"`) {
				if ref, err := url.Parse(target); err == nil {
					candidates[response.URL.ResolveReference(ref).String()] = struct{}{}
				}
			}
		}
	}
	if fromHTML, err := markdownAlternate(response.URL, response.Body); err == nil {
		candidates[fromHTML] = struct{}{}
	}
	if len(candidates) != 1 {
		return "", fail(ClassUnsupportedMedia, nil)
	}
	for candidate := range candidates {
		return candidate, nil
	}
	panic("unreachable")
}

func markdownAlternate(base *url.URL, body []byte) (string, error) {
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return "", fail(ClassUnsupportedMedia, err)
	}
	set := map[string]struct{}{}
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.ElementNode && node.Data == "link" {
			attrs := map[string]string{}
			for _, attr := range node.Attr {
				attrs[strings.ToLower(attr.Key)] = attr.Val
			}
			if strings.Contains(strings.ToLower(attrs["rel"]), "alternate") && strings.EqualFold(attrs["type"], mediaMarkdown) {
				if ref, e := url.Parse(attrs["href"]); e == nil {
					set[base.ResolveReference(ref).String()] = struct{}{}
				}
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(doc)
	if len(set) != 1 {
		return "", fail(ClassUnsupportedMedia, nil)
	}
	for value := range set {
		return value, nil
	}
	panic("unreachable")
}

func DocumentFrom(entry Entry, response Response) (knowl.Document, error) {
	canonical, err := canonicalResourceURL(response.URL)
	if err != nil {
		return knowl.Document{}, err
	}
	digest := sha256.Sum256(response.Body)
	revision := hex.EncodeToString(digest[:])
	idDigest := sha256.Sum256([]byte(canonical))
	id := knowl.DocumentID("urls/" + hex.EncodeToString(idDigest[:]) + ".md")
	document := knowl.Document{DocumentRef: knowl.DocumentRef{ExternalID: id, Revision: revision, Path: string(id), Metadata: map[string]string{"url": canonical}}, Title: entry.Title, URI: canonical, MediaType: mediaMarkdown, Content: append([]byte(nil), response.Body...)}
	if app.ValidateDocument(document, int(DocumentLimit)) != nil {
		return knowl.Document{}, fail(ClassInvalidManifest, nil)
	}
	return document, nil
}

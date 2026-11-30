package llmstxt

import (
	"context"
	"net/http"
	"net/url"
	"sync"
	"testing"

	types "github.com/baldaworks/knowl/pkg/knowl/types"
)

type fakeGetter struct {
	responses map[string][]Response
	calls     map[string]int
	mu        sync.Mutex
}

func (f *fakeGetter) Get(_ context.Context, raw, _ string, _ []string, _ int64, _ *Budget, _ http.Header) (Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	index := f.calls[raw]
	f.calls[raw]++
	values := f.responses[raw]
	if index >= len(values) {
		index = len(values) - 1
	}
	return values[index], nil
}
func (f *fakeGetter) callCount(raw string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[raw]
}
func fakeResponse(raw, media, body string) Response {
	parsed, _ := url.Parse(raw)
	return Response{URL: parsed, Status: http.StatusOK, Header: http.Header{headerContentType: {media}, "ETag": {`"v1"`}}, Body: []byte(body)}
}

func TestAdapterPublishesImmutableSnapshot(t *testing.T) {
	manifestURL := "https://example.test/llms.txt"
	manifest := "## Docs\n- [A](a.md)\n- [B](b.md)\n- [All](llms-full.txt)\n"
	fake := &fakeGetter{calls: map[string]int{}, responses: map[string][]Response{
		manifestURL:                 {fakeResponse(manifestURL, "text/markdown", manifest), fakeResponse(manifestURL, "text/markdown", manifest)},
		"https://example.test/a.md": {fakeResponse("https://example.test/a.md", "text/markdown", "# A\n")},
		"https://example.test/b.md": {fakeResponse("https://example.test/b.md", "text/plain", "# B\n")},
	}}
	adapter := &Adapter{root: t.TempDir(), client: fake, pageSize: 1}
	source := types.Source{ID: "web", Type: types.SourceTypeLLMSTxt, Config: types.SourceConfig{LLMSTxt: &types.LLMSTxtSourceConfig{URL: manifestURL}}, Sync: types.SourceSyncPolicy{MaxDocuments: 10}}
	prepared, err := adapter.PrepareSnapshot(t.Context(), source, "")
	if err != nil {
		t.Fatal(err)
	}
	page, err := adapter.List(t.Context(), source, prepared.PageToken)
	if err != nil || len(page.Documents) != 1 || page.NextPageToken == "" {
		t.Fatalf("page=%+v error=%v", page, err)
	}
	second, err := adapter.List(t.Context(), source, page.NextPageToken)
	if err != nil || len(second.Documents) != 1 || second.NextPageToken != "" {
		t.Fatalf("second=%+v error=%v", second, err)
	}
	document, err := adapter.Fetch(t.Context(), source, page.Documents[0])
	if err != nil || string(document.Content) != "# A\n" {
		t.Fatalf("document=%+v error=%v", document, err)
	}
	if fake.callCount("https://example.test/llms-full.txt") != 0 {
		t.Fatal("aggregate was fetched")
	}
}

func TestAdapterRejectsManifestChange(t *testing.T) {
	manifestURL := "https://example.test/llms.txt"
	fake := &fakeGetter{calls: map[string]int{}, responses: map[string][]Response{
		manifestURL:                 {fakeResponse(manifestURL, "text/markdown", "## Docs\n- [A](a.md)\n"), fakeResponse(manifestURL, "text/markdown", "## Docs\n- [B](b.md)\n")},
		"https://example.test/a.md": {fakeResponse("https://example.test/a.md", "text/markdown", "# A\n")},
	}}
	adapter := &Adapter{root: t.TempDir(), client: fake, pageSize: 10}
	source := types.Source{ID: "web", Type: types.SourceTypeLLMSTxt, Config: types.SourceConfig{LLMSTxt: &types.LLMSTxtSourceConfig{URL: manifestURL}}, Sync: types.SourceSyncPolicy{MaxDocuments: 10}}
	if _, err := adapter.PrepareSnapshot(t.Context(), source, ""); err == nil {
		t.Fatal("expected unstable snapshot")
	}
	meta, body, err := adapter.readCache(source.ID, "https://example.test/a.md")
	if err != nil || meta.FinalURL != "" || body != nil {
		t.Fatalf("unstable scan populated reusable cache: meta=%+v body=%q error=%v", meta, body, err)
	}
}

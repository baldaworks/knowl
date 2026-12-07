package llmstxt

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"testing"
)

func TestOfflineWIKGFixtureHasEightyCanonicalPages(t *testing.T) {
	body, err := os.ReadFile("testdata/wi-kg.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Manifest  string                       `json:"manifest"`
		Pages     []struct{ URL, Body string } `json:"pages"`
		Aggregate string                       `json:"aggregate"`
	}
	if err := json.Unmarshal(body, &fixture); err != nil {
		t.Fatal(err)
	}
	entries, err := ParseManifest([]byte(fixture.Manifest), "https://wi.example.test/llms.txt", 80)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 80 || len(fixture.Pages) != 80 {
		t.Fatalf("entries=%d pages=%d", len(entries), len(fixture.Pages))
	}
	for index, entry := range entries {
		if entry.URL != fixture.Pages[index].URL {
			t.Fatalf("entry %d=%q want %q", index, entry.URL, fixture.Pages[index].URL)
		}
	}
}

func TestParseManifestUsesFileListsAndIgnoresAggregate(t *testing.T) {
	body := []byte(`# Example

Base URL: https://example.test/docs/

[prose](ignored.md)

## Docs
- [Second](b.md): description
- [First](a.md)
- [Duplicate](./a.md#part)
- [Aggregate](../llms-full.txt)
`)
	got, err := ParseManifest(body, "https://example.test/llms.txt", 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].URL != "https://example.test/docs/a.md" || got[1].URL != "https://example.test/docs/b.md" {
		t.Fatalf("entries=%+v", got)
	}
}

func TestParseManifestEnforcesPostDedupLimit(t *testing.T) {
	body := []byte("## Docs\n- [A](https://example.test/a.md)\n- [A2](https://example.test/a.md#x)\n")
	if got, err := ParseManifest(body, "https://example.test/llms.txt", 1); err != nil || len(got) != 1 {
		t.Fatalf("entries=%+v error=%v", got, err)
	}
	body = append(body, []byte("- [B](https://example.test/b.md)\n")...)
	if _, err := ParseManifest(body, "https://example.test/llms.txt", 1); err == nil {
		t.Fatal("expected limit")
	}
}

func TestMarkdownAlternateRequiresOneTarget(t *testing.T) {
	base, _ := url.Parse("https://example.test/page")
	body := []byte(`<html><head><link rel="alternate" type="text/markdown" href="page.md"></head></html>`)
	got, err := markdownAlternate(base, body)
	if err != nil || got != "https://example.test/page.md" {
		t.Fatalf("alternate=%q error=%v", got, err)
	}
	body = []byte(`<link rel="alternate" type="text/markdown" href="a"><link rel="alternate" type="text/markdown" href="b">`)
	if _, err := markdownAlternate(base, body); err == nil {
		t.Fatal("expected ambiguity")
	}
}

func TestDocumentFromPreservesExactMarkdown(t *testing.T) {
	page, _ := url.Parse("https://example.test/A%20B.md")
	body := []byte("---\nlicense: CC-BY-SA-4.0\n---\n# A\n")
	document, err := DocumentFrom(Entry{URL: page.String(), Title: "A"}, Response{URL: page, Status: http.StatusOK, Body: body})
	if err != nil {
		t.Fatal(err)
	}
	if string(document.Content) != string(body) || document.URI != "https://example.test/A%20B.md" || document.Revision == "" {
		t.Fatalf("document=%+v", document)
	}
}

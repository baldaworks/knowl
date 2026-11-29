//go:build integration

package knowl

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/baldaworks/knowl/internal/mcpsdk"
	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/mcp"
	domain "github.com/baldaworks/knowl/pkg/knowl/types"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

const growthMutationID = "concepts/copperweather-crossing"
const growthMutationPath = "wiki/" + growthMutationID + ".md"

// The maintenance fixture supplies documented facts. All passage and query
// embeddings in this acceptance test come from the configured E5 endpoint.
type denseGrowthMaintainer struct{}

func (denseGrowthMaintainer) Plan(_ context.Context, input domain.MaintenanceInput) (domain.ModelEditPlan, error) {
	ref := app.SourceRefKey(input.Source)
	refs := []string{ref}
	edit := domain.FileEdit{Path: growthMutationPath}
	for _, p := range input.Pages {
		if p.ID == growthMutationID {
			edit.ExpectedDigest = p.Digest
			refs = append(refs, p.SourceRefs...)
			break
		}
	}
	slices.Sort(refs)
	refs = slices.Compact(refs)
	var content strings.Builder
	fmt.Fprintf(&content, "---\ntitle: Copperweather crossing\ntype: topic\ndescription: Lake transport and footpaths.\ntags: [transport]\nknowl:\n  id: %s\n  source_refs:\n", growthMutationID)
	for _, r := range refs {
		fmt.Fprintf(&content, "    - %s\n", r)
	}
	content.WriteString("---\n# Copperweather crossing\n\n")
	for _, season := range []string{"Spring", "Summer", "Autumn", "Winter"} {
		fmt.Fprintf(&content, "## %s walking trail\n\n", season)
		content.WriteString(strings.Repeat("The footpath winds through a grove of silver birch before reaching the meadow. ", 5) + "\n\n")
	}
	content.WriteString("## Final sailing\n\n" + input.SourceText + "\n")
	edit.Content = []byte(content.String())
	plan := domain.ModelEditPlan{SchemaDigest: input.Schema.Digest, SourceRefs: refs, Edits: []domain.FileEdit{edit}}
	if edit.ExpectedDigest == "" {
		for _, catalog := range input.Catalogs {
			if catalog.Path == testIndexPath {
				plan.CatalogAdditions = []domain.CatalogAddition{{Path: catalog.Path, ExpectedDigest: catalog.Digest, Children: []string{growthMutationPath}}}
				break
			}
		}
	}
	return plan, nil
}

func verifyDenseGrowthMutation(t *testing.T, host *Host) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	server, err := mcpsdk.NewServer(host.MCP())
	if err != nil {
		t.Fatal(err)
	}
	serverTransport, clientTransport := sdkmcp.NewInMemoryTransports()
	go func() { _ = server.Run(ctx, serverTransport) }()
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "growth-acceptance", Version: "1"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	call := func(tool string, arguments map[string]any, dst any) {
		t.Helper()
		result, err := session.CallTool(ctx, &sdkmcp.CallToolParams{Name: tool, Arguments: arguments})
		if err != nil {
			t.Fatal(err)
		}
		if result.IsError {
			t.Fatalf("%s failed: %+v", tool, result.StructuredContent)
		}
		payload, err := json.Marshal(result.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		if err = json.Unmarshal(payload, dst); err != nil {
			t.Fatal(err)
		}
	}
	// The only catalog mutation in this isolated run is the new page link.
	catalogPath := filepath.Join(host.config.Workspace, testIndexPath)
	beforeAdd, err := os.ReadFile(catalogPath)
	if err != nil {
		t.Fatal(err)
	}
	const dualQuery = "Copperweather crossing: what colour of light gives the last ferry permission to depart?"
	const paraphrase = "Какой цвет фонаря разрешает отправление последнего парома на переправе Коппервезер?"
	retrieve := func(query string) app.PublicRetrieveResult {
		t.Helper()
		for {
			var result app.PublicRetrieveResult
			call("knowl_retrieve", map[string]any{"query": query}, &result)
			if result.Retrieval != nil && result.Retrieval.Effective == domain.RetrievalHybrid {
				return result
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(250 * time.Millisecond):
			}
		}
	}
	for _, change := range []struct{ key, fact, answer string }{
		{"opening", "At Copperweather crossing the captain may set out on the final sailing only when the dock keeper raises a violet beacon.", "violet beacon"},
		{"amendment", "At Copperweather crossing the captain may set out on the final sailing only when the dock keeper raises a turquoise beacon.", "turquoise beacon"},
	} {
		var accepted mcp.IngestResult
		call("knowl_ingest", map[string]any{"origin": "copperweather-harbour", "idempotency_key": change.key, "content": change.fact}, &accepted)
		for {
			var op mcp.OperationResult
			call("knowl_operation", map[string]any{"id": string(accepted.OperationID)}, &op)
			if op.Status == "completed" {
				break
			}
			if op.Status == "failed" {
				encoded, _ := json.Marshal(op)
				t.Fatalf("ordinary ingest %s failed: %s", change.key, encoded)
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(100 * time.Millisecond):
			}
		}
		for _, query := range []string{paraphrase, dualQuery} {
			result := retrieve(query)
			citation := "inline:copperweather-harbour@" + change.key
			found := slices.ContainsFunc(result.Evidence, func(e app.PublicEvidence) bool {
				return e.PageID == growthMutationID && e.Citation != nil && *e.Citation == citation && strings.Contains(e.Snippet, change.answer)
			})
			if !found {
				t.Fatalf("%s: query %q missing %q and %q in %+v", change.key, query, change.answer, citation, result.Evidence)
			}
			t.Logf("%s: %q returned hybrid supporting passage %q from %s", change.key, query, change.answer, citation)
		}
	}
	// Canonical removal enters the same Project port used by a committed page
	// retirement. MCP provides reads and ingest, with no arbitrary page-delete tool.
	if err = os.WriteFile(catalogPath, beforeAdd, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join(host.config.Workspace, growthMutationPath)); err != nil {
		t.Fatal(err)
	}
	snapshot, err := host.content.Snapshot(ctx, host.config.Scope)
	if err != nil {
		t.Fatal(err)
	}
	if err = host.index.Project(ctx, domain.ContentCommit{Snapshot: snapshot, Files: []string{growthMutationPath, testIndexPath}}); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{dualQuery, paraphrase} {
		result := retrieve(query)
		for _, e := range result.Evidence {
			if e.PageID == growthMutationID || strings.Contains(e.Snippet, "turquoise beacon") {
				t.Fatalf("deleted evidence returned: %+v", e)
			}
		}
	}
}

func growthE5Config(endpoint string) EmbeddingsConfig {
	return EmbeddingsConfig{Enabled: true, Endpoint: endpoint, Model: "intfloat/multilingual-e5-base", Revision: "d128750597153bb5987e10b1c3493a34e5a4502a", Dimensions: 768, QueryPrefix: "query: ", PassagePrefix: "passage: "}
}

func TestE5MCPGrowthMutation(t *testing.T) {
	endpoint := os.Getenv("KNOWL_TEST_DENSE_E5_ENDPOINT")
	if endpoint == "" {
		t.Skip("set KNOWL_TEST_DENSE_E5_ENDPOINT to a real multilingual-e5-base endpoint")
	}
	config := DefaultConfig()
	config.Workspace = t.TempDir()
	config.StorePath = filepath.Join(config.Workspace, ".knowl", "state.db")
	if os.Getenv("KNOWL_GROWTH_PG_ADMIN_DSN") != "" {
		config.StoreDriver = StorePostgres
		config.PostgresDSN = growthDatabase(t, true)
	}
	config.IngestOptions.AutoApply = true
	config.Embeddings = growthE5Config(endpoint)
	host, err := NewHost(t.Context(), config, denseGrowthMaintainer{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = host.Close() }()
	if err = host.StartOperationWorker(t.Context()); err != nil {
		t.Fatal(err)
	}
	verifyDenseGrowthMutation(t, host)
}

func growthDatabase(t *testing.T, vector bool) string {
	t.Helper()
	u, err := url.Parse(os.Getenv("KNOWL_GROWTH_PG_ADMIN_DSN"))
	if err != nil || u.Scheme == "" {
		t.Fatal("set KNOWL_GROWTH_PG_ADMIN_DSN to a disposable PostgreSQL fixture")
	}
	admin, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("growth_%d", time.Now().UnixNano())
	if _, err = admin.ExecContext(t.Context(), "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("KNOWL_GROWTH_ARTIFACT_DIR") == "" {
		t.Cleanup(func() {
			defer func() { _ = admin.Close() }()
			if _, err := admin.Exec("DROP DATABASE " + name); err != nil {
				t.Errorf("remove temporary growth database %s: %v", name, err)
			}
		})
	} else {
		_ = admin.Close()
	}
	u.Path = "/" + name
	if vector {
		db, err := sql.Open("pgx", u.String())
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.ExecContext(t.Context(), "CREATE EXTENSION vector")
		_ = db.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("disposable database=%s", name)
	return u.String()
}

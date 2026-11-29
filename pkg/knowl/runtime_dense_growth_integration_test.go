//go:build integration && linux

package knowl

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	contentfs "github.com/baldaworks/knowl/pkg/knowl/content/fs"
	"github.com/baldaworks/knowl/pkg/knowl/provider"
	"github.com/baldaworks/knowl/pkg/knowl/store/postgres"
	"github.com/baldaworks/knowl/pkg/knowl/store/sqlite"
	domain "github.com/baldaworks/knowl/pkg/knowl/types"
)

const growthCrossingID = "routes/crossing"
const growthCitation = multiScopeAdapter + ":crossing@1"
const growthRare = "three amber lamps"
const growthFact = "The ferryman authorizes the final evening departure by raising " + growthRare + "."
const growthQuery = "How does a boatman indicate that the last vessel may leave after sunset?"
const growthSections = 12

// TestDenseGrowthE5 requires an explicitly supplied CPU E5 endpoint. The
// PostgreSQL run creates two fresh databases on the disposable fixture. Each
// stage models an ordinary committed wiki update and waits for the running host.
func TestDenseGrowthE5(t *testing.T) {
	endpoint := os.Getenv("KNOWL_GROWTH_E5_ENDPOINT")
	if endpoint == "" {
		t.Skip("set KNOWL_GROWTH_E5_ENDPOINT to run real E5 growth evaluation")
	}
	backend := os.Getenv("KNOWL_GROWTH_BACKEND")
	if backend != StoreSQLite && backend != StorePostgres {
		t.Fatal("choose sqlite or postgres with KNOWL_GROWTH_BACKEND")
	}
	dir := t.TempDir()
	if base := os.Getenv("KNOWL_GROWTH_ARTIFACT_DIR"); base != "" {
		if err := os.MkdirAll(base, 0700); err != nil {
			t.Fatal(err)
		}
		var err error
		dir, err = os.MkdirTemp(base, backend+"-")
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("backend=%s artifact_dir=%s", backend, dir)
	config := DefaultConfig()
	config.Workspace = filepath.Join(dir, "wiki-workspace")
	config.StoreDriver = backend
	config.IngestOptions.AutoApply = true
	config.StorePath = filepath.Join(dir, "hybrid.db")
	config.Embeddings = growthE5Config(endpoint)
	ctx := t.Context()
	var baseline app.SearchIndex
	var probe *sql.DB
	var err error
	if backend == StorePostgres {
		config.PostgresDSN = growthDatabase(t, true)
		lexical, openErr := postgres.Open(ctx, growthDatabase(t, false))
		if openErr != nil {
			t.Fatal(openErr)
		}
		baseline = lexical
		t.Cleanup(func() { _ = lexical.Close() })
		probe, err = sql.Open("pgx", config.PostgresDSN)
	} else {
		lexical, openErr := sqlite.Open(ctx, filepath.Join(dir, "lexical.db"))
		if openErr != nil {
			t.Fatal(openErr)
		}
		baseline = lexical
		t.Cleanup(func() { _ = lexical.Close() })
		probe, err = sql.Open("sqlite", config.StorePath)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = probe.Close() })
	workspace, err := contentfs.New(config.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err = workspace.Init(); err != nil {
		t.Fatal(err)
	}
	growthAcceptCrossing(t, workspace)
	host, err := NewHost(ctx, config, denseGrowthMaintainer{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close() })
	if err = host.StartOperationWorker(ctx); err != nil {
		t.Fatal(err)
	}
	output, err := os.Create(filepath.Join(dir, "measurements.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = output.Close() }()
	prior := 0
	for _, pages := range []int{16, 800, 1850, 2210} {
		for i := prior; i < pages; i++ {
			growthPage(t, config.Workspace, i)
		}
		growthCatalog(t, config.Workspace, pages)
		prior = pages
		var snapshot domain.WorkspaceSnapshot
		lex := growthMeasure(t, func() {
			snapshot, err = workspace.Snapshot(ctx, DefaultScope)
			if err != nil {
				t.Fatal(err)
			}
			if err = baseline.Rebuild(ctx, snapshot); err != nil {
				t.Fatal(err)
			}
		})
		enter := time.Now()
		write := growthMeasure(t, func() {
			if err = host.index.Project(ctx, domain.ContentCommit{Snapshot: snapshot}); err != nil {
				t.Fatal(err)
			}
		})
		snapshot = domain.WorkspaceSnapshot{}
		var count, chunkCount, manifestBytes int
		build := growthMeasure(t, func() {
			nextLog := time.Now().Add(time.Minute)
			for {
				var ready bool
				err := probe.QueryRowContext(ctx, `SELECT ready,ready_chunks FROM knowl_dense_targets WHERE scope=$1`, DefaultScope).Scan(&ready, &chunkCount)
				if err != nil {
					t.Fatal(err)
				}
				if ready {
					break
				}
				if time.Now().After(nextLog) {
					var completed int
					err = probe.QueryRowContext(ctx, `SELECT count(*) FROM knowl_dense_pages d JOIN knowl_dense_revisions r USING(scope,space,page_id,revision) WHERE d.scope=$1 AND r.complete=TRUE`, DefaultScope).Scan(&completed)
					if err != nil {
						t.Fatal(err)
					}
					t.Logf("backend=%s stage=%d pages_complete=%d elapsed=%s", backend, pages, completed, time.Since(enter).Round(time.Second))
					nextLog = time.Now().Add(time.Minute)
				}
				select {
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(250 * time.Millisecond):
				}
			}
		})
		// Exact byte length of the former JSON manifest for this ASCII fixture,
		// including per-row count digits, separators and the outer brackets.
		err = probe.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(length(d.page_id)+length(d.page_digest)+length(cast(r.next_ordinal as text))),0)
  FROM knowl_dense_pages d JOIN knowl_dense_revisions r USING(scope,space,page_id,revision) WHERE d.scope=$1`, DefaultScope).Scan(&count, &manifestBytes)
		if err != nil {
			t.Fatal(err)
		}
		manifestBytes += count*len(`{"page_id":"","page_digest":"","chunks":},`) + 1
		if count != pages || chunkCount != pages*growthSections {
			t.Fatalf("current publication has %d pages, %d chunks; expected %d, %d", count, chunkCount, pages, pages*growthSections)
		}
		logical := int64(chunkCount) * 768 * 4
		if (chunkCount > 8192) != (pages >= 800) || (logical > 64<<20) != (pages >= 1850) || (manifestBytes > 1<<20) != (pages == 2210) {
			t.Errorf("unexpected historical threshold crossings: pages=%d chunks=%d vectors=%d manifest=%d", pages, chunkCount, logical, manifestBytes)
		}
		var priorTemp int64
		if backend == StorePostgres {
			priorTemp = growthPGTemp(t, probe)
		}
		var evidenceRank int
		q := growthMeasure(t, func() {
			value, err := host.MCP().Call(ctx, "knowl_retrieve", map[string]any{"query": growthQuery})
			if err != nil {
				t.Fatal(err)
			}
			result := value.(app.PublicRetrieveResult)
			if result.Retrieval == nil || result.Retrieval.Effective != domain.RetrievalHybrid {
				t.Errorf("MCP retrieval %+v", result.Retrieval)
			}
			for rank, e := range result.Evidence {
				if e.PageID == growthCrossingID && e.Citation != nil && *e.Citation == growthCitation && strings.Contains(e.Snippet, growthRare) {
					evidenceRank = rank + 1
					break
				}
			}
			if evidenceRank == 0 {
				t.Errorf("public retrieval failed late citation at %d pages: %+v", pages, result.Evidence)
			}
		})
		var dbBytes, scratch int64
		if backend == StorePostgres {
			// PostgreSQL publishes cumulative database statistics asynchronously.
			// Allow the completed query's idle backend to flush its counters.
			time.Sleep(2 * time.Second)
			scratch = growthPGTemp(t, probe)
			err = probe.QueryRowContext(ctx, `SELECT pg_database_size(current_database())`).Scan(&dbBytes)
			if err != nil {
				t.Fatal(err)
			}
		} else {
			for _, suffix := range []string{"", "-wal", "-shm"} {
				file, err := os.Stat(config.StorePath + suffix)
				if err == nil {
					dbBytes += file.Size()
				}
			}
		}
		row := map[string]any{
			"backend": backend, "pages": count, "chunks": chunkCount,
			"logical_vector_bytes": logical, "legacy_manifest_bytes": manifestBytes,
			"lexical_baseline": lex, "commit_ms": write.Millis, "target_commit": write,
			"dense_work": build, "mcp_retrieval": q, "evidence_rank": evidenceRank,
			"database_bytes": dbBytes, "pg_cumulative_temp_bytes": scratch,
			"pg_query_temp_bytes": scratch - priorTemp,
		}
		if err = json.NewEncoder(output).Encode(row); err != nil {
			t.Fatal(err)
		}
		t.Logf("growth %+v", row)
	}
	growthNativeWinner(t, probe, backend, config.Embeddings)
	verifyDenseGrowthMutation(t, host)
}

func growthPGTemp(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	var bytes int64
	if err := db.QueryRowContext(t.Context(), "SELECT temp_bytes FROM pg_stat_database WHERE datname=current_database()").Scan(&bytes); err != nil {
		t.Fatal(err)
	}
	return bytes
}

// Query the native scalar operator independently of the MCP rank. Both databases
// score every currently published chunk with the actual E5 query embedding.
func growthNativeWinner(t *testing.T, db *sql.DB, backend string, config EmbeddingsConfig) {
	t.Helper()
	client, err := provider.NewEmbeddingClient(provider.EmbeddingClientOptions{Endpoint: config.Endpoint, Space: config.Space()})
	if err != nil {
		t.Fatal(err)
	}
	vectors, err := client.Embed(t.Context(), []string{config.QueryPrefix + growthQuery})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(vectors[0])
	if err != nil {
		t.Fatal(err)
	}
	distance := "vec_distance_cosine(c.vector,vec_f32($1))"
	if backend == StorePostgres {
		distance = "(c.vector <=> $1::vector)"
	}
	query := `SELECT c.page_id,c.ordinal,1-` + distance + ` AS score
        FROM knowl_dense_targets t JOIN knowl_dense_pages d USING(scope,space)
        JOIN knowl_dense_chunks c USING(scope,space,page_id,revision)
        WHERE t.scope=$2 AND t.ready=TRUE ORDER BY score DESC,c.page_id,c.ordinal LIMIT 1`
	var id string
	var ordinal int
	var score float64
	if err = db.QueryRowContext(t.Context(), query, string(encoded), DefaultScope).Scan(&id, &ordinal, &score); err != nil {
		t.Fatal(err)
	}
	if id != growthCrossingID || ordinal != growthSections-1 {
		t.Fatalf("native winner %s/%d score %.9f", id, ordinal, score)
	}
	t.Logf("backend=%s native_winner=%s ordinal=%d cosine=%.9f", backend, id, ordinal, score)
}

func growthAcceptCrossing(t *testing.T, workspace *contentfs.Workspace) {
	t.Helper()
	content := []byte(growthFact)
	accepted, err := workspace.AcceptSource(t.Context(), domain.SourceEnvelope{
		Scope: DefaultScope, Source: domain.SourceRef{Adapter: multiScopeAdapter, ID: "crossing"},
		Version:   domain.SourceVersion{Version: "1", Digest: fmt.Sprintf("%x", sha256.Sum256(content))},
		MediaType: multiScopeMediaType, Content: content,
	})
	if err != nil {
		t.Fatal(err)
	}
	if app.SourceRefKey(accepted) != growthCitation {
		t.Fatal("crossing citation disagrees with the accepted source")
	}
	data, err := workspace.ReadSource(t.Context(), accepted, domain.ReadLimits{Bytes: 2048})
	if err != nil || string(data) != growthFact {
		t.Fatalf("read archived crossing fact: %q, %v", data, err)
	}
}

func growthTrailDir() string {
	return strings.Repeat("alpine-district-", 12) + "/" + strings.Repeat("lakeside-valley-", 12)
}

// Keep the bulk seed reachable from the same OKF graph used by normal ingest.
func growthCatalog(t *testing.T, root string, pages int) {
	t.Helper()
	header := "---\nokf_version: \"0.2\"\n---\n"
	index := header + "# Knowl Index\n\n* [Harbor guide](routes/crossing.md)\n* [Trails](" + growthTrailDir() + "/index.md)\n"
	var trails strings.Builder
	trails.WriteString("# Trails\n\n")
	for i := 1; i < pages; i++ {
		fmt.Fprintf(&trails, "* [Trail %d](route-%04d.md)\n", i, i)
	}
	for path, content := range map[string]string{"index.md": index, growthTrailDir() + "/index.md": trails.String()} {
		if err := os.WriteFile(filepath.Join(root, "wiki", path), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func growthPage(t *testing.T, root string, i int) {
	t.Helper()
	// Long, legal catalog paths exercise growth of independent relational membership.
	id := fmt.Sprintf("%s/route-%04d", growthTrailDir(), i)
	title := "Trail " + strconv.Itoa(i)
	citation := fmt.Sprintf("fixture:route-%d@1", i)
	if i == 0 {
		id = growthCrossingID
		title = "Harbor guide"
		citation = growthCitation
	}
	var body strings.Builder
	fmt.Fprintf(&body, "---\ntitle: %s\ntype: topic\ndescription: Visitor field notes.\nknowl:\n  id: %s\n  source_refs: [%s]\n---\n", title, id, citation)
	sites := []string{"Meadow", "Bridge", "Campsite", "Market", "Peak", "Orchard", "Ridge", "Museum", "Pass", "Spring", "Lookout", "Shelter"}
	for j, site := range sites {
		fmt.Fprintf(&body, "\n## %s\n\n", site)
		if i == 0 && j == len(sites)-1 {
			body.WriteString(growthFact + "\n")
		} else {
			fmt.Fprintf(&body, "Walking trail %d reaches the %s at marker %d.\n", i, strings.ToLower(site), j+1)
		}
	}
	path := filepath.Join(root, "wiki", filepath.FromSlash(id)+".md")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body.String()), 0600); err != nil {
		t.Fatal(err)
	}
}

type growthUsage struct {
	Millis              int64
	HeapStart, HeapPeak int64
	RSSStart, RSSPeak   int64
	SQLiteTempPeak      int64
}

func growthMeasure(t *testing.T, work func()) growthUsage {
	t.Helper()
	runtime.GC()
	sample := func() (int64, int64, int64) {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		b, err := os.ReadFile("/proc/self/statm")
		if err != nil {
			return int64(m.HeapAlloc), 0, 0
		}
		resident, _ := strconv.ParseInt(strings.Fields(string(b))[1], 10, 64)
		var temporary int64
		fds, _ := os.ReadDir("/proc/self/fd")
		for _, fd := range fds {
			p := "/proc/self/fd/" + fd.Name()
			target, _ := os.Readlink(p)
			if strings.Contains(target, "etilqs") {
				if info, err := os.Stat(p); err == nil {
					temporary += info.Size()
				}
			}
		}
		return int64(m.HeapAlloc), resident * int64(os.Getpagesize()), temporary
	}
	heap, rss, tmp := sample()
	usage := growthUsage{HeapStart: heap, HeapPeak: heap, RSSStart: rss, RSSPeak: rss, SQLiteTempPeak: tmp}
	start := time.Now()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				h, r, s := sample()
				usage.HeapPeak = max(usage.HeapPeak, h)
				usage.RSSPeak = max(usage.RSSPeak, r)
				usage.SQLiteTempPeak = max(usage.SQLiteTempPeak, s)
			}
		}
	}()
	func() { defer func() { close(stop); <-done }(); work() }()
	heap, rss, tmp = sample()
	usage.HeapPeak = max(usage.HeapPeak, heap)
	usage.RSSPeak = max(usage.RSSPeak, rss)
	usage.SQLiteTempPeak = max(usage.SQLiteTempPeak, tmp)
	usage.Millis = time.Since(start).Milliseconds()
	return usage
}

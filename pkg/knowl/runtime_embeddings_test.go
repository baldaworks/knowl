package knowl

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	contentfs "github.com/baldaworks/knowl/pkg/knowl/content/fs"
	"github.com/baldaworks/knowl/pkg/knowl/provider"
	"github.com/baldaworks/knowl/pkg/knowl/store/sqlite"
	domain "github.com/baldaworks/knowl/pkg/knowl/types"
)

// A transient outage must recover in an idle host, including after a restart.
func TestHostAutomaticallyRepairsDenseProjection(t *testing.T) {
	for _, policy := range []app.EmbeddingFailurePolicy{app.EmbeddingFallbackLexical, app.EmbeddingStrict} {
		t.Run(string(policy), func(t *testing.T) {
			config := DefaultConfig()
			config.Workspace = t.TempDir()
			config.StorePath = filepath.Join(config.Workspace, ".knowl", "state.db")
			config.Embeddings = testEmbeddingConfig()
			config.Embeddings.Dimensions = 2
			config.Embeddings.FailurePolicy = policy
			config.Scopes = []ScopeConfig{{Name: DefaultPublicScope, Ref: DefaultScope}, {Name: multiScopePlatform, Ref: multiScopePlatformRef}}
			workspace, err := contentfs.New(config.Workspace)
			if err != nil {
				t.Fatal(err)
			}
			if err = workspace.Init(); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(config.Workspace, "wiki", "concepts")
			if err = os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			const page = "---\ntitle: Ferry\ntype: topic\ndescription: A lake crossing.\nknowl:\n  id: concepts/ferry\n  source_refs: [fixture:source-1@1]\n---\n# Ferry\n\nThe evening ferry leaves with the lantern.\n"
			if err = os.WriteFile(filepath.Join(dir, "ferry.md"), []byte(page), 0o600); err != nil {
				t.Fatal(err)
			}
			var available atomic.Bool
			attempted := make(chan struct{}, 1)
			server := testDenseEndpoint(t, &available, attempted)
			defer server.Close()
			config.Embeddings.Endpoint = server.URL
			open := func() *Host {
				host, err := NewHost(t.Context(), config, provider.Fixture{})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = host.Close() })
				if err := host.StartOperationWorker(t.Context()); err != nil {
					t.Fatal(err)
				}
				return host
			}
			host := open()
			select {
			case <-attempted:
			case <-time.After(10 * time.Second):
				t.Fatal("no automatic embedding attempt")
			}
			if got := host.Ready(); got != (policy == app.EmbeddingFallbackLexical) {
				t.Fatalf("readiness during outage = %t", got)
			}
			// The other scope has no documents and can publish even during the outage.
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(25 * time.Millisecond) {
				ready, err := host.dense.index.DenseTargetReady(t.Context(), multiScopePlatformRef)
				if err != nil {
					t.Fatal(err)
				}
				if ready {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("failed scope starved healthy scope")
				}
			}
			if policy == app.EmbeddingStrict {
				if err := host.Close(); err != nil {
					t.Fatal(err)
				}
				host = open()
			}
			available.Store(true)
			for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(25 * time.Millisecond) {
				ready, err := host.dense.index.DenseTargetReady(t.Context(), DefaultScope)
				if err != nil {
					t.Fatal(err)
				}
				if ready && host.Ready() {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("idle host did not publish the repaired target")
				}
			}
		})
	}
}

func testDenseEndpoint(t *testing.T, available *atomic.Bool, attempted chan struct{}) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !available.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			select {
			case attempted <- struct{}{}:
			default:
			}
			return
		}
		var request struct {
			Input []string `json:"input"`
			Model string   `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		data := make([]map[string]any, len(request.Input))
		for i := range data {
			data[i] = map[string]any{"index": i, "embedding": []int{1, 0}}
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"model": request.Model, "data": data}); err != nil {
			t.Error(err)
		}
	}))
}

func TestHostRepairsFailedCanonicalProjectionWithoutAnotherCommit(t *testing.T) {
	config := DefaultConfig()
	config.Workspace = t.TempDir()
	config.StorePath = filepath.Join(config.Workspace, ".knowl", "state.db")
	config.Embeddings = testEmbeddingConfig()
	config.Embeddings.Dimensions = 2
	var available atomic.Bool
	available.Store(true)
	endpoint := testDenseEndpoint(t, &available, nil)
	defer endpoint.Close()
	config.Embeddings.Endpoint = endpoint.URL
	host, err := NewHost(t.Context(), config, provider.Fixture{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = host.Close() }()
	if err := host.PrepareReadOnly(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", config.StorePath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err = db.ExecContext(t.Context(), `CREATE TRIGGER simulate_storage_failure BEFORE INSERT ON knowl_pages BEGIN SELECT RAISE(ABORT,'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(config.Workspace, "wiki", "concepts")
	if err = os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	const page = "---\ntype: topic\ntitle: Pier\nknowl:\n  id: concepts/pier\n  source_refs: [fixture:source-1@1]\n---\nThe pier is marked with a violet lantern.\n"
	if err = os.WriteFile(filepath.Join(dir, "pier.md"), []byte(page), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := host.content.Snapshot(t.Context(), DefaultScope)
	if err != nil {
		t.Fatal(err)
	}
	if err = host.index.Project(t.Context(), domain.ContentCommit{Snapshot: snapshot}); err == nil {
		t.Fatal("projection unexpectedly committed")
	}
	if _, err = db.ExecContext(t.Context(), `DROP TRIGGER simulate_storage_failure`); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var published bool
		err = db.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM knowl_dense_targets t JOIN knowl_dense_pages p ON p.scope=t.scope AND p.space=t.space WHERE t.scope=$1 AND t.ready AND p.page_id='concepts/pier')`, DefaultScope).Scan(&published)
		if err != nil {
			t.Fatal(err)
		}
		if published {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("canonical commit never recovered")
		}
	}
}

type blockedForegroundProjection struct {
	durableProjector
	entered chan struct{}
}

func (*blockedForegroundProjection) DenseTargetReady(context.Context, domain.ScopeRef) (bool, error) {
	return true, nil
}
func (*blockedForegroundProjection) DenseServingReady(context.Context, domain.ScopeRef) (bool, error) {
	return true, nil
}
func (*blockedForegroundProjection) CleanupDenseBatch(context.Context, domain.ScopeRef) (bool, error) {
	return false, nil
}
func (*blockedForegroundProjection) DenseTargetGeneration(context.Context, domain.ScopeRef) (int64, error) {
	return 1, nil
}
func (p *blockedForegroundProjection) DrainDenseTarget(ctx context.Context, _ domain.ScopeRef, _ int64) error {
	close(p.entered)
	<-ctx.Done()
	return ctx.Err()
}

func TestDenseShutdownCancelsAndJoinsForegroundDrain(t *testing.T) {
	p := &blockedForegroundProjection{entered: make(chan struct{})}
	scheduler := denseScheduler{index: p, scopes: []domain.ScopeRef{DefaultScope}, timeout: time.Minute}
	scheduler.start()
	drained := make(chan error, 1)
	go func() { drained <- scheduler.drain(t.Context()) }()
	select {
	case <-p.entered:
	case <-time.After(time.Second):
		t.Fatal("foreground drain did not start")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := scheduler.stop(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-drained; !errors.Is(err, context.Canceled) {
		t.Fatalf("drain error = %v", err)
	}
	if err := scheduler.drain(t.Context()); !errors.Is(err, ErrHostClosed) {
		t.Fatalf("new drain after shutdown = %v", err)
	}
}

func TestEmbeddingRuntimeTransportDoesNotChangeMaintenanceIdentity(t *testing.T) {
	first := testEmbeddingConfig()
	first.Dimensions = 2
	options, err := embeddingStoreOptions(first)
	if err != nil {
		t.Fatal(err)
	}
	second := first
	second.Endpoint = "https://other.example.test/v1/embeddings"
	second.APIKeyEnv = "KNOWL_TEST_EMBEDDING_KEY"
	t.Setenv(second.APIKeyEnv, "secret-only-in-provider")
	other, err := embeddingStoreOptions(second)
	if err != nil {
		t.Fatal(err)
	}
	stores := make([]*sqlite.Store, 0, 2)
	for _, configured := range [][]app.EmbeddingOptions{options, other} {
		store, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "state.db"), configured...)
		if err != nil {
			t.Fatal(err)
		}
		stores = append(stores, store)
		t.Cleanup(func() { _ = store.Close() })
	}
	policy := app.SourceMaintenancePolicy("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", app.DefaultReadLimits(), app.DefaultPlanLimits())
	policy.Retrieval = stores[0].MaintenanceRetrievalPolicy()
	generation, err := app.MaintenancePolicyGeneration(policy)
	if err != nil {
		t.Fatal(err)
	}
	policy.Retrieval = stores[1].MaintenanceRetrievalPolicy()
	otherGeneration, err := app.MaintenancePolicyGeneration(policy)
	if err != nil || generation != otherGeneration {
		t.Fatalf("transport changed generation: %v", err)
	}
	disabled := second
	disabled.Enabled = false
	disabled.APIKeyEnv = "DOES_NOT_EXIST"
	disabled.Endpoint = "malformed runtime endpoint"
	off, err := embeddingStoreOptions(disabled)
	if err != nil || len(off) != 0 {
		t.Fatalf("disabled configuration consulted provider: %v", err)
	}
	if _, err := embeddingStoreOptions(EmbeddingsConfig{Enabled: true}); !errors.Is(err, app.ErrEmbedding) {
		t.Fatalf("invalid enabled config=%v", err)
	}
}

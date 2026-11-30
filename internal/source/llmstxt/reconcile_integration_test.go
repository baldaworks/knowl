package llmstxt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/baldaworks/knowl/internal/source/filesystem"
	"github.com/baldaworks/knowl/internal/source/reconcile"
	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/content/fs"
	"github.com/baldaworks/knowl/pkg/knowl/store/sqlite"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

type wiKGFixture struct {
	Manifest  string                       `json:"manifest"`
	Pages     []struct{ URL, Body string } `json:"pages"`
	Aggregate string                       `json:"aggregate"`
}

func loadWIKGFixture(t *testing.T) wiKGFixture {
	t.Helper()
	body, err := os.ReadFile("testdata/wi-kg.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture wiKGFixture
	if err := json.Unmarshal(body, &fixture); err != nil {
		t.Fatal(err)
	}
	return fixture
}

type mutableFixtureGetter struct {
	mu             sync.Mutex
	manifestURL    string
	manifest       string
	pages          map[string]string
	failURL        string
	aggregateCalls int
}

func newMutableFixtureGetter(fixture wiKGFixture) *mutableFixtureGetter {
	pages := make(map[string]string, len(fixture.Pages))
	for _, page := range fixture.Pages {
		pages[page.URL] = page.Body
	}
	return &mutableFixtureGetter{
		manifestURL: "https://wi.example.test/llms.txt",
		manifest:    fixture.Manifest,
		pages:       pages,
	}
}

func (getter *mutableFixtureGetter) Get(_ context.Context, raw, _ string, _ []string, _ int64, _ *Budget, _ http.Header) (Response, error) {
	getter.mu.Lock()
	defer getter.mu.Unlock()
	parsed, _ := url.Parse(raw)
	switch {
	case raw == getter.failURL:
		return Response{}, fail(ClassHTTPTransient, nil)
	case raw == getter.manifestURL:
		return Response{URL: parsed, Status: http.StatusOK, Header: http.Header{headerContentType: {mediaMarkdown}}, Body: []byte(getter.manifest)}, nil
	case strings.HasSuffix(parsed.Path, "/llms-full.txt"):
		getter.aggregateCalls++
		return Response{}, errors.New("aggregate must not be fetched")
	default:
		body, ok := getter.pages[raw]
		if !ok {
			return Response{}, fail(ClassHTTPTransient, nil)
		}
		return Response{URL: parsed, Status: http.StatusOK, Header: http.Header{headerContentType: {mediaMarkdown}}, Body: []byte(body)}, nil
	}
}

func (getter *mutableFixtureGetter) setFailure(raw string) {
	getter.mu.Lock()
	defer getter.mu.Unlock()
	getter.failURL = raw
}

func (getter *mutableFixtureGetter) removeLastPage() {
	getter.mu.Lock()
	defer getter.mu.Unlock()
	getter.failURL = ""
	getter.manifest = strings.Replace(getter.manifest, "- [Article 80](articles/80.md)\n", "", 1)
}

func (getter *mutableFixtureGetter) aggregateFetches() int {
	getter.mu.Lock()
	defer getter.mu.Unlock()
	return getter.aggregateCalls
}

type lifecycleQueue struct {
	mu         sync.Mutex
	operations map[knowl.OperationID]struct{}
	modelCalls int
}

func newLifecycleQueue() *lifecycleQueue {
	return &lifecycleQueue{operations: make(map[knowl.OperationID]struct{})}
}

func (queue *lifecycleQueue) ReserveAccepted(_ context.Context, request app.AcceptedMaintenanceRequest) (app.MaintenanceReservation, error) {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	id := knowl.OperationID(app.SourceRefKey(request.Source))
	if request.PreviousMaintenanceRevision == request.Source.Version.Version && request.PreviousOperationID == id {
		return app.MaintenanceReservation{OperationID: id, Generation: strings.Repeat("f", 64), PolicyGeneration: strings.Repeat("f", 64), Outcome: app.MaintenanceConverged}, nil
	}
	_, replayed := queue.operations[id]
	queue.operations[id] = struct{}{}
	if !replayed {
		queue.modelCalls++
	}
	return app.MaintenanceReservation{
		OperationID: id, Generation: strings.Repeat("f", 64), PolicyGeneration: strings.Repeat("f", 64),
		Outcome: app.MaintenanceQueued, Replayed: replayed,
	}, nil
}

func (queue *lifecycleQueue) counts() (int, int) {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	return len(queue.operations), queue.modelCalls
}

func newLLMSTxtReconciler(t *testing.T, store *sqlite.Store, workspace *fs.Workspace, adapter *Adapter, queue *lifecycleQueue, runCounter *int) *reconcile.Service {
	t.Helper()
	var runMu sync.Mutex
	service, err := reconcile.NewService(reconcile.Dependencies{
		Adapters: map[knowl.SourceType]app.SourceAdapter{
			knowl.SourceTypeFilesystem: filesystem.NewDefault(),
			knowl.SourceTypeLLMSTxt:    adapter,
		},
		State: store, Content: workspace, SourceContent: workspace, Search: store, Maintenance: queue,
	}, reconcile.Options{
		Clock: func() time.Time { return time.Now().UTC().Truncate(time.Microsecond) },
		NewRunID: func() knowl.SyncRunID {
			runMu.Lock()
			defer runMu.Unlock()
			(*runCounter)++
			return knowl.SyncRunID(fmt.Sprintf("llms-run-%06d", *runCounter))
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func TestWIKGFixtureReconcilesEightyDocumentsAndConverges(t *testing.T) {
	ctx := context.Background()
	fixture := loadWIKGFixture(t)
	getter := newMutableFixtureGetter(fixture)
	adapter := &Adapter{root: t.TempDir(), client: getter, pageSize: 17}
	store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	workspace, err := fs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := workspace.Init(); err != nil {
		t.Fatal(err)
	}
	queue := newLifecycleQueue()
	runs := 0
	service := newLLMSTxtReconciler(t, store, workspace, adapter, queue, &runs)
	source := knowl.Source{
		ID: "wi-kg", Type: knowl.SourceTypeLLMSTxt, Enabled: true,
		Config: knowl.SourceConfig{LLMSTxt: &knowl.LLMSTxtSourceConfig{URL: getter.manifestURL}},
		Sync:   knowl.SourceSyncPolicy{MaxDocuments: 1000},
	}
	first, err := service.SyncSource(ctx, "llms-fixture", source)
	if err != nil || !first.Changed || first.Run.Counts.Added != 80 {
		t.Fatalf("first sync = %#v, %v", first, err)
	}
	active, err := store.DocumentStates(ctx, "llms-fixture", source.ID, app.DocumentListOptions{Limit: 100})
	if err != nil || len(active) != 80 {
		t.Fatalf("active documents = %d, %v", len(active), err)
	}
	operations, modelCalls := queue.counts()
	if operations != 80 || modelCalls != 80 || getter.aggregateFetches() != 0 {
		t.Fatalf("operations=%d model_calls=%d aggregate_fetches=%d", operations, modelCalls, getter.aggregateFetches())
	}
	accepted := active[0].AcceptedSource
	raw, err := workspace.ReadSource(ctx, accepted, knowl.ReadLimits{})
	if err != nil || string(raw) != getter.pages[accepted.SourceDocument.URI] {
		t.Fatalf("raw source was not preserved byte-exact: %v", err)
	}

	// A failed scan leaves the last successful 80-document snapshot authoritative.
	getter.setFailure(fixture.Pages[10].URL)
	failed, err := service.SyncSource(ctx, "llms-fixture", source)
	if err == nil || failed.Run.Status != knowl.SyncStatusFailed {
		t.Fatalf("failed sync = %#v, %v", failed, err)
	}
	retained, err := store.DocumentStates(ctx, "llms-fixture", source.ID, app.DocumentListOptions{Limit: 100})
	if err != nil || len(retained) != 80 {
		t.Fatalf("retained documents = %d, %v", len(retained), err)
	}
	if gotOperations, gotCalls := queue.counts(); gotOperations != 80 || gotCalls != 80 {
		t.Fatalf("failed scan changed maintenance: operations=%d calls=%d", gotOperations, gotCalls)
	}

	// Removing a stable manifest entry uses normal tombstone retirement.
	getter.removeLastPage()
	removed, err := service.SyncSource(ctx, "llms-fixture", source)
	if err != nil || !removed.Changed || removed.Run.Counts.Deleted != 1 {
		t.Fatalf("removal sync = %#v, %v", removed, err)
	}
	active, err = store.DocumentStates(ctx, "llms-fixture", source.ID, app.DocumentListOptions{Limit: 100})
	all, allErr := store.DocumentStates(ctx, "llms-fixture", source.ID, app.DocumentListOptions{IncludeDeleted: true, Limit: 100})
	deleted := 0
	for _, state := range all {
		if state.Deleted {
			deleted++
		}
	}
	if err != nil || allErr != nil || len(active) != 79 || len(all) != 80 || deleted != 1 {
		t.Fatalf("retirement active=%d all=%d deleted=%d errors=%v/%v", len(active), len(all), deleted, err, allErr)
	}

	// Restarting the service and replaying equal bytes creates no operation or model call.
	restartedQueue := newLifecycleQueue()
	restarted := newLLMSTxtReconciler(t, store, workspace, adapter, restartedQueue, &runs)
	replayed, err := restarted.SyncSource(ctx, "llms-fixture", source)
	if err != nil || replayed.Changed {
		t.Fatalf("restart replay = %#v, %v", replayed, err)
	}
	if operations, calls := restartedQueue.counts(); operations != 0 || calls != 0 {
		t.Fatalf("restart duplicated maintenance: operations=%d calls=%d", operations, calls)
	}
}

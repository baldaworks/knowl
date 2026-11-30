package storetest

import (
	"context"
	"database/sql"
	"errors"
	"github.com/baldaworks/knowl/pkg/knowl/app"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
	"strings"
	"testing"
)

type PublicationStore interface {
	app.StatisticsReader
	DenseServingReady(ctx context.Context, scope knowl.ScopeRef) (bool, error)
	DenseTargetReady(ctx context.Context, scope knowl.ScopeRef) (bool, error)
	ProcessDenseBatch(ctx context.Context, scope knowl.ScopeRef) (bool, error)
	PublishDenseTarget(ctx context.Context, scope knowl.ScopeRef, generation int64) (bool, error)
	DenseTargetGeneration(ctx context.Context, scope knowl.ScopeRef) (int64, error)
	SearchWithReport(ctx context.Context, scope knowl.ScopeRef, query string, limits knowl.ReadLimits, sources []knowl.SourceID) ([]knowl.PageReference, knowl.RetrievalReport, error)
}

func RunDensePublication(t *testing.T, db *sql.DB, s PublicationStore, write func(knowl.WorkspaceSnapshot) error) {
	t.Helper()
	ctx := t.Context()
	const scope knowl.ScopeRef = "publication-generations"
	const fountainSource = "fountain-catalog"
	snapshot := knowl.WorkspaceSnapshot{Scope: scope, SchemaDigest: "publication-generations-schema", Pages: []knowl.PageSnapshot{
		{ID: "a", Path: "wiki/a.md", Digest: "first", Body: "Original fountain", SourceDocuments: []knowl.SourceDocument{{SourceID: fountainSource, DocumentID: "a", Revision: "v1", URI: "file:///a"}}},
		{ID: "b", Path: "wiki/b.md", Digest: "other", Body: "Clock tower"},
	}}
	commit := func() int64 {
		t.Helper()
		if err := write(snapshot); err != nil {
			t.Fatal(err)
		}
		n, err := s.DenseTargetGeneration(ctx, scope)
		if err != nil || n == 0 {
			t.Fatalf("generation=%d err=%v", n, err)
		}
		return n
	}
	step := func() {
		t.Helper()
		if worked, err := s.ProcessDenseBatch(ctx, scope); !worked || err != nil {
			t.Fatalf("batch=%v err=%v", worked, err)
		}
	}
	publish := func(n int64, want bool) {
		t.Helper()
		if ready, err := s.PublishDenseTarget(ctx, scope, n); ready != want || err != nil {
			t.Fatalf("publish %d=%v err=%v want %v", n, ready, err, want)
		}
	}
	find := func(sources []knowl.SourceID) ([]knowl.PageReference, knowl.RetrievalReport, error) {
		return s.SearchWithReport(ctx, scope, "unrelatedquery", knowl.ReadLimits{Pages: 3}, sources)
	}
	pending := func() {
		t.Helper()
		refs, r, err := find(nil)
		if err == nil || len(refs) != 0 || r.Reason != knowl.RetrievalProjectionNotReady {
			t.Fatalf("partial search %+v %+v %v", refs, r, err)
		}
	}
	stats := func(status knowl.ProjectionStatisticsStatus, pages, chunks int64) {
		t.Helper()
		got, err := s.Statistics(ctx, scope)
		if err != nil || got.Projection.EmbeddingStatus != status || got.Projection.EmbeddedPages != pages || got.Projection.Chunks != chunks {
			t.Fatalf("statistics=%+v err=%v want %s, %d pages, %d chunks", got.Projection, err, status, pages, chunks)
		}
	}
	first := commit()
	step()
	publish(first, false)
	stats(knowl.ProjectionStatisticsIncomplete, 0, 0)
	pending()
	step()
	// A missing ordinal must not be hidden by an oversized ordinal in another revision.
	if _, err := db.ExecContext(ctx, `UPDATE knowl_dense_chunks SET ordinal=2 WHERE scope=$1 AND page_id='a'`, scope); err != nil {
		t.Fatal(err)
	}
	ready, err := s.PublishDenseTarget(ctx, scope, first)
	var failure *app.EmbeddingError
	if ready || !errors.As(err, &failure) || failure.Code != knowl.RetrievalProjectionDrift {
		t.Fatalf("corrupt ordinal published=%v err=%v", ready, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE knowl_dense_chunks SET ordinal=0 WHERE scope=$1 AND page_id='a'`, scope); err != nil {
		t.Fatal(err)
	}
	publish(first, true)
	stats(knowl.ProjectionStatisticsReady, 2, 2)
	refs, r, err := find([]knowl.SourceID{fountainSource})
	if err != nil || r.Effective != knowl.RetrievalHybrid || r.ScannedChunks != 2 || len(refs) != 1 || refs[0].ID != "a" || !strings.Contains(refs[0].Snippet, "fountain") {
		t.Fatalf("filtered=%+v %+v %v", refs, r, err)
	}
	// While only a is replaced, a query with no lexical match must still find b.
	snapshot.Pages[0].Body = "Intermediate monument"
	snapshot.Pages[0].Digest = "intermediate"
	updating := commit()
	publish(updating, false)
	checkUnchanged := func() {
		t.Helper()
		if ready, err := s.DenseTargetReady(ctx, scope); err != nil || ready {
			t.Fatalf("worker readiness=%v err=%v", ready, err)
		}
		if ready, err := s.DenseServingReady(ctx, scope); err != nil || !ready {
			t.Fatalf("serving readiness=%v err=%v", ready, err)
		}
		refs, report, err := find(nil)
		if err != nil || report.Effective != knowl.RetrievalHybrid || report.LexicalCandidates != 0 ||
			report.ScannedChunks != 1 || len(refs) != 1 || refs[0].ID != "b" {
			t.Fatalf("search during update: refs=%+v report=%+v err=%v", refs, report, err)
		}
	}
	checkUnchanged()
	refs, r, err = s.SearchWithReport(ctx, scope, "Intermediate", knowl.ReadLimits{Pages: 3}, []knowl.SourceID{fountainSource})
	if err != nil || r.Effective != knowl.RetrievalHybrid || r.VectorCandidates != 0 || len(refs) != 1 || refs[0].ID != "a" {
		t.Fatalf("updated lexical page during rebuild: refs=%+v report=%+v err=%v", refs, r, err)
	}
	step()
	checkUnchanged() // Staged chunks must remain invisible until publication.
	publish(updating, true)
	snapshot.Pages = snapshot.Pages[:1]
	snapshot.Pages[0].Body = "Replacement monument"
	snapshot.Pages[0].Digest = "second"
	second := commit()
	publish(first, false)
	pending()
	step()
	publish(second, true)
	refs, r, err = find(nil)
	if err != nil || r.ScannedChunks != 1 || len(refs) != 1 || !strings.Contains(refs[0].Snippet, "monument") {
		t.Fatalf("edited=%+v %+v %v", refs, r, err)
	}
	snapshot.Pages = nil
	empty := commit()
	publish(second, false)
	publish(empty, true)
	stats(knowl.ProjectionStatisticsReady, 0, 0)
	refs, r, err = find(nil)
	if err != nil || len(refs) != 0 || r.Effective != knowl.RetrievalHybrid || r.ScannedChunks != 0 {
		t.Fatalf("empty=%+v %+v %v", refs, r, err)
	}
}

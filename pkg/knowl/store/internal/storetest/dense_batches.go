package storetest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sync"
	"testing"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

type DenseBatchStore struct {
	DB    *sql.DB
	Write func(knowl.WorkspaceSnapshot) error
	Step  func(context.Context, knowl.ScopeRef) (bool, error)
	Close func() error
}

type batchProvider struct {
	mu    sync.Mutex
	calls []int
	hook  func(context.Context, []string) ([][]float32, error)
}

func (p *batchProvider) Embed(ctx context.Context, inputs []string) ([][]float32, error) {
	p.mu.Lock()
	p.calls = append(p.calls, len(inputs))
	hook := p.hook
	p.mu.Unlock()
	if len(inputs) == 0 || len(inputs) > 16 {
		return nil, fmt.Errorf("invalid test batch size %d", len(inputs))
	}
	if hook != nil {
		return hook(ctx, inputs)
	}
	return testVectors(inputs), nil
}

func testVectors(inputs []string) [][]float32 {
	out := make([][]float32, len(inputs))
	for i := range out {
		out[i] = []float32{1, 0}
	}
	return out
}

func (p *batchProvider) onCall(hook func(context.Context, []string) ([][]float32, error)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hook = hook
}

func (p *batchProvider) expect(t *testing.T, sizes ...int) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if !reflect.DeepEqual(p.calls, sizes) {
		t.Fatalf("provider batch sizes = %v, want %v", p.calls, sizes)
	}
}

// RunDenseBatches exercises claims, retries, stale results and reuse through
// actual SQL storage and a recording provider.
func RunDenseBatches(t *testing.T, open func(app.EmbeddingProvider) DenseBatchStore) {
	t.Helper()
	const scope knowl.ScopeRef = "dense-batches"
	provider := &batchProvider{}
	s := open(provider)
	defer func() { _ = s.Close() }()
	write := func(body, digest string) {
		t.Helper()
		snapshot := knowl.WorkspaceSnapshot{Scope: scope, SchemaDigest: "batch-schema", Pages: []knowl.PageSnapshot{{ID: "museum", Path: "wiki/museum.md", Body: body, Digest: digest}}}
		if err := s.Write(snapshot); err != nil {
			t.Fatal(err)
		}
	}
	step := func(want bool) {
		t.Helper()
		if progressed, err := s.Step(t.Context(), scope); err != nil || progressed != want {
			t.Fatalf("step=%v, %v; want %v", progressed, err, want)
		}
	}
	n := func(query string) int {
		t.Helper()
		var value int
		if err := s.DB.QueryRowContext(t.Context(), query, scope).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	var body string
	for i := range 35 {
		body += fmt.Sprintf("# Room %d\nObject %d\n", i, i)
	}
	write(body, "v1")
	step(true)
	if got := n("SELECT next_ordinal FROM knowl_dense_revisions WHERE scope=$1"); got != 16 {
		t.Fatalf("saved cursor %d", got)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open(provider)
	step(true)
	step(true)
	step(false)
	provider.expect(t, 16, 16, 3)
	if got := n("SELECT count(*) FROM knowl_dense_chunks WHERE scope=$1"); got != 35 {
		t.Fatalf("saved chunks %d", got)
	}

	// Rebinding just the citation digest does not re-embed the page.
	write(body, "v2")
	step(false)
	provider.expect(t, 16, 16, 3)
	write(body+"# Late\nNew rare detail\n", "v3")
	step(true)
	step(true)
	step(true)
	step(false)
	provider.expect(t, 16, 16, 3, 1)

	// A discarded in-flight result cannot write an old revision.
	write("# Changed\nFact A", "v4")
	entered := make(chan struct{})
	resume := make(chan struct{})
	provider.onCall(func(ctx context.Context, in []string) ([][]float32, error) {
		close(entered)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-resume:
			return testVectors(in), nil
		}
	})
	type result struct {
		progressed bool
		err        error
	}
	done := make(chan result, 1)
	go func() { p, e := s.Step(t.Context(), scope); done <- result{p, e} }()
	select {
	case <-entered:
	case <-t.Context().Done():
		t.Fatal(t.Context().Err())
	}
	write("# Edited\nFact B", "v5")
	close(resume)
	got := <-done
	if got.err != nil || got.progressed {
		t.Fatalf("stale result=%+v", got)
	}
	provider.onCall(nil)
	step(true)

	// Force an expired claim on an unchanged desired revision, then let a
	// second worker claim it while the first provider call is still running.
	write("# Third\nFact C", "v6")
	entered = make(chan struct{})
	resume = make(chan struct{})
	provider.onCall(func(ctx context.Context, in []string) ([][]float32, error) {
		close(entered)
		select {
		case <-resume:
			return testVectors(in), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	go func() { p, e := s.Step(t.Context(), scope); done <- result{p, e} }()
	select {
	case <-entered:
	case <-t.Context().Done():
		t.Fatal(t.Context().Err())
	}
	step(false)
	if _, err := s.DB.ExecContext(t.Context(), "UPDATE knowl_dense_revisions SET lease_until=0 WHERE scope=$1 AND claim_token<>''", scope); err != nil {
		t.Fatal(err)
	}
	provider.onCall(nil)
	step(true)
	close(resume)
	got = <-done
	if got.progressed || got.err != nil {
		t.Fatalf("expired worker result=%+v", got)
	}
	step(false)

	// Wrong-dimensional responses cannot advance the cursor or mark complete.
	write("# Fourth\nFact D", "v7")
	provider.onCall(func(context.Context, []string) ([][]float32, error) { return [][]float32{{1}}, nil })
	p, err := s.Step(t.Context(), scope)
	var classified *app.EmbeddingError
	if p || !errors.As(err, &classified) || classified.Code != knowl.RetrievalDimensionMismatch {
		t.Fatalf("invalid response: %v, %v", p, err)
	}
	if count := n("SELECT count(*) FROM knowl_dense_revisions WHERE scope=$1 AND failure_reason='dimension_mismatch' AND NOT complete AND next_ordinal=0"); count != 1 {
		t.Fatalf("invalid failure checkpoint: %d", count)
	}
	provider.onCall(nil)
	if _, err = s.DB.ExecContext(t.Context(), "UPDATE knowl_dense_revisions SET lease_until=0 WHERE scope=$1 AND failure_reason='dimension_mismatch'", scope); err != nil {
		t.Fatal(err)
	}
	step(true)
	step(false)
	write("Provider tokenizer overflow", "token-overflow")
	provider.onCall(func(context.Context, []string) ([][]float32, error) {
		return nil, &app.EmbeddingError{Code: knowl.RetrievalInputLimit}
	})
	if _, err := s.Step(t.Context(), scope); !errors.As(err, &classified) || classified.Code != knowl.RetrievalInputLimit {
		t.Fatalf("tokenizer limit returned %v", err)
	}
	var retry int64
	if err = s.DB.QueryRowContext(t.Context(), `SELECT lease_until FROM knowl_dense_revisions WHERE scope=$1 AND failure_reason='input_limit'`, scope).Scan(&retry); err != nil || retry != math.MaxInt64 {
		t.Fatalf("tokenizer failure still scheduled at %d, err=%v", retry, err)
	}
	step(false)
	provider.onCall(nil)
	write("Corrected passage", "fixed-input")
	step(true)

	write("", "empty")
	step(true)
	if count := n("SELECT count(*) FROM knowl_dense_revisions WHERE scope=$1 AND complete AND next_ordinal=0"); count != 1 {
		t.Fatalf("empty revisions: %d", count)
	}
}

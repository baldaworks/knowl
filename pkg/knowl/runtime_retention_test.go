package knowl

import (
	"context"
	"testing"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	domain "github.com/baldaworks/knowl/pkg/knowl/types"
)

type retentionProbe struct{ calls chan struct{} }

func (p retentionProbe) Close() error { return nil }
func (p retentionProbe) SyncScopes(ctx context.Context) ([]domain.ScopeRef, error) {
	select {
	case p.calls <- struct{}{}:
	case <-ctx.Done():
	}
	return nil, nil
}
func (p retentionProbe) PruneSyncBatch(context.Context, domain.ScopeRef, int) (app.SyncPruneResult, error) {
	panic("unexpected prune")
}
func TestRetentionWorkerHandoff(t *testing.T) {
	config := Config{StoreDriver: StoreSQLite, StorePath: t.TempDir() + "/test"}
	p1, p2 := retentionProbe{make(chan struct{})}, retentionProbe{make(chan struct{})}
	first := joinRetention(config, p1, p1)
	defer func() { _ = first.Close() }()
	second := joinRetention(config, p2, p2)
	defer func() { _ = second.Close() }()
	if first.group != second.group {
		t.Fatal("independent workers")
	}
	for range 100 {
		second.signal()
	}
	select {
	case <-p1.calls:
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not start")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p2.calls:
	case <-time.After(10 * time.Second):
		t.Fatal("no handoff")
	}
}

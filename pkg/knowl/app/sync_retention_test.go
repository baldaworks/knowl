package app

import (
	"context"
	"errors"
	"testing"
	"time"

	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

const retentionInactive = "inactive"
const retentionActive = "retention-active"

type retentionRetry struct {
	attempts int
	calls    chan knowl.ScopeRef
}

func (s *retentionRetry) SyncScopes(context.Context) ([]knowl.ScopeRef, error) {
	s.attempts++
	if s.attempts == 1 {
		return nil, errors.New("unavailable")
	}
	return []knowl.ScopeRef{retentionInactive, retentionActive}, nil
}
func (s *retentionRetry) PruneSyncBatch(ctx context.Context, scope knowl.ScopeRef, limit int) (SyncPruneResult, error) {
	select {
	case s.calls <- scope:
	case <-ctx.Done():
		return SyncPruneResult{}, ctx.Err()
	}
	return SyncPruneResult{More: true}, nil
}

func TestRetentionRetryAndCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store := &retentionRetry{calls: make(chan knowl.ScopeRef)}
	done := make(chan struct{})
	go func() { defer close(done); runSyncRetention(ctx, store, nil, time.Millisecond) }()
	for _, want := range []knowl.ScopeRef{retentionInactive, retentionActive, retentionInactive} {
		select {
		case got := <-store.calls:
			if got != want {
				t.Fatal(got)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	cancel()
	<-done
	if store.attempts != 2 {
		t.Fatal(store.attempts)
	}
}

func TestRetentionBoundedLockWait(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if drainSyncRetention(ctx, &retentionRetry{attempts: 1}, time.Millisecond) || ctx.Err() != nil {
		t.Fatal("blocked batch did not yield to retry")
	}
}

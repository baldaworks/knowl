package app

import (
	"context"
	"log/slog"
	"time"

	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// SyncRetentionStore removes at most limit staging rows per transaction.
// More includes unfinished work even if a run had no staging rows.
type SyncRetentionStore interface {
	SyncScopes(ctx context.Context) ([]knowl.ScopeRef, error)
	PruneSyncBatch(ctx context.Context, scope knowl.ScopeRef, limit int) (SyncPruneResult, error)
}

type SyncPruneResult struct {
	Removed int64
	More    bool
}

// RunSyncRetention processes coalesced requests. Errors do not propagate to
// source synchronization. One bad scope must not suppress other scopes.
func RunSyncRetention(ctx context.Context, store SyncRetentionStore, wake <-chan struct{}) {
	runSyncRetention(ctx, store, wake, time.Minute)
}

func runSyncRetention(ctx context.Context, store SyncRetentionStore, wake <-chan struct{}, delay time.Duration) {
	for ctx.Err() == nil {
		if !drainSyncRetention(ctx, store, 10*time.Second) && ctx.Err() == nil {
			slog.WarnContext(ctx, "Knowl sync staging cleanup interrupted, retrying later")
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		}
	}
}

func drainSyncRetention(ctx context.Context, store SyncRetentionStore, timeout time.Duration) bool {
	listCtx, cancel := context.WithTimeout(ctx, timeout)
	scopes, err := store.SyncScopes(listCtx)
	cancel()
	if err != nil {
		return false
	}
	ok := true
	for len(scopes) > 0 {
		pending := scopes[:0]
		for _, scope := range scopes {
			if ctx.Err() != nil {
				return false
			}
			batchCtx, stop := context.WithTimeout(ctx, timeout)
			result, err := store.PruneSyncBatch(batchCtx, scope, 1024)
			stop()
			if err != nil {
				ok = false
				continue
			}
			if result.More {
				pending = append(pending, scope)
			}
		}
		scopes = pending
	}
	return ok
}

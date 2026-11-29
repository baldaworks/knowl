package dense

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/hybrid"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

type Reconciler interface {
	ProcessDenseBatch(ctx context.Context, scope knowl.ScopeRef) (bool, error)
	PublishDenseTarget(ctx context.Context, scope knowl.ScopeRef, generation int64) (bool, error)
	DenseTargetGeneration(ctx context.Context, scope knowl.ScopeRef) (int64, error)
}

// Drain drives the same bounded turns used by the host. A concurrent claim may
// finish on a peer, so an idle turn alone never implies successful completion.
func Drain(ctx context.Context, db *sql.DB, engine *hybrid.Engine, s Reconciler, scope knowl.ScopeRef, generation int64) error {
	if engine == nil {
		return nil
	}
	for {
		current, err := s.DenseTargetGeneration(ctx, scope)
		if err != nil {
			return err
		}
		if generation == 0 || current != generation {
			return &app.EmbeddingError{Code: knowl.RetrievalProjectionDrift}
		}
		worked, err := s.ProcessDenseBatch(ctx, scope)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var provider *app.EmbeddingError
			if !errors.As(err, &provider) {
				return err
			}
			_, failure := engine.Failure(ctx, engine.Report(), err)
			return failure
		}
		if worked {
			continue
		}
		ready, err := s.PublishDenseTarget(ctx, scope, generation)
		if err != nil || ready {
			return err
		}
		err = PendingReason(ctx, db, scope, engine.Fingerprint)
		var pending *app.EmbeddingError
		if !errors.As(err, &pending) {
			return err
		}
		if pending.Code != knowl.RetrievalProjectionNotReady {
			_, err = engine.Failure(ctx, engine.Report(), err)
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// MatchesSnapshot is used during startup to avoid replacing a durable pending
// target or its generation just because the process restarted.
func MatchesSnapshot(ctx context.Context, db *sql.DB, engine *hybrid.Engine, snapshot knowl.WorkspaceSnapshot, digest string) (bool, error) {
	var matching bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM knowl_dense_targets t JOIN knowl_projection_state p
  ON p.scope=t.scope AND p.snapshot_digest=t.snapshot_digest WHERE t.scope=$1 AND p.schema_digest=$2 AND t.snapshot_digest=$3 AND t.space=$4 AND t.dimensions=$5)`,
		snapshot.Scope, snapshot.SchemaDigest, digest, engine.Fingerprint, engine.Space.Dimensions).Scan(&matching)
	return matching, err
}

// Project commits lexical and desired state before optional synchronous waiting.
// Explicit rebuilds audit existing work and always wait. Standalone and strict
// commits preserve synchronous completion even when there is no host worker.
func Project(ctx context.Context, engine *hybrid.Engine, snapshot knowl.WorkspaceSnapshot, timeout time.Duration, explicit bool,
	commit func(context.Context, knowl.WorkspaceSnapshot, bool) (int64, error), drain func(context.Context, knowl.ScopeRef, int64) error) error {
	if engine != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	generation, err := commit(ctx, snapshot, explicit)
	if err != nil || engine == nil {
		return err
	}
	if !explicit && engine.WakeProjection != nil && engine.FailurePolicy == app.EmbeddingFallbackLexical {
		return nil
	}
	return drain(ctx, snapshot.Scope, generation)
}

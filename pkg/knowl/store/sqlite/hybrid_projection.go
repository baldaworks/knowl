package sqlite

import (
	"context"
	"database/sql"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/dense"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

func (store *Store) project(ctx context.Context, snapshot knowl.WorkspaceSnapshot) error {
	return dense.Project(ctx, store.embedding, snapshot, store.embedding.RebuildTimeout(), false, store.commitTarget, store.DrainDenseTarget)
}

// Only a canonical commit can request reconciliation against the content store.
func (store *Store) commitTarget(ctx context.Context, snapshot knowl.WorkspaceSnapshot, explicit bool) (int64, error) {
	n, err := store.prepareTarget(ctx, snapshot, explicit, false)
	if err != nil && !explicit && store.embedding != nil && store.embedding.RetryProjection != nil && validateScope(snapshot.Scope) == nil {
		store.embedding.RetryProjection(snapshot.Scope)
	}
	return n, err
}

func (store *Store) prepareTarget(ctx context.Context, snapshot knowl.WorkspaceSnapshot, audit, skipMatching bool) (int64, error) {
	if err := validateScope(snapshot.Scope); err != nil {
		return 0, err
	}
	var generation int64
	observed, err := readProjectionIdentity(ctx, store.db, snapshot.Scope)
	if err != nil {
		return 0, err
	}
	if skipMatching && store.embedding != nil {
		matching, err := dense.MatchesSnapshot(ctx, store.db, store.embedding, snapshot, snapshotDigest(snapshot))
		if err != nil || matching {
			return 0, err
		}
	}
	err = store.writeDenseTarget(ctx, snapshot, &observed, nil, &generation, audit)
	if err == nil && store.embedding != nil && store.embedding.WakeProjection != nil {
		store.embedding.WakeProjection(snapshot.Scope)
	}
	return generation, err
}

// PrepareDenseTarget restores the durable target on upgrade, retaining a matching
// target's generation, completed revisions and in-flight claims across restarts.
func (store *Store) PrepareDenseTarget(ctx context.Context, snapshot knowl.WorkspaceSnapshot) error {
	_, err := store.prepareTarget(ctx, snapshot, false, true)
	return err
}

func (store *Store) DenseTargetReady(ctx context.Context, scope knowl.ScopeRef) (bool, error) {
	return store.denseReady(ctx, scope, false)
}

// DenseServingReady also admits published vectors that survived a page update.
func (store *Store) DenseServingReady(ctx context.Context, scope knowl.ScopeRef) (bool, error) {
	return store.denseReady(ctx, scope, true)
}

func (store *Store) denseReady(ctx context.Context, scope knowl.ScopeRef, serving bool) (bool, error) {
	if err := validateScope(scope); err != nil {
		return false, err
	}
	if store.embedding == nil {
		return true, nil
	}
	_, ready, err := dense.ReadPublication(ctx, store.db, scope, store.embedding.Fingerprint, store.embedding.Space.Dimensions, serving)
	return ready, err
}

func (store *Store) DrainDenseTarget(ctx context.Context, scope knowl.ScopeRef, generation int64) error {
	return dense.Drain(ctx, store.db, store.embedding, store, scope, generation)
}

func (store *Store) Rebuild(ctx context.Context, snapshot knowl.WorkspaceSnapshot) error {
	return store.rebuildWithTimeout(ctx, snapshot, store.embedding.RebuildTimeout())
}
func (store *Store) rebuildWithTimeout(ctx context.Context, snapshot knowl.WorkspaceSnapshot, timeout time.Duration) error {
	return dense.Project(ctx, store.embedding, snapshot, timeout, true, store.commitTarget, store.DrainDenseTarget)
}

func (store *Store) CheckProjection(ctx context.Context, snapshot knowl.WorkspaceSnapshot) error {
	if store.embedding == nil {
		return store.checkLexicalProjection(ctx, snapshot)
	}
	tx, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkLexicalProjectionUsing(ctx, tx, snapshot); err != nil {
		return err
	}
	published, err := readDenseProjectionTx(ctx, tx, snapshot.Scope, store.embedding.Fingerprint, store.embedding.Space.Dimensions)
	if err != nil {
		return err
	}
	if published.State.Mode == knowl.RetrievalDegraded {
		_, err = store.embedding.Failure(ctx, store.embedding.Report(), embeddingFailure(published.State.Reason))
	}
	return err
}

// ProjectionDegraded reports the status of the current scoped projection.
func (store *Store) ProjectionDegraded(ctx context.Context, scope knowl.ScopeRef) (bool, error) {
	if store.embedding == nil {
		return false, nil
	}
	tx, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	published, err := readDenseProjectionTx(ctx, tx, scope, store.embedding.Fingerprint, store.embedding.Space.Dimensions)
	return published.State.Mode == knowl.RetrievalDegraded, err
}

func (store *Store) MaintenanceRetrievalPolicy() *app.MaintenanceRetrievalPolicy {
	return store.embedding.MaintenancePolicy()
}

// ProjectWithoutInference records the desired target for later live reconciliation.
func (store *Store) ProjectWithoutInference(ctx context.Context, commit knowl.ContentCommit) error {
	ctx, cancel := context.WithTimeout(ctx, store.embedding.RebuildTimeout())
	defer cancel()
	_, err := store.commitTarget(ctx, commit.Snapshot, false)
	return err
}

// RepairDenseTarget captures a fence before reading canonical content, so a concurrent
// commit cannot be overwritten by a delayed repair of an older snapshot.
func (store *Store) RepairDenseTarget(ctx context.Context, scope knowl.ScopeRef, read func(context.Context, knowl.ScopeRef) (knowl.WorkspaceSnapshot, error)) error {
	if read == nil {
		return embeddingFailure(knowl.RetrievalInvalidInput)
	}
	if err := validateScope(scope); err != nil {
		return err
	}
	observed, err := readProjectionIdentity(ctx, store.db, scope)
	if err != nil {
		return err
	}
	snapshot, err := read(ctx, scope)
	if err != nil {
		return err
	}
	if snapshot.Scope != scope {
		return embeddingFailure(knowl.RetrievalInvalidInput)
	}
	return store.writeDenseTarget(ctx, snapshot, &observed, nil, nil, false)
}

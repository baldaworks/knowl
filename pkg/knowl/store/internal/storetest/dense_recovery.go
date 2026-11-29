package storetest

import (
	"context"
	"errors"
	"testing"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

type RecoveryStore interface {
	PrepareDenseTarget(ctx context.Context, snapshot knowl.WorkspaceSnapshot) error
	RepairDenseTarget(ctx context.Context, scope knowl.ScopeRef, read func(context.Context, knowl.ScopeRef) (knowl.WorkspaceSnapshot, error)) error
	Project(ctx context.Context, commit knowl.ContentCommit) error
	DenseTargetGeneration(ctx context.Context, scope knowl.ScopeRef) (int64, error)
}

func RunDenseRecoveryFence(t *testing.T, s RecoveryStore) {
	t.Helper()
	ctx := t.Context()
	const scope knowl.ScopeRef = "repair-fence"
	snapshot := knowl.WorkspaceSnapshot{Scope: scope, SchemaDigest: "repair-schema"}
	if err := s.PrepareDenseTarget(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	before, err := s.DenseTargetGeneration(ctx, scope)
	if err != nil || before == 0 {
		t.Fatalf("initial generation=%d err=%v", before, err)
	}
	if err := s.PrepareDenseTarget(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	same, err := s.DenseTargetGeneration(ctx, scope)
	if err != nil || same != before {
		t.Fatalf("restart changed generation to %d: %v", same, err)
	}
	err = s.RepairDenseTarget(ctx, scope, func(context.Context, knowl.ScopeRef) (knowl.WorkspaceSnapshot, error) {
		changed := snapshot
		changed.Pages = []knowl.PageSnapshot{{ID: "route", Path: "wiki/route.md", Digest: "new-edit", Body: "A new edit"}}
		if err := s.Project(ctx, knowl.ContentCommit{Snapshot: changed}); err != nil {
			t.Fatal(err)
		}
		return snapshot, nil
	})
	var failure *app.EmbeddingError
	if !errors.As(err, &failure) || failure.Code != knowl.RetrievalProjectionDrift {
		t.Fatalf("stale repair error=%v", err)
	}
	after, err := s.DenseTargetGeneration(ctx, scope)
	if err != nil || after != before+1 {
		t.Fatalf("stale repair replaced latest generation=%d err=%v", after, err)
	}
}

package storetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

type transferWorkspace struct {
	app.RetirementOperationContent

	schema knowl.SchemaDocument
	items  []app.CanonicalPageProvenance
}

func (w *transferWorkspace) Schema(context.Context, knowl.ScopeRef) (knowl.SchemaDocument, error) {
	return w.schema, nil
}
func (w *transferWorkspace) PageProvenance(_ context.Context, _ knowl.ScopeRef, _ knowl.SourceOwner, cursor app.CanonicalProvenanceCursor, _ app.CanonicalProvenanceLimits) (app.CanonicalProvenancePage, error) {
	if cursor == "" {
		return app.CanonicalProvenancePage{NextCursor: "transfer-next", Items: w.items}, nil
	}
	return app.CanonicalProvenancePage{EOF: true, Authoritative: true}, nil
}
func (w *transferWorkspace) Acquire(context.Context) (func(), error) { return func() {}, nil }
func (w *transferWorkspace) RetirementProjectionPending(context.Context, knowl.ScopeRef, knowl.OperationID) (bool, error) {
	return false, nil
}

func checkTransfer(t *testing.T, h SourceLifecycleHarness, schema knowl.SchemaDocument, first, second knowl.SourceOwner) {
	t.Helper()
	ctx := t.Context()
	scope := schema.Scope
	workspace := &transferWorkspace{schema: schema, items: []app.CanonicalPageProvenance{{ID: "shared", Digest: "page-digest", SourceRefs: []string{"b", "a"}, Owners: []knowl.SourceOwner{second, first, first}}}}
	ops := h.Store.(app.OperationStore)
	records := h.Store.(app.RetirementOperationStore)
	pages, err := app.NewRetirementPageService(workspace, ops, struct{ app.SearchIndex }{}, h.Store, struct{ app.RetirementCommitter }{}, nil, app.RetirementPageOptions{ApplyCoordinator: workspace})
	if err != nil {
		t.Fatal(err)
	}
	coordinator, err := app.NewSourceRetirementCoordinator(app.SourceRetirementCoordinatorDependencies{Scope: scope, Lifecycles: h.Store, Provenance: workspace, Pages: pages, Operations: records, Projection: workspace, ApplyCoordinator: workspace})
	if err != nil {
		t.Fatal(err)
	}
	var id knowl.OperationID
	for _, owner := range []knowl.SourceOwner{first, second} {
		result, err := coordinator.AdvanceOwner(ctx, owner)
		if err != nil || result.Reserved != 1 {
			t.Fatalf("reserve: %+v %v", result, err)
		}
		state := requireLifecycle(t, ctx, h.OpenPeer(t), scope, owner)
		if state.ScanCursor != "transfer-next" || state.ScanRoundMatches != 1 {
			t.Fatalf("lost cursor: %+v", state)
		}
		rows, err := records.RetirementOperations(ctx, app.RetirementOperationReadRequest{Scope: scope, Owner: owner, RetirementGeneration: state.RetirementGeneration, Limit: 2})
		if err != nil || len(rows.Items) != 1 {
			t.Fatalf("association: %+v %v", rows, err)
		}
		if id != "" && rows.Items[0].Operation.ID != id {
			t.Fatal("duplicate transfer")
		}
		id = rows.Items[0].Operation.ID
	}
	ready, err := ops.ResumeReady(ctx, scope, 10)
	if err != nil || len(ready) != 0 {
		t.Fatalf("unexpected dispatch: %v %v", ready, err)
	}
	claim, err := ops.ClaimOperation(ctx, scope, id, knowl.WorkLease{Token: "test", ExpiresAt: time.Now().Add(time.Minute)})
	if err != nil || len(claim.Descriptor.RetirementPage.Transfer.Owners) != 2 {
		t.Fatalf("claim: %v", err)
	}

	if err := pages.CheckTransferClaim(ctx, claim); err != nil {
		t.Fatal(err)
	}
	expired := knowl.WorkLease{Token: "expire-transfer", ExpiresAt: time.Now().Add(200 * time.Millisecond)}
	if err := ops.RenewClaim(ctx, scope, id, claim.Lease.Token, expired); err != nil {
		t.Fatal(err)
	}
	claim.Lease = expired
	time.Sleep(time.Until(expired.ExpiresAt) + 10*time.Millisecond)
	if err := pages.CheckTransferClaim(ctx, claim); !errors.Is(err, app.ErrWorkLeaseConflict) {
		t.Fatalf("expired lease: %v", err)
	}
	if err := ops.RenewClaim(ctx, scope, id, expired.Token, futureLease("invalid-renewal")); !errors.Is(err, app.ErrWorkLeaseConflict) {
		t.Fatalf("expired renewal: %v", err)
	}

	newer, err := ops.ClaimOperation(ctx, scope, id, knowl.WorkLease{Token: "newer-transfer", ExpiresAt: time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	workspace.items[0].Digest = "changed-preimage"
	if err := pages.CheckTransferClaim(ctx, claim); !errors.Is(err, app.ErrWorkLeaseConflict) {
		t.Fatalf("lost lease: %v", err)
	}
	if err := pages.CheckTransferClaim(ctx, newer); !errors.Is(err, app.ErrRetirementPageStale) {
		t.Fatalf("old preimage: %v", err)
	}
	operation, err := ops.Operation(ctx, scope, id)
	if err != nil || operation.Status != knowl.StatusCommitted {
		t.Fatalf("stale claim left pending: %v %v", operation.Status, err)
	}
	if requireLifecycle(t, ctx, h.Store, scope, first).ScanCursor != "" {
		t.Fatal("rescan missing")
	}
}

func (w *transferWorkspace) ReadPages(context.Context, knowl.ScopeRef, []knowl.PageID, knowl.ReadLimits) ([]knowl.PageSnapshot, error) {
	item := w.items[0]
	return []knowl.PageSnapshot{{ID: item.ID, Digest: item.Digest, SourceRefs: item.SourceRefs}}, nil
}

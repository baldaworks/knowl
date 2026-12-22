package storetest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/internal/citation"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

const transferNext = "transfer-next"

type transferWorkspace struct {
	app.RetirementOperationContent

	blocked knowl.SourceOwner
	schema  knowl.SchemaDocument
	items   []app.CanonicalPageProvenance
}

func (w *transferWorkspace) Schema(context.Context, knowl.ScopeRef) (knowl.SchemaDocument, error) {
	return w.schema, nil
}
func (w *transferWorkspace) PageProvenance(_ context.Context, _ knowl.ScopeRef, owner knowl.SourceOwner, cursor app.CanonicalProvenanceCursor, _ app.CanonicalProvenanceLimits) (app.CanonicalProvenancePage, error) {
	if owner == w.blocked {
		return app.CanonicalProvenancePage{}, &app.CanonicalProvenanceFailure{Code: app.CanonicalProvenanceCodeRefUnowned, Cause: app.ErrSourceLifecycleUnowned}
	}
	if cursor == "" {
		return app.CanonicalProvenancePage{NextCursor: transferNext, Items: w.items}, nil
	}
	return app.CanonicalProvenancePage{EOF: true, Authoritative: true}, nil
}
func (w *transferWorkspace) Acquire(context.Context) (func(), error) { return func() {}, nil }
func (w *transferWorkspace) RetirementProjectionPending(context.Context, knowl.ScopeRef, knowl.OperationID) (bool, error) {
	return false, nil
}

func checkTransfer(t *testing.T, h SourceLifecycleHarness, schema knowl.SchemaDocument, first, second knowl.SourceOwner, desired []app.DesiredSourceOwner, document knowl.DocumentState) {
	t.Helper()
	ctx := t.Context()
	scope := schema.Scope
	workspace := &transferWorkspace{schema: schema, items: []app.CanonicalPageProvenance{{ID: knowl.PageID(strings.Repeat("nested/", 60) + "shared"), Digest: "page-digest", SourceRefs: []string{"b", "a"}, Owners: []knowl.SourceOwner{second, first, first}}}}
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
	summary := func(owner knowl.SourceOwner, phase string) knowl.TransferStatus {
		t.Helper()
		stats, e := h.OpenPeer(t).(app.TransferStatusReader).TransferStatus(ctx, scope, owner, true, workspace)
		if e != nil || len(stats) != 1 || stats[0].Phase != phase || stats[0].Predecessor != owner {
			t.Fatal(stats, e, phase)
		}
		return stats[0]
	}
	info := summary(first, "transferring")
	reader := h.Store.(app.TransferStatusReader)
	if all, e := reader.TransferStatus(ctx, scope, info.Successor, false, workspace); e != nil || len(all) != 2 {
		t.Fatal(all, e)
	}
	if other, e := reader.TransferStatus(ctx, "other", info.Successor, false, workspace); e != nil || len(other) != 0 {
		t.Fatal(other, e)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, e := reader.TransferStatus(cancelled, scope, first, true, workspace); !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
	interruptTransfers(t, h, workspace, []knowl.SourceOwner{first, second})
	workspace.blocked = second
	results, err := coordinator.Advance(ctx)
	if err != nil || len(results) != 2 || results[0].Reserved != 1 || results[1].BlockerCode != app.SourceLifecycleUnownedCode {
		t.Errorf("scoped blocker: %+v %v", results, err)
	}
	if requireLifecycle(t, ctx, h.Store, scope, second).ScanCursor != "" {
		t.Fatal("skipped blocked page")
	}
	workspace.blocked = knowl.SourceOwner{}
	var id knowl.OperationID
	for _, owner := range []knowl.SourceOwner{first, second} {
		if owner == second {
			repeat := newContractRun(scope, document.SourceID, "transfer-repeat", document.UpdatedAt.Add(time.Minute))
			if _, _, err := h.Legacy.BeginSync(ctx, app.BeginSyncRequest{Run: repeat, Type: knowl.SourceTypeFilesystem}); err != nil {
				t.Fatal(err)
			}
			document.LastSeenRunID = repeat.ID
			finishContractRun(t, ctx, h.Legacy, repeat, document, "transfer-new-generation", repeat.StartedAt.Add(time.Second))
			if state := requireLifecycle(t, ctx, h.Store, scope, first); state.ScanCursor != transferNext {
				t.Error("same inventory reset progress")
			}
			if result, err := coordinator.AdvanceOwner(ctx, first); err != nil || !result.DiscoveryEOF || result.Reserved != 0 {
				t.Errorf("no progress after identical inventory: %+v %v", result, err)
			}
			result, err := coordinator.AdvanceOwner(ctx, owner)
			if err != nil || result.Reserved != 1 {
				t.Fatalf("reserve: %+v %v", result, err)
			}
		}
		state := requireLifecycle(t, ctx, h.OpenPeer(t), scope, owner)
		if state.ScanCursor != transferNext || state.ScanRoundMatches != 1 {
			t.Fatalf("lost cursor: %+v", state)
		}
		if s := summary(owner, "transferring"); s.Queued != 1 || s.Unclassified != 1 {
			t.Fatal(s)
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
	if err != nil || len(ready) != 1 || ready[0] != id {
		t.Fatalf("transfer dispatch: %v %v", ready, err)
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
	reserve := func() knowl.WorkClaim {
		t.Helper()
		if result, err := coordinator.AdvanceOwner(ctx, first); err != nil || result.Reserved != 1 {
			t.Fatalf("next reservation %+v %v", result, err)
		}
		state := requireLifecycle(t, ctx, h.Store, scope, first)
		rows, err := records.RetirementOperations(ctx, app.RetirementOperationReadRequest{Scope: scope, Owner: first, RetirementGeneration: state.RetirementGeneration, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows.Items {
			if row.Operation.Status == knowl.StatusReceived {
				current, err := ops.ClaimOperation(ctx, scope, row.Operation.ID, futureLease("resumed-claim"))
				if err != nil {
					t.Fatal(err)
				}
				return current
			}
		}
		t.Fatal("no pending transfer")
		return knowl.WorkClaim{}
	}
	staged := reserve()
	guard := h.Store.(interface {
		citation.Reader
		PublishTransfer(ctx context.Context, claim knowl.WorkClaim, versions []citation.Version, digest string, stale bool, write func() error) error
	})
	var versions []citation.Version
	for _, o := range staged.Descriptor.RetirementPage.Transfer.Owners {
		inv, err := guard.SuccessorInventory(ctx, scope, o)
		if err != nil {
			t.Fatal(err)
		}
		versions = append(versions, inv.Version)
	}
	const stageDigest = "transfer-stage"
	writes := 0
	write := func() error { writes++; return nil }
	check := func(c knowl.WorkClaim, digest string, want error) {
		t.Helper()
		if err := guard.PublishTransfer(ctx, c, versions, digest, false, write); !errors.Is(err, want) {
			t.Fatalf("guard %v want %v", err, want)
		}
	}
	check(staged, stageDigest, app.ErrWorkLeaseConflict)
	if err := ops.SavePlan(ctx, staged.Operation.ID, knowl.PlanSummary{OperationID: string(staged.Operation.ID), Digest: stageDigest, FileCount: 1, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := ops.MarkApplying(ctx, staged.Operation.ID, knowl.Lease{Token: "applying", ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	wrong := staged
	wrong.Lease.Token = "expired"
	check(wrong, stageDigest, app.ErrWorkLeaseConflict)
	ack := h.Store.(interface {
		CommitTransferOutcome(ctx context.Context, claim knowl.WorkClaim, commit knowl.ContentCommit, resolved []knowl.SourceOwner) error
	})
	if err := ack.CommitTransferOutcome(ctx, wrong, knowl.ContentCommit{Generation: "wrong-claim"}, nil); !errors.Is(err, app.ErrWorkLeaseConflict) {
		t.Fatalf("unfenced completion: %v", err)
	}
	check(staged, "wrong-stage", app.ErrWorkLeaseConflict)
	versions[0].AuthorityEpoch++
	check(staged, stageDigest, app.ErrSourceLifecycleConflict)
	versions[0].AuthorityEpoch--
	check(staged, stageDigest, nil)
	if writes != 1 {
		t.Fatalf("writes: %d", writes)
	}
	if err := guard.PublishTransfer(ctx, staged, versions, stageDigest, true, nil); err != nil {
		t.Fatal(err)
	}
	workspace.items[0].Digest = "another-preimage"
	changedRefs := reserve()
	workspace.items[0].SourceRefs = []string{"a", "b"}
	if err := pages.CheckTransferClaim(ctx, changedRefs); !errors.Is(err, app.ErrRetirementPageStale) {
		t.Fatalf("reordered references: %v", err)
	}
	paused := reserve()
	authority, err := h.Store.SourceLifecycleAuthority(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	withdrawn := append([]app.DesiredSourceOwner(nil), desired...)
	withdrawn[0].Supersedes = nil
	at := document.UpdatedAt.Add(2 * time.Minute)
	authority = reconcileLifecycle(t, ctx, h.Store, app.SourceLifecycleReconcileRequest{Scope: scope, Desired: withdrawn, ExpectedAuthorityEpoch: authority.Epoch, UpdatedAt: at})
	summary(first, "paused")
	if err := pages.CheckTransferClaim(ctx, paused); !errors.Is(err, app.ErrSourceLifecycleConflict) {
		t.Fatalf("unverified reservation: %v", err)
	}
	repeat := newContractRun(scope, document.SourceID, "transfer-restore", at.Add(time.Second))
	if _, _, err := h.Legacy.BeginSync(ctx, app.BeginSyncRequest{Run: repeat, Type: knowl.SourceTypeFilesystem}); err != nil {
		t.Fatal(err)
	}
	reconcileLifecycle(t, ctx, h.Store, app.SourceLifecycleReconcileRequest{Scope: scope, Desired: desired, ExpectedAuthorityEpoch: authority.Epoch, UpdatedAt: at.Add(2 * time.Second)})
	if result, err := coordinator.AdvanceOwner(ctx, first); err != nil || result.Reserved != 0 || result.BlockerCode != app.CitationSourceAuthorityChangedCode {
		t.Fatalf("early restore: %v %v", result, err)
	}
	document.LastSeenRunID = repeat.ID
	finishContractRun(t, ctx, h.Legacy, repeat, document, "resumed", at.Add(3*time.Second))
	if err := pages.CheckTransferClaim(ctx, paused); !errors.Is(err, app.ErrRetirementPageStale) {
		t.Fatalf("stale authority: %v", err)
	}
	inventory := reserve()
	changed := newContractRun(scope, document.SourceID, "transfer-change", at.Add(time.Minute))
	if _, _, err := h.Legacy.BeginSync(ctx, app.BeginSyncRequest{Run: changed, Type: knowl.SourceTypeFilesystem}); err != nil {
		t.Fatal(err)
	}
	document.LastSeenRunID = changed.ID
	document.Deleted = true
	document.DeletedAt = changed.StartedAt
	finishContractRun(t, ctx, h.Legacy, changed, document, "new-inventory", changed.StartedAt.Add(time.Second))
	if state := requireLifecycle(t, ctx, h.Store, scope, first); state.ScanCursor != "" {
		t.Fatal("changed inventory retained cursor")
	}
	if err := pages.CheckTransferClaim(ctx, inventory); !errors.Is(err, app.ErrRetirementPageStale) {
		t.Fatalf("changed inventory: %v", err)
	}
	workspace.items = nil
	// Start a zero round. A concurrent publisher must invalidate the partial proof.
	if _, err := coordinator.AdvanceOwner(ctx, first); err != nil {
		t.Fatal(err)
	}
	writer, err := pagesForWriter(ctx, ops, schema, second)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := coordinator.AdvanceOwner(ctx, first); err != nil || result.BlockerCode != app.RetirementWorkPendingCode {
		t.Fatalf("publisher drain: %+v %v", result, err)
	}
	if state := requireLifecycle(t, ctx, h.Store, scope, first); state.State != knowl.SourceLifecycleSuperseded || state.ScanCursor != "" {
		t.Fatalf("in-flight writer authorized: %v", state)
	}
	if err := ops.ReleaseClaim(ctx, scope, writer.Operation.ID, writer.Lease.Token); err != nil {
		t.Fatal(err)
	}

	for _, want := range []knowl.SourceLifecycleState{knowl.SourceLifecycleSuperseded, knowl.SourceLifecycleRetiring, knowl.SourceLifecycleRetiring, knowl.SourceLifecycleDeleted, knowl.SourceLifecycleDeleted} {
		if _, err := coordinator.AdvanceOwner(ctx, first); err != nil {
			t.Fatal(err)
		}
		switch want {
		case knowl.SourceLifecycleRetiring:
			summary(first, "retiring")
		case knowl.SourceLifecycleSuperseded:
			summary(first, "transferring")
		}
		if got := requireLifecycle(t, ctx, h.OpenPeer(t), scope, first); got.State != want {
			t.Fatalf("state: %v want %v", got.State, want)
		}
	}
	summary(first, "completed")
	terminal := requireLifecycle(t, ctx, h.Store, scope, first)
	restored := append([]app.DesiredSourceOwner(nil), desired...)
	restored[0].Supersedes = nil
	restored = append(restored, app.DesiredSourceOwner{Owner: first, ConfigDigest: terminal.ConfigDigest})
	reconcileLifecycle(t, ctx, h.Store, app.SourceLifecycleReconcileRequest{Scope: scope, Desired: restored, ExpectedAuthorityEpoch: terminal.AuthorityEpoch, UpdatedAt: terminal.UpdatedAt.Add(time.Minute)})
	if after := requireLifecycle(t, ctx, h.Store, scope, first); after.State != knowl.SourceLifecycleDeleted || after.DeletedAt != terminal.DeletedAt {
		t.Fatal("resurrected predecessor")
	}
}

func (w *transferWorkspace) ReadPages(context.Context, knowl.ScopeRef, []knowl.PageID, knowl.ReadLimits) ([]knowl.PageSnapshot, error) {
	item := w.items[0]
	return []knowl.PageSnapshot{{ID: item.ID, Digest: item.Digest, SourceRefs: item.SourceRefs}}, nil
}

func pagesForWriter(ctx context.Context, ops app.OperationStore, schema knowl.SchemaDocument, owner knowl.SourceOwner) (knowl.WorkClaim, error) {
	identity := app.RetirementPageOperationIdentity(schema.Scope, schema.Digest, "writer-page")
	id, err := app.OperationIDForIdentity(identity)
	if err != nil {
		return knowl.WorkClaim{}, err
	}
	_, err = ops.ReserveOperation(ctx, identity, knowl.ExecutionDescriptor{Kind: identity.Kind, OperationID: id, Schema: schema, RetirementPage: &knowl.RetirementPageExecutionDescriptor{Owner: owner, RetirementGeneration: schema.Digest, PageID: "writer-page"}})
	if err != nil {
		return knowl.WorkClaim{}, err
	}
	return ops.ClaimOperation(ctx, schema.Scope, id, futureLease("other-publisher"))
}

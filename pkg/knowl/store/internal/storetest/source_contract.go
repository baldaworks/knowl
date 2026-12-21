package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// SourceHarness supplies one backend implementation to the shared source-state contract.
type SourceHarness struct {
	Store      app.SourceStateStore
	OpenPeer   func(t *testing.T) app.SourceStateStore
	IsConflict func(error) bool
	Scope      knowl.ScopeRef
}

// RunSourceContract verifies backend-neutral source reconciliation semantics.
func RunSourceContract(t *testing.T, harness SourceHarness) {
	t.Helper()
	ctx := context.Background()
	scope := harness.Scope
	if scope == "" {
		scope = "source_contract"
	}
	const (
		sourceID   = knowl.SourceID("engineering")
		otherID    = knowl.SourceID("operations")
		document   = knowl.DocumentID("architecture/auth.md")
		generation = "workspace-generation-1"
		checkpoint = "checkpoint-1"
		changed    = "changed"
	)
	base := time.Unix(100, 0).UTC()
	runMonotonicSourceTransitionContract(t, ctx, harness.Store, scope, base.Add(-90*time.Second))
	runGitLineageContract(t, ctx, harness.Store, scope, base.Add(-40*time.Second))
	if harness.OpenPeer != nil {
		runConcurrentBeginContract(t, ctx, harness, scope, base.Add(-20*time.Second))
	}
	run := newContractRun(scope, sourceID, "run-1", base)
	created, replay, err := harness.Store.BeginSync(ctx, app.BeginSyncRequest{Run: run, Type: knowl.SourceTypeFilesystem})
	if err != nil || replay || created.Status != knowl.SyncStatusScanning {
		t.Fatalf("BeginSync() = %#v, %v, %v", created, replay, err)
	}
	replayed, replay, err := harness.Store.BeginSync(ctx, app.BeginSyncRequest{Run: run, Type: knowl.SourceTypeFilesystem})
	if err != nil || !replay || replayed.ID != created.ID {
		t.Fatalf("BeginSync() replay = %#v, %v, %v", replayed, replay, err)
	}
	conflicting := run
	conflicting.SourceID = otherID
	if _, _, err := harness.Store.BeginSync(ctx, app.BeginSyncRequest{Run: conflicting, Type: knowl.SourceTypeFilesystem}); !errors.Is(err, app.ErrSyncConflict) && (harness.IsConflict == nil || !harness.IsConflict(err)) {
		t.Fatalf("BeginSync() conflict = %v", err)
	}
	secret := "postgres://operator:password@database.example/knowl?token=bearer-secret"
	if _, err := harness.Store.FailSync(ctx, scope, run.ID, secret, base.Add(time.Second)); !errors.Is(err, app.ErrSourceInvalid) || strings.Contains(err.Error(), secret) {
		t.Fatalf("FailSync() secret-shaped class error = %q", err)
	}
	statusAfterRejectedFailure, err := harness.Store.SourceStatus(ctx, scope, sourceID)
	if err != nil {
		t.Fatal(err)
	}
	statusJSON, err := json.Marshal(statusAfterRejectedFailure)
	if err != nil {
		t.Fatal(err)
	}
	if statusAfterRejectedFailure.Status != knowl.SyncStatusScanning || strings.Contains(string(statusJSON), secret) {
		t.Fatalf("status after rejected failure = %s", statusJSON)
	}
	oversizedPage := make([]knowl.DocumentRef, 1001)
	for index := range oversizedPage {
		id := knowl.DocumentID(fmt.Sprintf("oversized/%04d.md", index))
		oversizedPage[index] = knowl.DocumentRef{ExternalID: id, Revision: "1", Path: string(id)}
	}
	if _, err := harness.Store.RecordScanPage(ctx, app.ScanPageRecord{RunID: run.ID, Scope: scope, SourceID: sourceID, Documents: oversizedPage, RecordedAt: base.Add(time.Second)}); !errors.Is(err, app.ErrSourceInvalid) {
		t.Fatalf("RecordScanPage() oversized error = %v", err)
	}
	afterOversized, err := harness.Store.SyncRun(ctx, scope, run.ID)
	if err != nil || afterOversized.NextPageToken != "" || !afterOversized.UpdatedAt.Equal(base) {
		t.Fatalf("run after oversized page = %#v, %v", afterOversized, err)
	}

	ref := knowl.DocumentRef{ExternalID: document, Revision: testSourceRevision, Path: string(document)}
	progressed, err := harness.Store.RecordScanPage(ctx, app.ScanPageRecord{
		RunID: run.ID, Scope: scope, SourceID: sourceID, Documents: []knowl.DocumentRef{ref}, RecordedAt: base.Add(time.Second),
	})
	if err != nil || !progressed.UpdatedAt.Equal(base.Add(time.Second)) {
		t.Fatalf("RecordScanPage() = %#v, %v", progressed, err)
	}
	state := contractDocumentState(scope, sourceID, document, run.ID, testSourceRevision, base)
	rejectedDigest := strings.Repeat("a", 64)
	if _, err := harness.Store.PrepareSync(ctx, app.PreparedSyncState{
		RunID: run.ID, Scope: scope, SourceID: sourceID, CompleteScan: true, Checkpoint: checkpoint,
		Counts: knowl.SyncCounts{Added: -1}, CandidateDigest: rejectedDigest, PreparedAt: base.Add(2 * time.Second),
	}); !errors.Is(err, app.ErrSourceInvalid) {
		t.Fatalf("PrepareSync() invalid counts error = %v", err)
	}
	afterInvalidCounts, err := harness.Store.SyncRun(ctx, scope, run.ID)
	if err != nil || afterInvalidCounts.Status != knowl.SyncStatusScanning || afterInvalidCounts.Counts != (knowl.SyncCounts{}) {
		t.Fatalf("run after invalid counts = %#v, %v", afterInvalidCounts, err)
	}
	prepared := contractPreparedState(t, run.ID, scope, sourceID, checkpoint, knowl.SyncCounts{Added: 1},
		[]app.PreparedDocumentState{{Action: app.SyncDocumentActive, State: state}}, base.Add(2*time.Second))
	if _, err := harness.Store.PrepareSync(ctx, func() app.PreparedSyncState {
		nonCanonical := prepared
		nonCanonical.CandidateDigest = rejectedDigest
		return nonCanonical
	}()); !errors.Is(err, app.ErrSourceInvalid) {
		t.Fatalf("PrepareSync() non-canonical digest error = %v", err)
	}
	afterNonCanonical, err := harness.Store.SyncRun(ctx, scope, run.ID)
	if err != nil || afterNonCanonical.Status != knowl.SyncStatusScanning || afterNonCanonical.Checkpoint != "" {
		t.Fatalf("run after non-canonical digest = %#v, %v", afterNonCanonical, err)
	}
	preparedRun, err := harness.Store.PrepareSync(ctx, prepared)
	if err != nil || preparedRun.Status != knowl.SyncStatusPrepared {
		t.Fatalf("PrepareSync() = %#v, %v", preparedRun, err)
	}
	if _, err := harness.Store.DocumentState(ctx, scope, sourceID, document); !errors.Is(err, app.ErrSourceNotFound) {
		t.Fatalf("DocumentState() before finalize = %v, want not found", err)
	}
	if _, err := harness.Store.PrepareSync(ctx, func() app.PreparedSyncState {
		return contractPreparedState(t, run.ID, scope, sourceID, checkpoint, knowl.SyncCounts{Added: 1},
			[]app.PreparedDocumentState{{Action: app.SyncDocumentActive, State: func() knowl.DocumentState {
				altered := state
				altered.Revision = changed
				altered.AcceptedSource.Version.Version = changed
				altered.AcceptedSource.SourceDocument.Revision = changed
				altered.MaintenanceRevision = changed
				altered.MaintenanceOperationID = "operation-changed"
				return altered
			}()}}, base.Add(2*time.Second))
	}()); !errors.Is(err, app.ErrSyncConflict) && (harness.IsConflict == nil || !harness.IsConflict(err)) {
		t.Fatalf("PrepareSync() incompatible replay = %v, want conflict", err)
	}
	committed, err := harness.Store.MarkContentCommitted(ctx, app.SyncGeneration{RunID: run.ID, Scope: scope, SourceID: sourceID, Generation: generation, UpdatedAt: base.Add(3 * time.Second)})
	if err != nil || committed.Status != knowl.SyncStatusContentCommitted {
		t.Fatalf("MarkContentCommitted() = %#v, %v", committed, err)
	}
	projected, err := harness.Store.MarkProjected(ctx, app.SyncGeneration{RunID: run.ID, Scope: scope, SourceID: sourceID, Generation: generation, UpdatedAt: base.Add(4 * time.Second)})
	if err != nil || projected.Status != knowl.SyncStatusProjected {
		t.Fatalf("MarkProjected() = %#v, %v", projected, err)
	}
	finalization := app.SyncFinalization{RunID: run.ID, Scope: scope, SourceID: sourceID, CandidateDigest: prepared.CandidateDigest, Generation: generation, Checkpoint: checkpoint, Counts: knowl.SyncCounts{Added: 1}, FinalizedAt: base.Add(5 * time.Second)}
	finalized, err := harness.Store.FinalizeSync(ctx, finalization)
	if err != nil || finalized.Status != knowl.SyncStatusSucceeded {
		t.Fatalf("FinalizeSync() = %#v, %v", finalized, err)
	}
	if replayed, err := harness.Store.FinalizeSync(ctx, finalization); err != nil || replayed != finalized {
		t.Fatalf("FinalizeSync() replay = %#v, %v", replayed, err)
	}
	active, err := harness.Store.DocumentState(ctx, scope, sourceID, document)
	if err != nil || active.Deleted || active.Revision != testSourceRevision || active.AcceptedSource.ManifestRef != "raw/manifest-1.json" ||
		active.MaintenanceRevision != active.Revision || active.MaintenanceOperationID == "" || active.MaintenanceGeneration != strings.Repeat("f", 64) {
		t.Fatalf("DocumentState() = %#v, %v", active, err)
	}
	status, err := harness.Store.SourceStatus(ctx, scope, sourceID)
	if err != nil || status.Checkpoint != checkpoint || status.LastAttemptRunID != run.ID || status.LastSuccessfulRunID != run.ID || status.Counts != (knowl.SyncCounts{Added: 1}) || !status.CreatedAt.Equal(base) || !status.LastAttemptAt.Equal(base.Add(5*time.Second)) || !status.LastSuccessfulAt.Equal(base.Add(5*time.Second)) || !status.UpdatedAt.Equal(base.Add(5*time.Second)) {
		t.Fatalf("SourceStatus() = %#v, %v", status, err)
	}

	otherRun := newContractRun(scope, otherID, "run-other", base.Add(10*time.Second))
	if _, _, err := harness.Store.BeginSync(ctx, app.BeginSyncRequest{Run: otherRun, Type: knowl.SourceTypeFilesystem}); err != nil {
		t.Fatal(err)
	}
	otherState := contractDocumentState(scope, otherID, document, otherRun.ID, "other-revision", base)
	finishContractRun(t, ctx, harness.Store, otherRun, otherState, "other-generation", base.Add(11*time.Second))
	if got, err := harness.Store.DocumentState(ctx, scope, otherID, document); err != nil || got.Revision != "other-revision" {
		t.Fatalf("other source state = %#v, %v", got, err)
	}

	deleteRun := newContractRun(scope, sourceID, "run-delete", base.Add(20*time.Second))
	if _, _, err := harness.Store.BeginSync(ctx, app.BeginSyncRequest{Run: deleteRun, Type: knowl.SourceTypeFilesystem}); err != nil {
		t.Fatal(err)
	}
	tombstone := active
	tombstone.LastSeenRunID = deleteRun.ID
	tombstone.Deleted = true
	tombstone.DeletedAt = base.Add(21 * time.Second)
	finishContractRun(t, ctx, harness.Store, deleteRun, tombstone, "delete-generation", base.Add(21*time.Second))
	if visible, err := harness.Store.DocumentStates(ctx, scope, sourceID, app.DocumentListOptions{}); err != nil || len(visible) != 0 {
		t.Fatalf("active DocumentStates() = %#v, %v", visible, err)
	}
	deleted, err := harness.Store.DocumentStates(ctx, scope, sourceID, app.DocumentListOptions{IncludeDeleted: true})
	if err != nil || len(deleted) != 1 || !deleted[0].Deleted || deleted[0].AcceptedSource.ManifestRef != active.AcceptedSource.ManifestRef {
		t.Fatalf("deleted DocumentStates() = %#v, %v", deleted, err)
	}
	if harness.OpenPeer != nil {
		reopened := harness.OpenPeer(t)
		reopenedState, stateErr := reopened.DocumentState(ctx, scope, sourceID, document)
		reopenedStatus, statusErr := reopened.SourceStatus(ctx, scope, sourceID)
		if stateErr != nil || statusErr != nil || !reopenedState.Deleted || reopenedState.AcceptedSource.ManifestRef != active.AcceptedSource.ManifestRef || reopenedState.MaintenanceOperationID != active.MaintenanceOperationID || reopenedState.MaintenanceGeneration != active.MaintenanceGeneration || reopenedStatus.LastSuccessfulRunID != deleteRun.ID || reopenedStatus.Counts != (knowl.SyncCounts{Deleted: 1}) || !reopenedStatus.CreatedAt.Equal(base) || !reopenedStatus.LastAttemptAt.Equal(base.Add(23*time.Second)) || !reopenedStatus.LastSuccessfulAt.Equal(base.Add(23*time.Second)) {
			t.Fatalf("reopened source state = %#v/%#v, errors = %v/%v", reopenedState, reopenedStatus, stateErr, statusErr)
		}
		runConcurrentGenerationContract(t, ctx, harness, scope, sourceID, base.Add(25*time.Second))
	}

	runRecoveryReadsContract(t, ctx, harness, scope, base.Add(26*time.Second))
	runLargeSourceStateContract(t, ctx, harness, scope, base.Add(27*time.Second))

	failureRun := newContractRun(scope, sourceID, "run-failure", base.Add(30*time.Second))
	if _, _, err := harness.Store.BeginSync(ctx, app.BeginSyncRequest{Run: failureRun, Type: knowl.SourceTypeFilesystem}); err != nil {
		t.Fatal(err)
	}
	failed, err := harness.Store.FailSync(ctx, scope, failureRun.ID, "adapter_unavailable", base.Add(31*time.Second))
	if err != nil || failed.FailureClass != "adapter_unavailable" {
		t.Fatalf("FailSync() = %#v, %v", failed, err)
	}
	failedStatus, err := harness.Store.SourceStatus(ctx, scope, sourceID)
	if err != nil || failedStatus.Status != knowl.SyncStatusFailed || failedStatus.Counts != (knowl.SyncCounts{}) || !failedStatus.LastAttemptAt.Equal(base.Add(31*time.Second)) || !failedStatus.LastSuccessfulAt.Equal(base.Add(29*time.Second)) || !failedStatus.UpdatedAt.Equal(base.Add(31*time.Second)) {
		t.Fatalf("SourceStatus() after failure = %#v, %v", failedStatus, err)
	}
	resumable, err := harness.Store.ResumableSyncRuns(ctx, scope, 100)
	if err != nil || len(resumable) != 0 {
		t.Fatalf("ResumableSyncRuns() = %#v, %v", resumable, err)
	}
	runLLMSTxtSourceStateContract(t, ctx, harness, knowl.ScopeRef(string(scope)+"_llms_txt"), base.Add(40*time.Second))
}

// runLLMSTxtSourceStateContract proves the new adapter uses the same durable
// replay, failure-retention, and tombstone transitions on every backend.
func runLLMSTxtSourceStateContract(t *testing.T, ctx context.Context, harness SourceHarness, scope knowl.ScopeRef, base time.Time) {
	t.Helper()
	const (
		sourceID   = knowl.SourceID("llms-site")
		documentID = knowl.DocumentID("urls/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.md")
		revision   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	first := newContractRun(scope, sourceID, "llms-first", base)
	created, replayed, err := harness.Store.BeginSync(ctx, app.BeginSyncRequest{Run: first, Type: knowl.SourceTypeLLMSTxt})
	if err != nil || replayed || created.Status != knowl.SyncStatusScanning {
		t.Fatalf("begin llms-txt source = %#v replay=%v error=%v", created, replayed, err)
	}
	state := contractDocumentState(scope, sourceID, documentID, first.ID, revision, base)
	state.AcceptedSource.Source = knowl.SourceRef{Adapter: string(knowl.SourceAdapterLLMSTxt), ID: string(sourceID) + "/" + string(documentID)}
	state.AcceptedSource.SourceDocument.URI = "https://example.test/docs/page.md"
	state.MirrorPath, state.MirrorDigest = "", ""
	finishContractRun(t, ctx, harness.Store, first, state, "llms-generation", base.Add(time.Second))
	if same, replay, beginErr := harness.Store.BeginSync(ctx, app.BeginSyncRequest{Run: first, Type: knowl.SourceTypeLLMSTxt}); beginErr != nil || !replay || same.ID != first.ID {
		t.Fatalf("replay llms-txt source = %#v replay=%v error=%v", same, replay, beginErr)
	}

	failedRun := newContractRun(scope, sourceID, "llms-failed", base.Add(5*time.Second))
	if _, _, err := harness.Store.BeginSync(ctx, app.BeginSyncRequest{Run: failedRun, Type: knowl.SourceTypeLLMSTxt}); err != nil {
		t.Fatal(err)
	}
	if _, err := harness.Store.FailSync(ctx, scope, failedRun.ID, "http_transient", base.Add(6*time.Second)); err != nil {
		t.Fatal(err)
	}
	retained, err := harness.Store.DocumentState(ctx, scope, sourceID, documentID)
	status, statusErr := harness.Store.SourceStatus(ctx, scope, sourceID)
	if err != nil || statusErr != nil || retained.Deleted || retained.Revision != revision ||
		status.Status != knowl.SyncStatusFailed || status.LastSuccessfulRunID != first.ID {
		t.Fatalf("llms failed-scan retention = state %#v status %#v errors=%v/%v", retained, status, err, statusErr)
	}

	deleteRun := newContractRun(scope, sourceID, "llms-delete", base.Add(10*time.Second))
	if _, _, err := harness.Store.BeginSync(ctx, app.BeginSyncRequest{Run: deleteRun, Type: knowl.SourceTypeLLMSTxt}); err != nil {
		t.Fatal(err)
	}
	tombstone := retained
	tombstone.LastSeenRunID = deleteRun.ID
	tombstone.Deleted = true
	tombstone.DeletedAt = base.Add(11 * time.Second)
	finishContractRun(t, ctx, harness.Store, deleteRun, tombstone, "llms-delete-generation", base.Add(11*time.Second))
	deleted, err := harness.Store.DocumentState(ctx, scope, sourceID, documentID)
	if err != nil || !deleted.Deleted || deleted.AcceptedSource.Source.Adapter != string(knowl.SourceAdapterLLMSTxt) {
		t.Fatalf("llms tombstone = %#v error=%v", deleted, err)
	}
	if harness.OpenPeer != nil {
		peer := harness.OpenPeer(t)
		persisted, peerErr := peer.DocumentState(ctx, scope, sourceID, documentID)
		if peerErr != nil || persisted != deleted {
			t.Fatalf("llms peer state = %#v error=%v, want %#v", persisted, peerErr, deleted)
		}
	}
}

func runMonotonicSourceTransitionContract(t *testing.T, ctx context.Context, store app.SourceStateStore, scope knowl.ScopeRef, base time.Time) {
	t.Helper()
	const (
		sourceID   = knowl.SourceID("clock-regression")
		documentID = knowl.DocumentID("docs/clock.md")
		generation = "clock-generation"
		checkpoint = "clock-checkpoint"
	)
	started := base.Add(100 * time.Second)
	regressed := base.Add(90 * time.Second)
	run := newContractRun(scope, sourceID, "run-clock-regression", started)
	run.UpdatedAt = regressed
	created, replay, err := store.BeginSync(ctx, app.BeginSyncRequest{Run: run, Type: knowl.SourceTypeFilesystem})
	if err != nil || replay || !created.UpdatedAt.Equal(started) {
		t.Fatalf("BeginSync() regressed clock = %#v, %v, replay=%v; want updated %v", created, err, replay, started)
	}

	progressed, err := store.RecordScanPage(ctx, app.ScanPageRecord{
		RunID: run.ID, Scope: scope, SourceID: sourceID,
		Documents:  []knowl.DocumentRef{{ExternalID: documentID, Revision: testSourceRevision, Path: string(documentID)}},
		RecordedAt: regressed.Add(-time.Second),
	})
	if err != nil || !progressed.UpdatedAt.Equal(started) {
		t.Fatalf("RecordScanPage() regressed clock = %#v, %v; want updated %v", progressed, err, started)
	}
	state := contractDocumentState(scope, sourceID, documentID, run.ID, testSourceRevision, started)
	prepared := contractPreparedState(t, run.ID, scope, sourceID, checkpoint, knowl.SyncCounts{Added: 1},
		[]app.PreparedDocumentState{{Action: app.SyncDocumentActive, State: state}}, regressed.Add(-2*time.Second))
	preparedRun, err := store.PrepareSync(ctx, prepared)
	if err != nil || !preparedRun.UpdatedAt.Equal(started) {
		t.Fatalf("PrepareSync() regressed clock = %#v, %v; want updated %v", preparedRun, err, started)
	}
	committed, err := store.MarkContentCommitted(ctx, app.SyncGeneration{
		RunID: run.ID, Scope: scope, SourceID: sourceID, Generation: generation, UpdatedAt: regressed.Add(-3 * time.Second),
	})
	if err != nil || !committed.UpdatedAt.Equal(started) {
		t.Fatalf("MarkContentCommitted() regressed clock = %#v, %v; want updated %v", committed, err, started)
	}
	projected, err := store.MarkProjected(ctx, app.SyncGeneration{
		RunID: run.ID, Scope: scope, SourceID: sourceID, Generation: generation, UpdatedAt: regressed.Add(-4 * time.Second),
	})
	if err != nil || !projected.UpdatedAt.Equal(started) {
		t.Fatalf("MarkProjected() regressed clock = %#v, %v; want updated %v", projected, err, started)
	}
	finalized, err := store.FinalizeSync(ctx, app.SyncFinalization{
		RunID: run.ID, Scope: scope, SourceID: sourceID, CandidateDigest: prepared.CandidateDigest,
		Generation: generation, Checkpoint: checkpoint, Counts: knowl.SyncCounts{Added: 1}, FinalizedAt: regressed.Add(-5 * time.Second),
	})
	if err != nil || !finalized.UpdatedAt.Equal(started) || !finalized.CompletedAt.Equal(started) {
		t.Fatalf("FinalizeSync() regressed clock = %#v, %v; want completed/updated %v", finalized, err, started)
	}
	document, err := store.DocumentState(ctx, scope, sourceID, documentID)
	if err != nil || document.CreatedAt.Before(started) || document.UpdatedAt.Before(started) {
		t.Fatalf("DocumentState() regressed finalization = %#v, %v; want timestamps >= %v", document, err, started)
	}
	status, err := store.SourceStatus(ctx, scope, sourceID)
	if err != nil || status.UpdatedAt.Before(started) || status.LastAttemptAt.Before(started) || status.LastSuccessfulAt.Before(started) {
		t.Fatalf("SourceStatus() regressed finalization = %#v, %v; want timestamps >= %v", status, err, started)
	}

	olderRun := newContractRun(scope, sourceID, "run-clock-regression-failure", regressed)
	olderCreated, _, err := store.BeginSync(ctx, app.BeginSyncRequest{Run: olderRun, Type: knowl.SourceTypeFilesystem})
	if err != nil || !olderCreated.StartedAt.Equal(started) || !olderCreated.UpdatedAt.Equal(started) {
		t.Fatalf("BeginSync() older attempt = %#v, %v; want timestamps %v", olderCreated, err, started)
	}
	olderReplay, replay, err := store.BeginSync(ctx, app.BeginSyncRequest{Run: olderRun, Type: knowl.SourceTypeFilesystem})
	if err != nil || !replay || olderReplay != olderCreated {
		t.Fatalf("BeginSync() normalized replay = %#v, %v, replay=%v; want %#v", olderReplay, err, replay, olderCreated)
	}
	futureReplay := olderRun
	futureReplay.StartedAt = started.Add(time.Second)
	if _, _, err := store.BeginSync(ctx, app.BeginSyncRequest{Run: futureReplay, Type: knowl.SourceTypeFilesystem}); !errors.Is(err, app.ErrSyncConflict) {
		t.Fatalf("BeginSync() later mismatched timestamp = %v, want conflict", err)
	}
	failed, err := store.FailSync(ctx, scope, olderRun.ID, "clock_regression", regressed.Add(-time.Second))
	if err != nil || !failed.CompletedAt.Equal(started) || !failed.UpdatedAt.Equal(started) {
		t.Fatalf("FailSync() regressed clock = %#v, %v; want completed/updated %v", failed, err, started)
	}
	status, err = store.SourceStatus(ctx, scope, sourceID)
	if err != nil || status.UpdatedAt.Before(started) || status.LastAttemptAt.Before(started) {
		t.Fatalf("SourceStatus() regressed failure = %#v, %v; want attempt/updated >= %v", status, err, started)
	}
}

func runGitLineageContract(t *testing.T, ctx context.Context, store app.SourceStateStore, scope knowl.ScopeRef, at time.Time) {
	t.Helper()
	const sourceID = knowl.SourceID("git-lineage")
	firstIdentity := strings.Repeat("a", 64)
	secondIdentity := strings.Repeat("b", 64)

	first := newContractRun(scope, sourceID, "git-lineage-1", at)
	if _, _, err := store.BeginSync(ctx, app.BeginSyncRequest{
		Run: first, Type: knowl.SourceTypeGit, RepositoryIdentity: firstIdentity,
	}); err != nil {
		t.Fatalf("BeginSync() initial Git lineage = %v", err)
	}
	const previousCheckpoint = "1111111111111111111111111111111111111111"
	prepared := contractPreparedState(t, first.ID, scope, sourceID, previousCheckpoint, knowl.SyncCounts{}, nil, at.Add(time.Second))
	if _, err := store.PrepareSync(ctx, prepared); err != nil {
		t.Fatalf("PrepareSync() initial Git lineage = %v", err)
	}
	transition := app.SyncGeneration{
		RunID: first.ID, Scope: scope, SourceID: sourceID, Generation: "git-lineage-generation", UpdatedAt: at.Add(2 * time.Second),
	}
	if _, err := store.MarkContentCommitted(ctx, transition); err != nil {
		t.Fatalf("MarkContentCommitted() initial Git lineage = %v", err)
	}
	if _, err := store.MarkProjected(ctx, transition); err != nil {
		t.Fatalf("MarkProjected() initial Git lineage = %v", err)
	}
	if _, err := store.FinalizeSync(ctx, app.SyncFinalization{
		RunID: first.ID, Scope: scope, SourceID: sourceID, CandidateDigest: prepared.CandidateDigest,
		Generation: transition.Generation, Checkpoint: previousCheckpoint, FinalizedAt: at.Add(3 * time.Second),
	}); err != nil {
		t.Fatalf("FinalizeSync() initial Git lineage = %v", err)
	}

	changed := newContractRun(scope, sourceID, "git-lineage-2", at.Add(4*time.Second))
	if _, _, err := store.BeginSync(ctx, app.BeginSyncRequest{
		Run: changed, Type: knowl.SourceTypeGit, RepositoryIdentity: secondIdentity,
	}); !errors.Is(err, app.ErrSourceLineageConflict) {
		t.Fatalf("BeginSync() changed Git lineage = %v, want lineage conflict", err)
	}
	if _, _, err := store.BeginSync(ctx, app.BeginSyncRequest{
		Run: changed, Type: knowl.SourceTypeGit, RepositoryIdentity: secondIdentity, AllowRebind: true,
	}); err != nil {
		t.Fatalf("BeginSync() authorized Git rebind = %v", err)
	}
	const attemptCheckpoint = "2222222222222222222222222222222222222222"
	if run, err := store.RecordScanPage(ctx, app.ScanPageRecord{
		RunID: changed.ID, Scope: scope, SourceID: sourceID,
		AttemptCheckpoint: attemptCheckpoint, RecordedAt: at.Add(5 * time.Second),
	}); err != nil || run.Checkpoint != attemptCheckpoint {
		t.Fatalf("RecordScanPage() attempt checkpoint = %#v, %v", run, err)
	}
	status, err := store.SourceStatus(ctx, scope, sourceID)
	if err != nil || status.RepositoryIdentity != secondIdentity || status.AttemptCheckpoint != attemptCheckpoint || status.Checkpoint != "" {
		t.Fatalf("SourceStatus() rebound Git lineage = %#v, %v", status, err)
	}
	if _, err := store.FailSync(ctx, scope, changed.ID, "test_failure", at.Add(6*time.Second)); err != nil {
		t.Fatalf("FailSync() rebound Git lineage = %v", err)
	}
}

func runConcurrentBeginContract(t *testing.T, ctx context.Context, harness SourceHarness, scope knowl.ScopeRef, at time.Time) {
	t.Helper()
	type result struct {
		run    knowl.SyncRun
		replay bool
		err    error
	}
	runPair := func(requests [2]app.BeginSyncRequest) [2]result {
		t.Helper()
		stores := [2]app.SourceStateStore{harness.Store, harness.OpenPeer(t)}
		start := make(chan struct{})
		results := make(chan result, 2)
		var wait sync.WaitGroup
		for index, store := range stores {
			wait.Add(1)
			go func(store app.SourceStateStore, request app.BeginSyncRequest) {
				defer wait.Done()
				<-start
				run, replay, err := store.BeginSync(ctx, request)
				results <- result{run: run, replay: replay, err: err}
			}(store, requests[index])
		}
		close(start)
		wait.Wait()
		close(results)
		var outcomes [2]result
		index := 0
		for outcome := range results {
			outcomes[index] = outcome
			index++
		}
		return outcomes
	}

	identical := newContractRun(scope, "concurrent-identical", "run-concurrent-identical", at)
	outcomes := runPair([2]app.BeginSyncRequest{
		{Run: identical, Type: knowl.SourceTypeFilesystem},
		{Run: identical, Type: knowl.SourceTypeFilesystem},
	})
	successes, replays := 0, 0
	for _, outcome := range outcomes {
		if outcome.err != nil || outcome.run.ID != identical.ID {
			t.Fatalf("concurrent identical BeginSync() = %#v, %v", outcome, outcome.err)
		}
		successes++
		if outcome.replay {
			replays++
		}
	}
	if successes != 2 || replays != 1 {
		t.Fatalf("concurrent identical begins successes = %d, replays = %d", successes, replays)
	}
	if _, err := harness.Store.FailSync(ctx, scope, identical.ID, "contract_cleanup", at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	first := newContractRun(scope, "concurrent-first", "run-concurrent-conflict", at.Add(2*time.Second))
	second := first
	second.SourceID = "concurrent-second"
	outcomes = runPair([2]app.BeginSyncRequest{
		{Run: first, Type: knowl.SourceTypeFilesystem},
		{Run: second, Type: knowl.SourceTypeFilesystem},
	})
	successes, conflicts := 0, 0
	for _, outcome := range outcomes {
		switch {
		case outcome.err == nil:
			successes++
		case errors.Is(outcome.err, app.ErrSyncConflict):
			conflicts++
		default:
			t.Fatalf("concurrent incompatible BeginSync() returned non-contract error: %v", outcome.err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("concurrent incompatible begins successes = %d, conflicts = %d", successes, conflicts)
	}
	if _, err := harness.Store.FailSync(ctx, scope, first.ID, "contract_cleanup", at.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
}

func runConcurrentGenerationContract(t *testing.T, ctx context.Context, harness SourceHarness, scope knowl.ScopeRef, sourceID knowl.SourceID, at time.Time) {
	t.Helper()
	const (
		runID      = knowl.SyncRunID("run-concurrent-generation")
		checkpoint = "concurrent-checkpoint"
	)
	run := newContractRun(scope, sourceID, runID, at)
	if _, _, err := harness.Store.BeginSync(ctx, app.BeginSyncRequest{Run: run, Type: knowl.SourceTypeFilesystem}); err != nil {
		t.Fatal(err)
	}
	prepared := contractPreparedState(t, runID, scope, sourceID, checkpoint, knowl.SyncCounts{}, nil, at.Add(time.Second))
	if _, err := harness.Store.PrepareSync(ctx, prepared); err != nil {
		t.Fatal(err)
	}
	peer := harness.OpenPeer(t)
	type result struct {
		generation string
		err        error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	stores := []app.SourceStateStore{harness.Store, peer}
	generations := []string{"generation-a", "generation-b"}
	var wait sync.WaitGroup
	for index, store := range stores {
		wait.Add(1)
		go func(store app.SourceStateStore, generation string) {
			defer wait.Done()
			<-start
			_, err := store.MarkContentCommitted(ctx, app.SyncGeneration{RunID: runID, Scope: scope, SourceID: sourceID, Generation: generation, UpdatedAt: at.Add(2 * time.Second)})
			results <- result{generation: generation, err: err}
		}(store, generations[index])
	}
	close(start)
	wait.Wait()
	close(results)
	winner := ""
	conflicts := 0
	for outcome := range results {
		if outcome.err == nil {
			if winner != "" {
				t.Fatalf("two incompatible generations succeeded: %q and %q", winner, outcome.generation)
			}
			winner = outcome.generation
			continue
		}
		if errors.Is(outcome.err, app.ErrSyncConflict) || (harness.IsConflict != nil && harness.IsConflict(outcome.err)) {
			conflicts++
			continue
		}
		t.Fatalf("concurrent generation error = %v", outcome.err)
	}
	if winner == "" || conflicts != 1 {
		t.Fatalf("concurrent generations winner = %q, conflicts = %d", winner, conflicts)
	}
	transition := app.SyncGeneration{RunID: runID, Scope: scope, SourceID: sourceID, Generation: winner, UpdatedAt: at.Add(3 * time.Second)}
	if _, err := harness.Store.MarkProjected(ctx, transition); err != nil {
		t.Fatal(err)
	}
	if _, err := harness.Store.FinalizeSync(ctx, app.SyncFinalization{RunID: runID, Scope: scope, SourceID: sourceID, CandidateDigest: prepared.CandidateDigest, Generation: winner, Checkpoint: checkpoint, FinalizedAt: at.Add(4 * time.Second)}); err != nil {
		t.Fatal(err)
	}
}

func newContractRun(scope knowl.ScopeRef, sourceID knowl.SourceID, id knowl.SyncRunID, at time.Time) knowl.SyncRun {
	return knowl.SyncRun{ID: id, Scope: scope, SourceID: sourceID, ConfigDigest: strings.Repeat("1", 64), Status: knowl.SyncStatusScanning, StartedAt: at, UpdatedAt: at}
}

func contractDocumentState(scope knowl.ScopeRef, sourceID knowl.SourceID, documentID knowl.DocumentID, runID knowl.SyncRunID, revision string, at time.Time) knowl.DocumentState {
	return knowl.DocumentState{Scope: scope, SourceID: sourceID, DocumentID: documentID, Revision: revision,
		AcceptedSource:      knowl.AcceptedSource{Scope: scope, Source: knowl.SourceRef{Adapter: "wiki-filesystem", ID: string(sourceID) + "/" + string(documentID)}, Version: knowl.SourceVersion{Version: revision, Digest: strings.Repeat("d", 64)}, MediaType: testMarkdownMediaType, SourceDocument: knowl.SourceDocument{SourceID: sourceID, DocumentID: documentID, Revision: revision, URI: "https://wiki.example.test/" + string(documentID)}, ManifestRef: "raw/manifest-1.json"},
		MaintenanceRevision: revision, MaintenanceOperationID: knowl.OperationID("operation-" + string(sourceID) + "-" + revision), MaintenanceGeneration: strings.Repeat("f", 64),
		MirrorPath: "wiki/sources/" + string(sourceID) + "/" + string(documentID), MirrorDigest: strings.Repeat("e", 64), LastSeenRunID: runID, CreatedAt: at, UpdatedAt: at}
}

func finishContractRun(t *testing.T, ctx context.Context, store app.SourceStateStore, run knowl.SyncRun, state knowl.DocumentState, generation string, at time.Time) {
	t.Helper()
	action := app.SyncDocumentActive
	counts := knowl.SyncCounts{Added: 1}
	if state.Deleted {
		action, counts = app.SyncDocumentTombstone, knowl.SyncCounts{Deleted: 1}
	}
	prepared := contractPreparedState(t, run.ID, run.Scope, run.SourceID, string(run.ID)+"-checkpoint", counts,
		[]app.PreparedDocumentState{{Action: action, State: state}}, at)
	finalizePreparedContract(t, ctx, store, run, prepared, generation, at)
}

func finalizePreparedContract(t *testing.T, ctx context.Context, store app.SourceStateStore, run knowl.SyncRun, prepared app.PreparedSyncState, generation string, at time.Time) {
	t.Helper()
	if _, err := store.PrepareSync(ctx, prepared); err != nil {
		t.Fatalf("prepare helper run: %v", err)
	}
	transition := app.SyncGeneration{RunID: run.ID, Scope: run.Scope, SourceID: run.SourceID, Generation: generation, UpdatedAt: at.Add(time.Second)}
	if _, err := store.MarkContentCommitted(ctx, transition); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkProjected(ctx, transition); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FinalizeSync(ctx, app.SyncFinalization{RunID: run.ID, Scope: run.Scope, SourceID: run.SourceID, CandidateDigest: prepared.CandidateDigest, Generation: generation, Checkpoint: prepared.Checkpoint, Counts: prepared.Counts, FinalizedAt: at.Add(2 * time.Second)}); err != nil {
		t.Fatal(err)
	}
}

func contractPreparedState(t *testing.T, runID knowl.SyncRunID, scope knowl.ScopeRef, sourceID knowl.SourceID, checkpoint string, counts knowl.SyncCounts, documents []app.PreparedDocumentState, preparedAt time.Time) app.PreparedSyncState {
	t.Helper()
	prepared := app.PreparedSyncState{
		RunID: runID, Scope: scope, SourceID: sourceID, CompleteScan: true, MaintenanceReady: true, Checkpoint: checkpoint,
		Counts: counts, Documents: documents, PreparedAt: preparedAt,
	}
	digest, err := app.PreparedSyncDigest(prepared)
	if err != nil {
		t.Fatalf("canonical prepared digest: %v", err)
	}
	prepared.CandidateDigest = digest
	return prepared
}

func runRecoveryReadsContract(t *testing.T, ctx context.Context, harness SourceHarness, scope knowl.ScopeRef, at time.Time) {
	t.Helper()
	const (
		recoverySource = knowl.SourceID("recovery")
		documentB      = knowl.DocumentID("docs/b.md")
		documentA      = knowl.DocumentID("docs/a.md")
		documentC      = knowl.DocumentID("docs/c.md")
	)
	run := newContractRun(scope, recoverySource, "run-recovery", at)
	if _, _, err := harness.Store.BeginSync(ctx, app.BeginSyncRequest{Run: run, Type: knowl.SourceTypeFilesystem}); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := harness.Store.ScanDocuments(canceled, scope, run.ID, 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ScanDocuments() error = %v", err)
	}
	if _, err := harness.Store.ScanDocuments(ctx, scope, run.ID, 0); !errors.Is(err, app.ErrSourceInvalid) {
		t.Fatalf("ScanDocuments() zero limit error = %v", err)
	}
	if _, err := harness.Store.ScanDocuments(ctx, scope, run.ID, app.MaximumSourceDocuments+1); !errors.Is(err, app.ErrSourceInvalid) {
		t.Fatalf("ScanDocuments() over-limit error = %v", err)
	}
	if _, err := harness.Store.ScanDocuments(ctx, scope, "missing-run", 10); !errors.Is(err, app.ErrSyncRunNotFound) {
		t.Fatalf("ScanDocuments() unknown run error = %v", err)
	}
	firstPage := []knowl.DocumentRef{
		{ExternalID: documentB, Revision: "revision-b", Path: string(documentB)},
		{ExternalID: documentA, Revision: "revision-a", Path: string(documentA)},
	}
	if _, err := harness.Store.RecordScanPage(ctx, app.ScanPageRecord{RunID: run.ID, Scope: scope, SourceID: recoverySource, Documents: firstPage, NextPageToken: "token-2", RecordedAt: at.Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	secondPage := []knowl.DocumentRef{{ExternalID: documentC, Revision: "revision-c", Path: string(documentC)}}
	if _, err := harness.Store.RecordScanPage(ctx, app.ScanPageRecord{RunID: run.ID, Scope: scope, SourceID: recoverySource, ExpectedPageToken: "token-2", Documents: secondPage, RecordedAt: at.Add(2 * time.Second)}); err != nil {
		t.Fatal(err)
	}
	scanned, err := harness.Store.ScanDocuments(ctx, scope, run.ID, 100)
	if err != nil || len(scanned) != 3 || scanned[0].ExternalID != documentB || scanned[1].ExternalID != documentA || scanned[2].ExternalID != documentC {
		t.Fatalf("ScanDocuments() = %#v, %v", scanned, err)
	}
	bounded, err := harness.Store.ScanDocuments(ctx, scope, run.ID, 2)
	if err != nil || len(bounded) != 2 || bounded[0].ExternalID != "docs/b.md" || bounded[1].ExternalID != "docs/a.md" {
		t.Fatalf("bounded ScanDocuments() = %#v, %v", bounded, err)
	}
	if _, err := harness.Store.PreparedSync(ctx, scope, run.ID); !errors.Is(err, app.ErrSyncStateTransition) {
		t.Fatalf("PreparedSync() before prepare error = %v, want state transition", err)
	}
	states := make([]app.PreparedDocumentState, 0, len(scanned))
	for index, ref := range scanned {
		state := contractDocumentState(scope, recoverySource, ref.ExternalID, run.ID, ref.Revision, at.Add(3*time.Second))
		action := app.SyncDocumentActive
		if index == len(scanned)-1 {
			// Exercise durable tombstone reconstruction in both backends.
			action = app.SyncDocumentTombstone
			state.Deleted = true
			state.DeletedAt = at.Add(3 * time.Second)
			state.MirrorPath = ""
			state.MirrorDigest = ""
		}
		states = append(states, app.PreparedDocumentState{Action: action, State: state})
	}
	counts := knowl.SyncCounts{Added: int64(len(states) - 1), Deleted: 1}
	prepared := contractPreparedState(t, run.ID, scope, recoverySource, "recovery-checkpoint", counts, states, at.Add(3*time.Second))
	if _, err := harness.Store.PrepareSync(ctx, prepared); err != nil {
		t.Fatal(err)
	}
	assertPreparedRead(t, harness.Store, prepared)
	if harness.OpenPeer != nil {
		reopened := harness.OpenPeer(t)
		reopenedScan, scanErr := reopened.ScanDocuments(ctx, scope, run.ID, 100)
		if scanErr != nil || len(reopenedScan) != len(scanned) {
			t.Fatalf("reopened ScanDocuments() = %#v, %v", reopenedScan, scanErr)
		}
		for index := range scanned {
			if reopenedScan[index].ExternalID != scanned[index].ExternalID || reopenedScan[index].Revision != scanned[index].Revision || reopenedScan[index].Path != scanned[index].Path {
				t.Fatalf("reopened descriptor %d = %#v, want %#v", index, reopenedScan[index], scanned[index])
			}
		}
		assertPreparedRead(t, reopened, prepared)
	}
	if _, err := harness.Store.FailSync(ctx, scope, run.ID, "contract_cleanup", at.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := harness.Store.PreparedSync(ctx, scope, run.ID); !errors.Is(err, app.ErrSyncStateTransition) {
		t.Fatalf("PreparedSync() after failure error = %v, want state transition", err)
	}
}

func runLargeSourceStateContract(t *testing.T, ctx context.Context, harness SourceHarness, scope knowl.ScopeRef, at time.Time) {
	t.Helper()
	const (
		sourceID      = knowl.SourceID("large-source-state")
		runID         = knowl.SyncRunID("run-large-source-state")
		rejectedRunID = knowl.SyncRunID("run-large-source-state-rejected")
		documentCount = 1001
	)

	rejectedRun := newContractRun(scope, sourceID, rejectedRunID, at)
	if _, _, err := harness.Store.BeginSync(ctx, app.BeginSyncRequest{Run: rejectedRun, Type: knowl.SourceTypeFilesystem}); err != nil {
		t.Fatal(err)
	}
	if _, err := harness.Store.ScanDocuments(ctx, scope, rejectedRun.ID, app.MaximumSourceDocuments+1); !errors.Is(err, app.ErrSourceInvalid) {
		t.Fatalf("ScanDocuments() limit %d error = %v", app.MaximumSourceDocuments+1, err)
	}
	oversizedPrepared := app.PreparedSyncState{
		RunID: rejectedRun.ID, Scope: scope, SourceID: sourceID, CompleteScan: true, MaintenanceReady: true,
		CandidateDigest: strings.Repeat("a", 64), Documents: make([]app.PreparedDocumentState, app.MaximumSourceDocuments+1), PreparedAt: at.Add(time.Second),
	}
	if _, err := harness.Store.PrepareSync(ctx, oversizedPrepared); !errors.Is(err, app.ErrSourceInvalid) {
		t.Fatalf("PrepareSync() with %d documents error = %v", len(oversizedPrepared.Documents), err)
	}
	afterRejected, err := harness.Store.SyncRun(ctx, scope, rejectedRun.ID)
	if err != nil || afterRejected.Status != knowl.SyncStatusScanning || afterRejected.CompleteScan || afterRejected.Counts != (knowl.SyncCounts{}) || afterRejected.Checkpoint != "" {
		t.Fatalf("run after oversized prepare = %#v, %v", afterRejected, err)
	}
	if _, err := harness.Store.PreparedSync(ctx, scope, rejectedRun.ID); !errors.Is(err, app.ErrSyncStateTransition) {
		t.Fatalf("PreparedSync() after oversized prepare error = %v", err)
	}
	if _, err := harness.Store.FailSync(ctx, scope, rejectedRun.ID, "contract_cleanup", at.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}

	run := newContractRun(scope, sourceID, runID, at.Add(3*time.Second))
	if _, _, err := harness.Store.BeginSync(ctx, app.BeginSyncRequest{Run: run, Type: knowl.SourceTypeFilesystem}); err != nil {
		t.Fatal(err)
	}
	documents := make([]knowl.DocumentRef, documentCount)
	for index := range documents {
		documentID := knowl.DocumentID(fmt.Sprintf("large/%04d.md", index))
		documents[index] = knowl.DocumentRef{ExternalID: documentID, Revision: fmt.Sprintf("revision-%04d", index), Path: string(documentID)}
	}
	if _, err := harness.Store.RecordScanPage(ctx, app.ScanPageRecord{
		RunID: run.ID, Scope: scope, SourceID: sourceID, Documents: documents[:1000], NextPageToken: "large-page-2", RecordedAt: at.Add(4 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := harness.Store.RecordScanPage(ctx, app.ScanPageRecord{
		RunID: run.ID, Scope: scope, SourceID: sourceID, ExpectedPageToken: "large-page-2", Documents: documents[1000:], RecordedAt: at.Add(5 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	bounded, err := harness.Store.ScanDocuments(ctx, scope, run.ID, 1000)
	if err != nil || len(bounded) != 1000 {
		t.Fatalf("ScanDocuments() limit 1000 count = %d, %v", len(bounded), err)
	}
	if !sameDocumentRef(bounded[0], documents[0]) || !sameDocumentRef(bounded[999], documents[999]) {
		t.Fatalf("ScanDocuments() limit 1000 boundaries = %#v/%#v", bounded[0], bounded[999])
	}
	scanned, err := harness.Store.ScanDocuments(ctx, scope, run.ID, documentCount)
	if err != nil || len(scanned) != documentCount {
		t.Fatalf("ScanDocuments() limit %d count = %d, %v", documentCount, len(scanned), err)
	}
	if !sameDocumentRef(scanned[0], documents[0]) || !sameDocumentRef(scanned[documentCount-1], documents[documentCount-1]) {
		t.Fatalf("ScanDocuments() limit %d boundaries = %#v/%#v", documentCount, scanned[0], scanned[documentCount-1])
	}
	maximumBounded, err := harness.Store.ScanDocuments(ctx, scope, run.ID, app.MaximumSourceDocuments)
	if err != nil || len(maximumBounded) != documentCount {
		t.Fatalf("ScanDocuments() limit %d count = %d, %v", app.MaximumSourceDocuments, len(maximumBounded), err)
	}

	states := make([]app.PreparedDocumentState, len(scanned))
	for index, ref := range scanned {
		states[index] = app.PreparedDocumentState{
			Action: app.SyncDocumentActive,
			State:  contractDocumentState(scope, sourceID, ref.ExternalID, run.ID, ref.Revision, at.Add(6*time.Second)),
		}
	}
	prepared := contractPreparedState(t, run.ID, scope, sourceID, "large-checkpoint", knowl.SyncCounts{Added: documentCount}, states, at.Add(6*time.Second))
	if _, err := harness.Store.PrepareSync(ctx, prepared); err != nil {
		t.Fatal(err)
	}
	assertPreparedRead(t, harness.Store, prepared)
	if harness.OpenPeer != nil {
		reopened := harness.OpenPeer(t)
		reopenedScan, scanErr := reopened.ScanDocuments(ctx, scope, run.ID, documentCount)
		if scanErr != nil || len(reopenedScan) != documentCount {
			t.Fatalf("reopened ScanDocuments() count = %d, %v", len(reopenedScan), scanErr)
		}
		if !sameDocumentRef(reopenedScan[0], documents[0]) || !sameDocumentRef(reopenedScan[documentCount-1], documents[documentCount-1]) {
			t.Fatalf("reopened ScanDocuments() boundaries = %#v/%#v", reopenedScan[0], reopenedScan[documentCount-1])
		}
		assertPreparedRead(t, reopened, prepared)
	}
	if _, err := harness.Store.FailSync(ctx, scope, run.ID, "contract_cleanup", at.Add(7*time.Second)); err != nil {
		t.Fatal(err)
	}
}

func sameDocumentRef(left, right knowl.DocumentRef) bool {
	return left.ExternalID == right.ExternalID && left.Revision == right.Revision && left.Path == right.Path
}

func assertPreparedRead(t *testing.T, store app.SourceStateStore, prepared app.PreparedSyncState) {
	t.Helper()
	read, err := store.PreparedSync(context.Background(), prepared.Scope, prepared.RunID)
	if err != nil {
		t.Fatalf("PreparedSync() error = %v", err)
	}
	if read.RunID != prepared.RunID || read.Scope != prepared.Scope || read.SourceID != prepared.SourceID ||
		read.MaintenanceReady != prepared.MaintenanceReady || read.Checkpoint != prepared.Checkpoint ||
		read.Counts != prepared.Counts || read.CandidateDigest != prepared.CandidateDigest {
		t.Fatalf("PreparedSync() header = %#v, want digest %q", read, prepared.CandidateDigest)
	}
	expected, err := app.NormalizePreparedDocuments(prepared.Scope, prepared.SourceID, prepared.RunID, prepared.Documents)
	if err != nil {
		t.Fatalf("normalize expected candidates: %v", err)
	}
	if len(read.Documents) != len(expected) {
		t.Fatalf("PreparedSync() documents = %d, want %d", len(read.Documents), len(expected))
	}
	for index, document := range expected {
		restored := read.Documents[index]
		state := restored.State
		source := document.State
		if restored.Action != document.Action || state.DocumentID != source.DocumentID || state.Revision != source.Revision ||
			state.AcceptedSource != source.AcceptedSource || state.MaintenanceRevision != source.MaintenanceRevision ||
			state.MaintenanceOperationID != source.MaintenanceOperationID || state.MaintenanceGeneration != source.MaintenanceGeneration || state.MirrorPath != source.MirrorPath ||
			state.MirrorDigest != source.MirrorDigest || state.LastSeenRunID != source.LastSeenRunID ||
			state.Deleted != source.Deleted || !state.DeletedAt.Equal(source.DeletedAt) {
			t.Fatalf("PreparedSync() document %d = %#v, want %#v", index, restored, document)
		}
	}
}

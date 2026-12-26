package knowl

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/baldaworks/knowl/internal/httpapi/server"
	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/internal/retirementcommit"
	domain "github.com/baldaworks/knowl/pkg/knowl/types"
)

func TestTransferPublicationRecovery(t *testing.T) { testLegacyIncident(t, incidentPublishMode) }

type reviewIncident struct {
	*incidentMaintainer
	calls int
	want  domain.AcceptedSource
}

func (m *reviewIncident) ReviewTransfer(_ context.Context, in app.TransferReview) (string, error) {
	m.calls++
	if !slices.ContainsFunc(in.Evidence, func(e domain.RetirementEvidence) bool {
		return e.Source == m.want && e.Text == "Reviewed filesystem fact."
	}) {
		return "", errors.New("unexpected revision")
	}
	if in.Path == incidentPagePath {
		if m.calls == 1 {
			return "", context.DeadlineExceeded
		}
		return "", nil
	}
	return "# Runtime contribution catalog\n\nReviewed filesystem fact.\n", nil
}

type interruptedIndex struct {
	app.SearchIndex
	calls int
}

func (i *interruptedIndex) Project(ctx context.Context, c domain.ContentCommit) error {
	i.calls++
	if i.calls == 1 {
		return app.ErrProjection
	}
	if err := i.SearchIndex.Project(ctx, c); err != nil {
		return err
	}
	if i.calls == 2 {
		return app.ErrProjection
	}
	return nil
}
func testTransferRecovery(t *testing.T, dbPath string, reservations []app.MaintenanceReservation, content *hostMaintenanceContent, store incidentStore, committer *hostRetirementCommitter, fence app.ApplyCoordinator, old domain.SourceOwner, want domain.AcceptedSource, desired []app.DesiredSourceOwner, reopen func() (incidentStore, error)) {
	t.Helper()
	ctx := t.Context()
	ids, err := store.ResumeReady(ctx, testScope, 20)
	if err != nil {
		t.Fatal(err)
	}
	const pageID = "concepts/obsolete-filesystem"
	var id, mixed, edited, paused, direct domain.OperationID
	for _, op := range ids {
		d, e := store.Execution(ctx, testScope, op)
		if e != nil {
			t.Fatal(e)
		}
		if d.RetirementPage != nil && d.RetirementPage.Transfer != nil {
			switch d.RetirementPage.PageID {
			case "concepts/direct":
				direct = op
			case "concepts/edited":
				edited = op
			case "concepts/paused":
				paused = op
			}
		}
		if d.RetirementPage != nil && d.RetirementPage.Transfer != nil && d.RetirementPage.PageID == incidentPageID {
			mixed = op
		}
		if d.RetirementPage != nil && d.RetirementPage.Transfer != nil && d.RetirementPage.PageID == pageID {
			id = op
		}
	}
	if id == "" {
		t.Fatalf("no transfer for %v", old)
	}
	driver := "sqlite"
	if dbPath == "" {
		driver = "pgx"
		dbPath = os.Getenv("KNOWL_POSTGRES_DSN")
	}
	db, err := sql.Open(driver, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	index := &interruptedIndex{SearchIndex: store}
	reviewer := &reviewIncident{incidentMaintainer: &incidentMaintainer{content: content}, want: want}
	// A failed review alongside an exact match must leave the complete
	// preimage intact without stopping the single-source page below.
	blocked, err := app.NewRetirementPageService(content, store, index, store, committer, reviewer, app.RetirementPageOptions{ApplyCoordinator: fence})
	if err != nil {
		t.Fatal(err)
	}
	readMixed := func() string {
		docs, e := content.ReadPages(ctx, testScope, []domain.PageID{incidentPageID}, app.DefaultReadLimits())
		if e != nil || len(docs) != 1 {
			t.Fatal(e)
		}
		return docs[0].Content
	}
	before := readMixed()
	mixedClaim := incidentClaim(t, store, mixed, "mixed")
	for i, wantErr := range []error{app.ErrRetirementMaintainerFailed, app.ErrRetirementPlanInvalid} {
		if _, err := blocked.RunToTerminal(ctx, mixedClaim); !errors.Is(err, wantErr) || readMixed() != before || reviewer.calls != i+1 {
			t.Fatalf("mixed review %d: %v calls=%d", i, err, reviewer.calls)
		}
	}
	hits, searchErr := store.Search(ctx, testScope, "Obsolete", app.DefaultReadLimits(), nil)
	if searchErr != nil {
		t.Fatal(searchErr)
	}
	for _, expected := range []domain.PageID{incidentPageID, pageID} {
		if !slices.ContainsFunc(hits, func(hit domain.PageReference) bool { return hit.ID == expected }) {
			t.Fatalf("missing searchable page %s", expected)
		}
	}
	failure := domain.Failure{Class: "retirement_planning", Reason: app.RetirementPlanInvalidCode, OperationID: string(mixed)}
	if err := store.FailClaim(ctx, testScope, mixed, mixedClaim.Lease.Token, failure); err != nil {
		t.Fatal(err)
	}
	// Simulate a pre-upgrade collision before classification counts were
	// saved. Migration 40 retries that collision and 41 retries the changed page.
	unclassified := incidentClaim(t, store, direct, "unclassified")
	failure.OperationID = string(direct)
	if err := store.FailClaim(ctx, testScope, direct, unclassified.Lease.Token, failure); err != nil {
		t.Fatal(err)
	}
	cfg := MigrationConfig{StoreDriver: StoreSQLite, StorePath: dbPath}
	if driver == "pgx" {
		cfg = MigrationConfig{StoreDriver: StorePostgres, PostgresDSN: dbPath}
	}
	for _, direction := range []domain.MigrationDirection{domain.MigrationDown, domain.MigrationDown, domain.MigrationDown, domain.MigrationUp} {
		if _, err := MigrateDatabase(ctx, cfg, direction); err != nil {
			t.Fatal(err)
		}
	}
	for op, expected := range map[domain.OperationID]domain.OperationStatus{direct: domain.StatusReceived, mixed: domain.StatusReceived} {
		if got, err := store.Operation(ctx, testScope, op); err != nil || got.Status != expected {
			t.Fatalf("after upgrade: %s, want %s, error %v", got.Status, expected, err)
		}
	}
	retried := incidentClaim(t, store, mixed, "mixed-retry")
	failure.OperationID = string(mixed)
	if err := store.FailClaim(ctx, testScope, mixed, retried.Lease.Token, failure); err != nil {
		t.Fatal(err)
	}
	staged := func(id domain.OperationID) domain.WorkClaim {
		t.Helper()
		claim := incidentClaim(t, store, id, "staged")
		write := committer.commit
		defer func() { committer.commit = write }()
		committer.commit = func(context.Context, retirementcommit.Request) (domain.ContentCommit, error) {
			return domain.ContentCommit{}, app.ErrWorkLeaseConflict
		}
		if result, err := blocked.RunToTerminal(ctx, claim); !errors.Is(err, app.ErrWorkLeaseConflict) || result.Operation.Status != domain.StatusApplying {
			t.Fatal(result.Operation.Status, err)
		}
		return claim
	}
	directService, err := app.NewRetirementPageService(content, store, store, store, committer, reviewer, app.RetirementPageOptions{ApplyCoordinator: fence})
	if err != nil {
		t.Fatal(err)
	}
	if result, e := directService.RunToTerminal(ctx, incidentClaim(t, store, direct, "direct")); e != nil || result.Operation.Status != domain.StatusCommitted {
		t.Fatal(e, result.Operation.Status)
	}
	if op, e := store.Operation(ctx, testScope, reservations[2].OperationID); e != nil || op.Status != domain.StatusFailed || len(op.Diagnostics) != 2 {
		t.Fatal(e, op.Status, op.Diagnostics)
	}
	changedClaim := staged(edited)
	path := filepath.Join(content.Root(), "wiki/concepts/edited.md")
	previous, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	newer := string(previous) + "\nConcurrent edit.\n"
	if err := os.WriteFile(path, []byte(newer), 0600); err != nil {
		t.Fatal(err)
	}
	superseded := func(claim domain.WorkClaim) {
		t.Helper()
		result, err := blocked.RunToTerminal(ctx, claim)
		if err != nil || result.Operation.Status != domain.StatusCommitted || result.Commit != nil {
			t.Fatalf("stale result %v %v", result.Operation.Status, err)
		}
	}
	superseded(changedClaim)
	if raw, err := os.ReadFile(path); err != nil || string(raw) != newer {
		t.Fatal("stale write", err)
	}
	setDesired := func(next []app.DesiredSourceOwner) {
		t.Helper()
		authority, err := store.SourceLifecycleAuthority(ctx, testScope)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.ReconcileSourceLifecycles(ctx, app.SourceLifecycleReconcileRequest{Scope: testScope, Desired: next, AuthorityGeneration: app.SourceLifecycleGeneration(next), ExpectedAuthorityEpoch: authority.Epoch, UpdatedAt: authority.UpdatedAt.Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	withdrawn := slices.Clone(desired)
	withdrawn[0].Supersedes = nil
	pauseClaim := staged(paused)
	reviewer.calls = 0
	var digest string
	writes := 0
	root := content.Root()
	var expires time.Time
	for i := range 4 {
		if i > 0 {
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			store, err = reopen()
			if err != nil {
				t.Fatal(err)
			}
			opened := store
			t.Cleanup(func() { _ = opened.Close() })
			content, err = newMaintenanceTestContent(root)
			if err != nil {
				t.Fatal(err)
			}
			fence = newHostApplyCoordinator()
			if err := bindMaintenanceTest(content, store, fence); err != nil {
				t.Fatal(err)
			}
			if _, err := content.Recover(ctx); err != nil {
				t.Fatal(err)
			}
			committer, err = newHostRetirementCommitter(fence, store, content.Workspace, content)
			if err != nil {
				t.Fatal(err)
			}
			index.SearchIndex = store
			reviewer.content = content
			time.Sleep(time.Until(expires) + 10*time.Millisecond)
		}
		write := committer.commit
		committer.commit = func(ctx context.Context, request retirementcommit.Request) (domain.ContentCommit, error) {
			writes++
			if writes == 1 {
				return domain.ContentCommit{}, app.ErrWorkLeaseConflict
			}
			return write(ctx, request)
		}
		pages, e := app.NewRetirementPageService(content, store, index, store, committer, reviewer, app.RetirementPageOptions{ApplyCoordinator: fence})
		if e != nil {
			t.Fatal(e)
		}
		blocked = pages
		claim := incidentClaim(t, store, id, fmt.Sprintf("transfer-%d", i))
		result, runErr := pages.RunToTerminal(ctx, claim)
		if i == 2 {
			checkResolutionRollback(t, db, driver, store, claim, *result.Commit, old)
		}
		for j, r := range reservations {
			op, readErr := store.Operation(ctx, testScope, r.OperationID)
			expected := domain.StatusFailed
			if i == 3 && j > 0 {
				expected = domain.StatusReceived
			}
			if readErr != nil || op.Status != expected || op.ManualRetryCount != 0 {
				t.Fatalf("retry step %d operation %d %v diagnostics %v error %v", i, j, op.Status, op.Diagnostics, readErr)
			}
		}
		verifyTransferInterfaces(t, store, content, pages, fence, old)
		var raw string
		var evidence struct{ Changed, Retries int }
		if e := db.QueryRowContext(ctx, "SELECT transfer_counts FROM knowl_retirement_operation_owners WHERE operation_id=$1", id).Scan(&raw); e != nil || json.Unmarshal([]byte(raw), &evidence) != nil || evidence.Changed != 1 || i < 3 && evidence.Retries != 0 || i == 3 && evidence.Retries != 2 {
			t.Fatal(e, raw)
		}
		reader := store.(app.TransferStatusReader)
		for range 2 {
			stats, e := reader.TransferStatus(ctx, testScope, old, true, content.Workspace)
			if e != nil || len(stats) != 1 {
				t.Fatal(stats, e)
			}
			stat := stats[0]
			if stat.Blocked < 1 || !slices.Contains(stat.Blockers, app.RetirementPlanInvalidCode) {
				t.Fatalf("missing review failure: %+v", stat)
			}
			queued := []int{2, 1, 1, 1}
			pending := []int{0, 1, 1, 0}
			ack := []int{1, 1, 1, 2}
			retries := []int{0, 0, 0, 2}
			if stat.Predecessor != old || stat.Changed != 4 || stat.Exact != 1 || stat.Rename != 0 || stat.Unresolved != 0 || stat.Blocked != 1 || stat.Unknown != 0 || stat.Unclassified != 0 || stat.Queued != queued[i] || stat.PendingProjection != pending[i] || stat.Acknowledged != ack[i] || stat.AutomaticRetries != retries[i] {
				t.Fatalf("step %d: %+v", i, stat)
			}
		}
		var receipts int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM knowl_transfer_resolutions WHERE scope=$1 AND operation_id=$2 AND predecessor_adapter=$3 AND predecessor_id=$4`, testScope, id, old.Adapter, old.SourceID).Scan(&receipts); err != nil || i < 3 && receipts != 0 || i == 3 && receipts != 1 {
			t.Fatalf("receipts %d after step %d: %v", receipts, i, err)
		}
		if i < 3 {
			wantErr := app.ErrProjection
			if i == 0 {
				wantErr = app.ErrWorkLeaseConflict
			}
			if !errors.Is(runErr, wantErr) || result.Operation.Status == domain.StatusCommitted {
				t.Fatalf("premature completion %v %v", result.Operation.Status, runErr)
			}
			if i == 1 {
				setDesired(withdrawn)
			}
			expires = time.Now().Add(200 * time.Millisecond)
			if err := store.RenewClaim(ctx, testScope, id, claim.Lease.Token, domain.WorkLease{Token: claim.Lease.Token, ExpiresAt: expires}); err != nil {
				t.Fatal(err)
			}
		} else if runErr != nil || result.Operation.Status != domain.StatusCommitted {
			t.Fatal(runErr, result.Operation.Status)
		}
		if i == 3 {
			checkRepeatedResolution(t, db, store, reopen, claim, *result.Commit, old, reservations[1].OperationID)
			checkLiveResolution(t, db, store, reopen, claim, *result.Commit, old, reservations)
		}
		if i == 0 {
			continue
		}
		current, e := content.ReadPages(ctx, testScope, []domain.PageID{pageID}, app.DefaultReadLimits())
		if e != nil || len(current) != 1 || !slices.Equal(current[0].SourceRefs, []string{app.SourceRefKey(want)}) || reviewer.calls != 1 || i > 1 && current[0].Digest != digest {
			t.Fatalf("recovery %v %v calls=%d", current, e, reviewer.calls)
		}
		digest = current[0].Digest
	}

	if _, err := blocked.RunToTerminal(ctx, pauseClaim); !errors.Is(err, app.ErrSourceLifecycleConflict) {
		t.Fatalf("withdrawn stage: %v", err)
	}
	setDesired(desired)
	superseded(pauseClaim)
	if writes != 2 || index.calls != 3 {
		t.Fatal(writes, index.calls)
	}
	found, err := store.Search(ctx, testScope, "Reviewed", app.DefaultReadLimits(), nil)
	if err != nil || !slices.ContainsFunc(found, func(p domain.PageReference) bool {
		return p.ID == pageID && slices.Equal(p.SourceRefs, []string{app.SourceRefKey(want)})
	}) {
		t.Fatal(found, err)
	}
	checkRestartedRetry(t, db, store, reopen, reservations[2].OperationID)
	checkHistoricalTransferStatus(t, db, reopen, old, direct, mixed, edited, paused)
}

func checkRestartedRetry(t *testing.T, db *sql.DB, store incidentStore, reopen func() (incidentStore, error), wantID domain.OperationID) {
	t.Helper()
	ctx := t.Context()
	// Direct invocation bypassed scheduler wakeup. Startup inspection alone
	// must reclaim the remaining released operation after a full reopen.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := reopen()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restarted.Close() }()
	var before string
	readMarker := func(dest *string) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT consumed_resolution FROM knowl_operations WHERE operation_id=$1`, wantID).Scan(dest); err != nil || *dest == "" {
			t.Fatal("missing retry receipt", err)
		}
	}
	readMarker(&before)
	picked := make(chan struct{}, 1)
	scheduler := newTestScheduler(t, restarted, runnerFunc(func(ctx context.Context, c domain.WorkClaim) (app.IngestResult, error) {
		err := restarted.Fail(ctx, c.Operation.ID, domain.Failure{Class: transferFailureClass})
		if c.Operation.ID == wantID && err == nil {
			picked <- struct{}{}
		}
		c.Operation.Status = domain.StatusFailed
		return app.IngestResult{Operation: c.Operation}, err
	}), schedulerOptions{now: time.Now})
	if err := scheduler.start(ctx); err != nil {
		t.Fatal(err)
	}
	defer stopScheduler(t, scheduler)
	select {
	case <-picked:
	case <-time.After(3 * time.Second):
		t.Fatal("retry lost across restart")
	}
	var after string
	readMarker(&after)
	if before != after {
		t.Fatal("resolution marker changed across restart")
	}
}

func TestTransferKeepsClaimAcrossRenewal(t *testing.T) {
	claim := schedulerClaim("transfer-claim")
	claim.Descriptor.RetirementPage = &domain.RetirementPageExecutionDescriptor{Transfer: &domain.TransferPage{}}
	claim.Lease.Token = "stable"
	ticks := make(chan time.Time, 1)
	ticks <- time.Now()
	store := &schedulerStore{renewCalls: make(chan struct{}, 1)}
	s := newTestScheduler(t, store, runnerFunc(func(context.Context, domain.WorkClaim) (app.IngestResult, error) { return app.IngestResult{}, nil }), schedulerOptions{renewTicks: ticks})
	stop := make(chan struct{})
	token := make(chan string, 1)
	go func() { token <- s.renew(t.Context(), stop, func() {}, claim) }()
	select {
	case <-store.renewCalls:
	case <-time.After(time.Second):
		t.Fatal("renewal failed")
	}
	close(stop)
	if got := <-token; got != claim.Lease.Token {
		t.Fatal("transfer lost ownership during renewal")
	}
	claim.Operation.RetryAttempt = s.options.retryAttempts
	result := app.IngestResult{Operation: domain.Operation{Status: domain.StatusApplying}}
	retry, err := s.handleTransientFailure(t.Context(), claim, claim.Lease.Token, &result, &app.RetirementOperationError{Stage: "projection", Code: app.RetirementProjectionFailedCode, Cause: app.ErrProjection})
	if err != nil || retry.IsZero() {
		t.Fatal("recovery exhausted", err)
	}
}

func checkRepeatedResolution(t *testing.T, db *sql.DB, store incidentStore, reopen func() (incidentStore, error), claim domain.WorkClaim, commit domain.ContentCommit, owner domain.SourceOwner, id domain.OperationID) {
	t.Helper()
	ctx := t.Context()
	marker := func() string {
		t.Helper()
		var value string
		if err := db.QueryRowContext(ctx, `SELECT consumed_resolution FROM knowl_operations WHERE operation_id=$1`, id).Scan(&value); err != nil || value == "" {
			t.Fatal("missing marker", err)
		}
		return value
	}
	before := marker()
	retry := incidentClaim(t, store, id, "retry")
	ds := []domain.MaintenanceDiagnostic{{Path: incidentObsoletePath, Target: incidentBlockedOwner, Code: app.SourceLifecycleUnownedCode}}
	if err := store.(app.OperationDiagnosticStore).SaveOperationDiagnostics(ctx, testScope, id, retry.Operation.WorkAttempt, ds); err != nil {
		t.Fatal(err)
	}
	if err := store.Fail(ctx, id, domain.Failure{Class: transferFailureClass}); err != nil {
		t.Fatal(err)
	}
	peer, err := reopen()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = peer.Close() }()
	done := make(chan error, 2)
	for _, worker := range []incidentStore{store, peer} {
		go func() {
			done <- worker.(transferAck).CommitTransferOutcome(ctx, claim, commit, []domain.SourceOwner{owner})
		}()
	}
	for range 2 {
		if err := <-done; !errors.Is(err, app.ErrWorkLeaseConflict) {
			t.Fatalf("expired claim: %v", err)
		}
	}
	op, err := store.Operation(ctx, testScope, id)
	if err != nil || op.Status != domain.StatusFailed || marker() != before {
		t.Fatal("repeated retry", op.Status, err)
	}
}

// Inject a failure in the final acknowledgement after the retry writes.
// The next restart must see neither receipts nor released maintenance work.
func checkResolutionRollback(t *testing.T, db *sql.DB, driver string, store incidentStore, claim domain.WorkClaim, commit domain.ContentCommit, owner domain.SourceOwner) {
	t.Helper()
	ctx := t.Context()
	exec := func(statement string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if driver == "sqlite" {
		exec(`CREATE TRIGGER interrupt_ack BEFORE UPDATE OF status ON knowl_operations WHEN NEW.status='committed' BEGIN SELECT RAISE(ABORT,'interrupted'); END`)
		defer exec(`DROP TRIGGER interrupt_ack`)
	} else {
		exec(`CREATE FUNCTION interrupt_ack() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'interrupted'; END $$`)
		defer exec(`DROP FUNCTION interrupt_ack()`)
		exec(`CREATE TRIGGER interrupt_ack BEFORE UPDATE OF status ON knowl_operations FOR EACH ROW WHEN (NEW.status='committed') EXECUTE FUNCTION interrupt_ack()`)
		defer exec(`DROP TRIGGER interrupt_ack ON knowl_operations`)
	}
	if err := store.(transferAck).CommitTransferOutcome(ctx, claim, commit, []domain.SourceOwner{owner}); err == nil || errors.Is(err, app.ErrWorkLeaseConflict) {
		t.Fatalf("missing rollback: %v", err)
	}
}

type transferAck interface {
	CommitTransferOutcome(ctx context.Context, claim domain.WorkClaim, commit domain.ContentCommit, resolved []domain.SourceOwner) error
}

// Exercise the host used by source status and the HTTP endpoint at each
// interrupted publication boundary, before renewing the work lease.
func verifyTransferInterfaces(t *testing.T, store incidentStore, content *hostMaintenanceContent, pages *app.RetirementPageService, fence app.ApplyCoordinator, owner domain.SourceOwner) {
	t.Helper()
	control, err := app.NewSourceRetirementCoordinator(app.SourceRetirementCoordinatorDependencies{Scope: testScope, Lifecycles: store, Provenance: content.Workspace, Pages: pages, Operations: store, Projection: content.Workspace, ApplyCoordinator: fence})
	if err != nil {
		t.Fatal(err)
	}
	host := &Host{retirementControl: control, retirementControls: map[domain.ScopeRef]*app.SourceRetirementCoordinator{testScope: control}}
	service, err := app.NewOperatorService(testScope, app.OperatorReaders{Retirements: operatorRetirementReader{host: host}}, app.OperatorOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cli, err := host.SourceRetirementStatus(t.Context(), owner)
	if err != nil || len(cli.Transfers) != 1 {
		t.Fatal(err, cli.Transfers)
	}
	request := httptest.NewRequest(http.MethodGet, "/operator/v1/source-retirement?adapter="+string(owner.Adapter)+"&source_id="+string(owner.SourceID), nil)
	w := httptest.NewRecorder()
	server.NewOperatorHandler(service, func() bool { return true }).ServeHTTP(w, request)
	var api domain.SourceRetirementStatus
	if err := json.Unmarshal(w.Body.Bytes(), &api); err != nil || w.Code != http.StatusOK || !reflect.DeepEqual(cli.Transfers, api.Transfers) {
		t.Fatal(err, w.Code, api.Transfers, cli.Transfers)
	}
}

// Exercise durable snapshots after the scheduler and all writers have stopped.
// Reuse the incident's committed rows to model pre-upgrade and retained evidence.
func checkHistoricalTransferStatus(t *testing.T, db *sql.DB, reopen func() (incidentStore, error), owner domain.SourceOwner, direct, mixed, edited, paused domain.OperationID) {
	t.Helper()
	ctx := t.Context()
	set := func(query string, args ...any) {
		t.Helper()
		res, err := db.ExecContext(ctx, query, args...)
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			t.Fatal(n)
		}
	}
	read := func() domain.TransferStatus {
		t.Helper()
		peer, err := reopen()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = peer.Close() }()
		stats, err := peer.(app.TransferStatusReader).TransferStatus(ctx, testScope, owner, true, nil)
		if err != nil || len(stats) != 1 {
			t.Fatal(stats, err)
		}
		return stats[0]
	}
	initial := read()
	if initial.Blocked != 1 || initial.Acknowledged != 2 || initial.Queued != 0 || initial.Changed != 3 || initial.Exact != 1 || initial.Unknown != 0 {
		t.Fatal(initial)
	}
	// A missing legacy count cannot be interpreted as a completed page.
	set("UPDATE knowl_retirement_operation_owners SET transfer_counts=NULL WHERE operation_id=$1", direct)
	expected := initial
	expected.Acknowledged--
	expected.Unknown++
	expected.Unclassified++
	expected.Changed--
	expected.Blockers = append([]string{"transfer.evidence_unknown"}, expected.Blockers...)
	if got := read(); !reflect.DeepEqual(got, expected) {
		t.Fatal(got, expected)
	}
	// Persist a partial publication with a rename and one retained citation.
	var raw string
	if err := db.QueryRowContext(ctx, "SELECT transfer_counts FROM knowl_retirement_operation_owners WHERE operation_id=$1", mixed).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var c struct {
		Generation         uint64
		Rename, Unresolved int
	}
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	c.Rename, c.Unresolved = 1, 1
	data, _ := json.Marshal(c)
	set("UPDATE knowl_retirement_operation_owners SET transfer_counts=$1 WHERE operation_id=$2", string(data), direct)
	expected.Unknown, expected.Unclassified = 0, 0
	expected.Blocked++
	expected.Rename, expected.Unresolved = 1, 1
	expected.Blockers[0] = app.RetirementReferencesRemainCode
	if got := read(); !reflect.DeepEqual(got, expected) {
		t.Fatal(got, expected)
	}
	// Repeated attempts for this same page must not increase the inventory.
	for _, id := range []domain.OperationID{edited, paused} {
		set("UPDATE knowl_retirement_operation_owners SET page_id=(SELECT page_id FROM knowl_retirement_operation_owners WHERE operation_id=$1) WHERE operation_id=$2", direct, id)
	}
	if got := read(); !reflect.DeepEqual(got, expected) {
		t.Fatal(got, expected)
	}
	set("UPDATE knowl_operations SET status='received',commit_generation='' WHERE operation_id=$1", edited)
	expected.Queued++
	expected.Blocked--
	expected.Rename, expected.Unresolved = 0, 0
	expected.Changed++
	expected.Blockers = expected.Blockers[1:]
	if got := read(); !reflect.DeepEqual(got, expected) {
		t.Fatal(got, expected)
	}
}

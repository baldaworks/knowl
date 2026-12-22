package knowl

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	domain "github.com/baldaworks/knowl/pkg/knowl/types"
)

const transferFailureClass = "test.transfer_failure"

// Recreate the pre-ack state in the isolated incident database. Acquire a real
// work lease for each delivery, so rejection cannot come from a spent token.
func checkLiveResolution(t *testing.T, db *sql.DB, store incidentStore, reopen func() (incidentStore, error), published domain.WorkClaim, commit domain.ContentCommit, owner domain.SourceOwner, reservations []app.MaintenanceReservation) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	exec := func(query string, args ...any) {
		t.Helper()
		result, err := db.ExecContext(ctx, query, args...)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			t.Fatal("fixture row count", n, err)
		}
	}
	assertCredits := func(want int) {
		t.Helper()
		var data string
		var counts struct{ Retries int }
		if err := db.QueryRowContext(ctx, "SELECT transfer_counts FROM knowl_retirement_operation_owners WHERE scope=$1 AND operation_id=$2 AND source_adapter=$3 AND source_id=$4", testScope, published.Operation.ID, owner.Adapter, owner.SourceID).Scan(&data); err != nil || json.Unmarshal([]byte(data), &counts) != nil || counts.Retries != want {
			t.Fatal("retry credits", counts.Retries, want, err)
		}
	}
	// Expired concurrent deliveries have already been rejected.
	assertCredits(2)
	one, two := reservations[1].OperationID, reservations[2].OperationID
	read := func(id domain.OperationID) (domain.OperationStatus, string, int) {
		t.Helper()
		var status domain.OperationStatus
		var marker string
		var manual int
		if err := db.QueryRowContext(ctx, `SELECT status,consumed_resolution,manual_retry_count FROM knowl_operations WHERE operation_id=$1`, id).Scan(&status, &marker, &manual); err != nil {
			t.Fatal(err)
		}
		return status, marker, manual
	}
	_, original, _ := read(one)
	_, both, _ := read(two)
	if original == "" || both == "" || original == both {
		t.Fatal("missing distinct receipt sets")
	}
	// Same maintenance revision and blockers in another scope.
	foreign := seedForeignRetry(t, db, store, one)
	live := func(i int) domain.WorkClaim {
		t.Helper()
		exec(`UPDATE knowl_operations SET status='applying',commit_generation='' WHERE operation_id=$1 AND status='committed'`, published.Operation.ID)
		return incidentClaim(t, store, published.Operation.ID, fmt.Sprintf("ack-%d", i))
	}
	ack := func(claim domain.WorkClaim) error {
		return store.(transferAck).CommitTransferOutcome(ctx, claim, commit, []domain.SourceOwner{owner})
	}
	if err := ack(live(0)); err != nil {
		t.Fatal(err)
	}
	if s, m, n := read(one); s != domain.StatusFailed || m != original || n != 0 {
		t.Fatal("consumed proof reused", s, m, n)
	}

	assertCredits(2)
	manualOnly, err := store.RetrySourceMaintenance(ctx, app.SourceMaintenanceRetryRequest{Scope: testScope, SourceID: incidentSourceID, FailureClasses: []string{transferFailureClass}})
	if err != nil || manualOnly.Requeued != 1 {
		t.Fatal(manualOnly, err)
	}
	assertCredits(2)
	exec("UPDATE knowl_operations SET manual_retry_count=0 WHERE operation_id=$1", one)
	const priorPath = "wiki/concepts/direct.md"
	ds, err := app.EncodeMaintenanceDiagnostics([]domain.MaintenanceDiagnostic{
		{Path: priorPath, Code: app.SourceLifecycleUnownedCode, Target: incidentBlockedOwner},
		{Path: incidentObsoletePath, Code: app.SourceLifecycleUnownedCode, Target: incidentBlockedOwner},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct {
		name, mutate, restore string
		value                 any
	}{
		{"binding", `UPDATE knowl_transfer_resolutions SET binding_generation=binding_generation+1 WHERE scope='local' AND path=$1`, `UPDATE knowl_transfer_resolutions SET binding_generation=binding_generation-1 WHERE scope='local' AND path=$1`, priorPath},
		{"digest", `UPDATE knowl_transfer_resolutions SET digest='stale' WHERE scope='local' AND path=$1`, `UPDATE knowl_transfer_resolutions SET digest=(SELECT digest FROM knowl_pages WHERE scope='local' AND path=$1) WHERE scope='local' AND path=$1`, priorPath},
		{"operation", `UPDATE knowl_source_documents SET maintenance_operation_id='replacement' WHERE maintenance_operation_id=$1`, `UPDATE knowl_source_documents SET maintenance_operation_id=$1 WHERE maintenance_operation_id='replacement'`, two},
		{"revision", `UPDATE knowl_source_documents SET maintenance_revision='obsolete' WHERE maintenance_operation_id=$1`, `UPDATE knowl_source_documents SET maintenance_revision=revision WHERE maintenance_operation_id=$1`, two},
		{"generation", `UPDATE knowl_source_documents SET maintenance_generation='stale' WHERE maintenance_operation_id=$1`, `UPDATE knowl_source_documents SET maintenance_generation=(SELECT maintenance_generation FROM knowl_operations WHERE operation_id=$1) WHERE maintenance_operation_id=$1`, two},
		{"work lease", `UPDATE knowl_operations SET work_lease_token='active',work_lease_expires_at='2099-01-01T00:00:00Z' WHERE operation_id=$1`, `UPDATE knowl_operations SET work_lease_token='' WHERE operation_id=$1`, two},
		{"apply lease", `UPDATE knowl_operations SET lease_token='active',lease_expires_at='2099-01-01T00:00:00Z' WHERE operation_id=$1`, `UPDATE knowl_operations SET lease_token='' WHERE operation_id=$1`, two},
	} {
		exec(`UPDATE knowl_operations SET status='failed',failure_class='source',failure_diagnostics=$1,consumed_resolution='' WHERE operation_id=$2`, ds, two)
		exec(`UPDATE knowl_operations SET consumed_resolution='',status='failed',failure_class='source',failure_diagnostics=(SELECT failure_diagnostics FROM knowl_operations WHERE operation_id=$1) WHERE operation_id=$2`, foreign, one)
		exec(tc.mutate, tc.value)
		if err := ack(live(i + 1)); err != nil {
			t.Fatal(tc.name, err)
		}
		exec(tc.restore, tc.value)
		if s, m, n := read(two); s != domain.StatusFailed || m != "" || n != 0 {
			t.Fatal(tc.name, s, m, n)
		}
		if s, m, n := read(one); s != domain.StatusReceived || m != original || n != 0 {
			t.Fatal(tc.name, "lost independent retry", s, m, n)
		}
	}
	peer, err := reopen()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = peer.Close() }()
	// The second operation is eligible again and remains queued for the
	// subsequent restart. Only the first is selected by the explicit retry.
	exec(`UPDATE knowl_operations SET consumed_resolution='',status='failed',failure_class='race',failure_diagnostics=(SELECT failure_diagnostics FROM knowl_operations WHERE operation_id=$1) WHERE operation_id=$2`, foreign, one)
	claim := live(100)
	start := make(chan struct{})
	done := make(chan error, 1)
	go func() { <-start; done <- ack(claim) }()
	close(start)
	manual, manualErr := peer.RetrySourceMaintenance(ctx, app.SourceMaintenanceRetryRequest{Scope: testScope, SourceID: incidentSourceID, FailureClasses: []string{"race"}})
	if e := <-done; e != nil {
		t.Fatal("auto ack", e)
	}
	if manualErr != nil && !errors.Is(manualErr, app.ErrSourceRetryConflict) {
		t.Fatal("manual", manualErr)
	}
	s, m, n := read(one)
	validWinner := n == 1 && m == "" || n == 0 && m == original
	if s != domain.StatusReceived || int64(n) != manual.Requeued || !validWinner {
		t.Fatal("race outcome", s, m, n, manual, manualErr)
	}
	if s, m, n := read(two); s != domain.StatusReceived || m != both || n != 0 {
		t.Fatal("lost second retry", s, m, n)
	}
	assertCredits(2 - n)
	ready, err := store.ResumeReady(ctx, testScope, 20)
	if err != nil || !slices.Contains(ready, one) || !slices.Contains(ready, two) || slices.Contains(ready, reservations[0].OperationID) {
		t.Fatalf("ready after concurrent retry: %v %v", ready, err)
	}
	for _, other := range []domain.OperationID{foreign, reservations[0].OperationID} {
		if s, m, n := read(other); s != domain.StatusFailed || m != "" || n != 0 {
			t.Fatal("unrelated failure changed", s, m, n)
		}
	}
}

func seedForeignRetry(t *testing.T, db *sql.DB, store incidentStore, id domain.OperationID) domain.OperationID {
	t.Helper()
	ctx := t.Context()
	op, err := store.Operation(ctx, testScope, id)
	if err != nil {
		t.Fatal(err)
	}
	const scope domain.ScopeRef = "foreign"
	key := op.Key
	key.Scope = scope
	foreign, err := app.SourceOperationID(key)
	if err != nil {
		t.Fatal(err)
	}
	var data string
	if err := db.QueryRowContext(ctx, `SELECT accepted_source FROM knowl_source_documents WHERE maintenance_operation_id=$1`, id).Scan(&data); err != nil {
		t.Fatal(err)
	}
	var source domain.AcceptedSource
	if err := json.Unmarshal([]byte(data), &source); err != nil {
		t.Fatal(err)
	}
	source.Scope = scope
	raw, err := json.Marshal(source)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO knowl_sources(scope,source_id,source_type,config_digest,created_at,updated_at)
 SELECT $1,source_id,source_type,config_digest,created_at,updated_at FROM knowl_sources WHERE scope=$2 AND source_id=$3`, scope, testScope, incidentSourceID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO knowl_operations(operation_id,scope,source_adapter,source_id,source_version,source_digest,schema_digest,status,failure_class,failure_diagnostics,created_at,updated_at,work_ready_at,maintenance_generation,configured_source_id)
 SELECT $1,$2,source_adapter,source_id,source_version,source_digest,schema_digest,status,failure_class,failure_diagnostics,created_at,updated_at,work_ready_at,maintenance_generation,configured_source_id FROM knowl_operations WHERE operation_id=$3`, foreign, scope, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO knowl_source_documents(scope,source_id,document_id,revision,accepted_source,last_seen_run_id,created_at,updated_at,maintenance_revision,maintenance_operation_id,maintenance_generation)
 SELECT $1,source_id,document_id,revision,$2,last_seen_run_id,created_at,updated_at,maintenance_revision,$3,maintenance_generation FROM knowl_source_documents WHERE maintenance_operation_id=$4`, scope, string(raw), foreign, id); err != nil {
		t.Fatal(err)
	}
	return foreign
}

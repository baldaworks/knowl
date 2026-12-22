package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/operationlist"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/operationpayload"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/supersession"
	"github.com/baldaworks/knowl/pkg/knowl/types"
)

// Reserve creates or returns the operation for one source revision.
func (store *Store) Reserve(ctx context.Context, key knowl.OperationKey, meta knowl.OperationMeta) (app.OperationReservation, error) {
	if strings.TrimSpace(string(key.Scope)) == "" || strings.TrimSpace(key.Source.Adapter) == "" || strings.TrimSpace(key.Source.ID) == "" || strings.TrimSpace(key.Version.Version) == "" || strings.TrimSpace(key.Version.Digest) == "" {
		return app.OperationReservation{}, fmt.Errorf("operation key is incomplete: %w", ErrConflict)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	operationID, err := app.SourceOperationID(key)
	if err != nil {
		return app.OperationReservation{}, fmt.Errorf("operation key is incomplete: %w", ErrConflict)
	}
	var descriptor knowl.ExecutionDescriptor
	hasDescriptor := meta.AcceptedSource != (knowl.AcceptedSource{}) ||
		meta.Schema.Scope != "" || meta.Schema.Digest != "" || meta.Schema.Version != "" || len(meta.Schema.Content) != 0
	if hasDescriptor {
		var err error
		descriptor, err = app.ExecutionDescriptorFromMeta(operationID, key, meta)
		if err != nil {
			return app.OperationReservation{}, err
		}
	}
	priority, err := operationpayload.WorkPriority(meta.Priority)
	if err != nil {
		return app.OperationReservation{}, err
	}
	encodedSourceDocument, err := encodeAcceptedSourceDocument(descriptor.Source.SourceDocument)
	if err != nil {
		return app.OperationReservation{}, err
	}
	now := meta.CreatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	insert, err := store.db.ExecContext(ctx, `
		INSERT INTO knowl_operations (
			operation_id, scope, source_adapter, source_id, source_version, source_digest,
			schema_digest, status, created_at, updated_at, accepted_media_type,
			source_manifest_ref, accepted_source_document, schema_version, schema_snapshot, work_ready_at,
			maintenance_generation, configured_source_id, created_at_sort, work_priority
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(scope,source_adapter,source_id,source_version,maintenance_generation) DO NOTHING`,
		operationID, key.Scope, key.Source.Adapter, key.Source.ID, key.Version.Version, key.Version.Digest,
		meta.SchemaDigest, knowl.StatusReceived, now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano),
		descriptor.Source.MediaType, descriptor.Source.ManifestRef, encodedSourceDocument, descriptor.Schema.Version,
		nullBytes(descriptor.Schema.Content), now.Format(time.RFC3339Nano), key.MaintenanceGeneration, operationlist.SourceID(encodedSourceDocument), operationlist.SortTime(now), priority)
	if err != nil {
		return app.OperationReservation{}, fmt.Errorf("reserve operation: %w", err)
	}
	created, err := insert.RowsAffected()
	if err != nil {
		return app.OperationReservation{}, fmt.Errorf("inspect reservation: %w", err)
	}
	if created == 0 {
		var existingID, existingDigest, existingSourceDocument string
		err = store.db.QueryRowContext(ctx, `
		SELECT operation_id, source_digest, accepted_source_document
		FROM knowl_operations
		WHERE scope = ? AND source_adapter = ? AND source_id = ? AND source_version = ? AND maintenance_generation = ?`,
			key.Scope, key.Source.Adapter, key.Source.ID, key.Version.Version, key.MaintenanceGeneration).Scan(&existingID, &existingDigest, &existingSourceDocument)
		if err != nil {
			return app.OperationReservation{}, fmt.Errorf("read existing reservation: %w", err)
		}

		if existingDigest != key.Version.Digest {
			return app.OperationReservation{}, ErrConflict
		}
		if encodedSourceDocument != "" && existingSourceDocument == "" {
			if _, updateErr := store.db.ExecContext(ctx, `UPDATE knowl_operations SET accepted_source_document = ?, configured_source_id = ? WHERE operation_id = ? AND accepted_source_document = ''`, encodedSourceDocument, operationlist.SourceID(encodedSourceDocument), existingID); updateErr != nil {
				return app.OperationReservation{}, fmt.Errorf("enrich operation source document: %w", updateErr)
			}
		}
		operation, readErr := store.Operation(ctx, key.Scope, knowl.OperationID(existingID))
		if readErr != nil {
			return app.OperationReservation{}, readErr
		}
		if hasDescriptor {
			descriptor, readErr = store.Execution(ctx, key.Scope, operation.ID)
			if readErr != nil {
				return app.OperationReservation{}, readErr
			}
		}
		return app.OperationReservation{Operation: operation, Descriptor: descriptor}, nil
	}
	operation, readErr := store.Operation(ctx, key.Scope, operationID)
	return app.OperationReservation{Operation: operation, Descriptor: descriptor, New: true}, readErr
}

// ReserveOperation creates or replays one generic operation.
func (store *Store) ReserveOperation(ctx context.Context, identity knowl.OperationIdentity, descriptor knowl.ExecutionDescriptor) (app.OperationReservation, error) {
	id, err := app.OperationIDForIdentity(identity)
	if err != nil || descriptor.OperationID != id || app.ValidateOperationDescriptor(identity, descriptor) != nil {
		return app.OperationReservation{}, app.ErrExecutionDescriptorUnavailable
	}
	payload, err := operationpayload.Encode(descriptor)
	if err != nil {
		return app.OperationReservation{}, err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return app.OperationReservation{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var existingScope, existingKind, existingPayload string
	err = tx.QueryRowContext(ctx, `SELECT scope, work_kind, execution_payload FROM knowl_operations WHERE operation_id = ?`, id).
		Scan(&existingScope, &existingKind, &existingPayload)
	if err == nil {
		if existingScope != string(identity.Scope) || existingKind != string(identity.Kind) || existingPayload != payload {
			return app.OperationReservation{}, ErrConflict
		}
		if err := supersession.Associate(ctx, tx, identity.Scope, descriptor, scanExecution); err != nil {
			return app.OperationReservation{}, err
		}
		if err := tx.Commit(); err != nil {
			return app.OperationReservation{}, err
		}
		operation, readErr := store.Operation(ctx, identity.Scope, id)
		if readErr != nil {
			return app.OperationReservation{}, readErr
		}
		stored, readErr := store.Execution(ctx, identity.Scope, id)
		return app.OperationReservation{Operation: operation, Descriptor: stored}, readErr
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return app.OperationReservation{}, fmt.Errorf("inspect generic operation: %w", err)
	}
	createdAt := time.Now().UTC()
	now := createdAt.Format(time.RFC3339Nano)
	sourceAdapter, sourceID, sourceVersion, sourceDigest := "", "", string(id), ""
	if descriptor.Kind == knowl.WorkSourceRetirementPage {
		sourceAdapter = string(descriptor.RetirementPage.Owner.Adapter)
		sourceID = string(descriptor.RetirementPage.Owner.SourceID)
		sourceVersion = string(descriptor.RetirementPage.PageID)
		sourceDigest = descriptor.RetirementPage.RetirementGeneration
		if descriptor.RetirementPage.Transfer != nil {
			sourceVersion = string(id)
		}
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO knowl_operations (
			operation_id, scope, source_adapter, source_id, source_version, source_digest,
			schema_digest, status, created_at, updated_at, accepted_media_type,
			source_manifest_ref, accepted_source_document, schema_version, schema_snapshot, work_ready_at,
			work_kind, execution_payload, created_at_sort
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', '', ?, ?, ?, ?, ?, ?)`,
		id, identity.Scope, sourceAdapter, sourceID, sourceVersion, sourceDigest, descriptor.Schema.Digest, knowl.StatusReceived, now, now,
		descriptor.Schema.Version, descriptor.Schema.Content, now, identity.Kind, payload, operationlist.SortTime(createdAt))
	if err != nil {
		return app.OperationReservation{}, fmt.Errorf("reserve generic operation: %w", err)
	}
	if err := supersession.Associate(ctx, tx, identity.Scope, descriptor, scanExecution); err != nil {
		return app.OperationReservation{}, err
	}
	if err := tx.Commit(); err != nil {
		return app.OperationReservation{}, err
	}
	operation, readErr := store.Operation(ctx, identity.Scope, id)
	return app.OperationReservation{Operation: operation, Descriptor: descriptor, New: true}, readErr
}

func encodeAcceptedSourceDocument(document knowl.SourceDocument) (string, error) {
	if document == (knowl.SourceDocument{}) {
		return "", nil
	}
	encoded, err := json.Marshal(document)
	if err != nil {
		return "", fmt.Errorf("encode accepted source document: %w", err)
	}
	return string(encoded), nil
}

func nullBytes(value []byte) any {
	if len(value) == 0 {
		return nil
	}
	return value
}

// SavePlan persists a redacted plan digest and advances the operation.
func (store *Store) SavePlan(ctx context.Context, id knowl.OperationID, summary knowl.PlanSummary) error {
	if strings.TrimSpace(summary.Digest) == "" {
		return fmt.Errorf("plan digest is required: %w", ErrConflict)
	}
	if summary.FileCount < 0 || int64(summary.FileCount) > 2147483647 {
		return fmt.Errorf("plan file count is invalid: %w", ErrConflict)
	}
	diagnostics, err := app.EncodeMaintenanceDiagnostics(summary.Diagnostics)
	if err != nil {
		return fmt.Errorf("maintenance diagnostics are invalid: %w", ErrConflict)
	}
	return store.transition(ctx, id, func(tx *sql.Tx, current operationRow) error {
		if current.status == knowl.StatusPlanned {
			var sameDigest bool
			if err := tx.QueryRowContext(ctx, `SELECT plan_digest = ? FROM knowl_operations WHERE operation_id = ?`, summary.Digest, id).Scan(&sameDigest); err != nil {
				return fmt.Errorf("compare plan digest: %w", err)
			}
			if sameDigest && (!current.planFileCount.Valid || current.planFileCount.Int64 == int64(summary.FileCount)) &&
				(current.maintenanceDiagnostics == diagnostics || current.maintenanceDiagnostics == "" && diagnostics == "[]") {
				return nil
			}
			return fmt.Errorf("plan digest differs: %w", ErrConflict)
		}
		if current.status != knowl.StatusReceived {
			return invalidTransition(current.status, knowl.StatusPlanned)
		}
		return updateOperationTx(ctx, tx, id, `status = ?, plan_digest = ?, maintenance_diagnostics = ?, updated_at = ?, plan_file_count = ?`, knowl.StatusPlanned, summary.Digest, diagnostics, nowString(), summary.FileCount)
	})
}

// MarkAwaitingReview marks an operation that needs explicit apply.
func (store *Store) MarkAwaitingReview(ctx context.Context, id knowl.OperationID) error {
	return store.transition(ctx, id, func(tx *sql.Tx, current operationRow) error {
		if current.status == knowl.StatusAwaitingReview {
			return nil
		}
		if current.status != knowl.StatusPlanned {
			return invalidTransition(current.status, knowl.StatusAwaitingReview)
		}
		return updateOperationTx(ctx, tx, id, `status = ?, updated_at = ?`, knowl.StatusAwaitingReview, nowString())
	})
}

// MarkApplying claims an operation with a lease.
func (store *Store) MarkApplying(ctx context.Context, id knowl.OperationID, lease knowl.Lease) error {
	if strings.TrimSpace(lease.Token) == "" || lease.ExpiresAt.IsZero() {
		return fmt.Errorf("lease token and expiry are required: %w", ErrConflict)
	}
	return store.transition(ctx, id, func(tx *sql.Tx, current operationRow) error {
		now := time.Now().UTC()
		if current.status == knowl.StatusApplying {
			expiresAt, err := parseOptionalTime(current.leaseExpiresAt)
			if err != nil {
				return err
			}
			if expiresAt.After(now) {
				return ErrLeaseConflict
			}
		} else if current.status != knowl.StatusPlanned && current.status != knowl.StatusAwaitingReview {
			return invalidTransition(current.status, knowl.StatusApplying)
		}
		return updateOperationTx(ctx, tx, id, `status = ?, attempt = attempt + 1, lease_token = ?, lease_expires_at = ?, updated_at = ?`, knowl.StatusApplying, lease.Token, lease.ExpiresAt.UTC().Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
	})
}

// CommitOutcome marks a canonical content commit as complete.
func (store *Store) CommitOutcome(ctx context.Context, id knowl.OperationID, commit knowl.ContentCommit) error {
	return store.commitOutcome(ctx, id, commit, "", nil)
}

func (store *Store) CommitTransferOutcome(ctx context.Context, claim knowl.WorkClaim, commit knowl.ContentCommit, resolved []knowl.SourceOwner) error {
	if claim.Lease.Token == "" || claim.Descriptor.RetirementPage == nil || claim.Descriptor.RetirementPage.Transfer == nil || claim.Operation.ID != claim.Descriptor.OperationID {
		return app.ErrWorkLeaseConflict
	}
	return store.commitOutcome(ctx, claim.Operation.ID, commit, claim.Lease.Token, resolved)
}

func (store *Store) commitOutcome(ctx context.Context, id knowl.OperationID, commit knowl.ContentCommit, token string, resolved []knowl.SourceOwner) error {
	if strings.TrimSpace(commit.Generation) == "" {
		return fmt.Errorf("commit generation is required: %w", ErrConflict)
	}
	if commit.OperationID != "" && knowl.OperationID(commit.OperationID) != id {
		return fmt.Errorf("commit belongs to %q, want %q: %w", commit.OperationID, id, ErrConflict)
	}
	diagnostics, err := app.EncodeMaintenanceDiagnostics(commit.Diagnostics)
	if err != nil {
		return fmt.Errorf("maintenance diagnostics are invalid: %w", ErrConflict)
	}
	return store.transition(ctx, id, func(tx *sql.Tx, current operationRow) error {
		if token != "" {
			result, err := tx.ExecContext(ctx, `UPDATE knowl_operations SET work_lease_token=work_lease_token WHERE operation_id=$1 AND work_lease_token=$2 AND julianday(work_lease_expires_at)>julianday('now')`, id, token)
			if err != nil {
				return err
			}
			if n, _ := result.RowsAffected(); n != 1 {
				return app.ErrWorkLeaseConflict
			}
		}
		if current.maintenanceDiagnostics != diagnostics && (current.maintenanceDiagnostics != "" || diagnostics != "[]") {
			return fmt.Errorf("maintenance diagnostics differ: %w", ErrConflict)
		}
		if current.status == knowl.StatusCommitted {
			if current.commitGeneration == commit.Generation {
				return nil
			}
			return fmt.Errorf("commit generation differs: %w", ErrConflict)
		}
		if current.status != knowl.StatusApplying {
			return invalidTransition(current.status, knowl.StatusCommitted)
		}
		if len(resolved) > 0 {
			if err := supersession.Record(ctx, tx, commit, resolved, nowString(), false); err != nil {
				return err
			}
		}
		return updateOperationTx(ctx, tx, id, `status = ?, commit_generation = ?, failure_class = '', failure_reason = '',
			lease_token = '', lease_expires_at = '', work_lease_token = '', work_lease_expires_at = '', updated_at = ?`,
			knowl.StatusCommitted, commit.Generation, nowString())
	})
}

// Fail records stable redacted failure metadata.
func (store *Store) Fail(ctx context.Context, id knowl.OperationID, failure knowl.Failure) error {
	if !app.ValidateSafeFailure(failure, false) {
		return fmt.Errorf("safe failure metadata is required: %w", ErrConflict)
	}
	return store.transition(ctx, id, func(tx *sql.Tx, current operationRow) error {
		if current.status == knowl.StatusFailed {
			if current.failureClass == failure.Class && current.failureReason == failure.Reason {
				return nil
			}
			return fmt.Errorf("failure class differs: %w", ErrConflict)
		}
		if current.status == knowl.StatusCommitted {
			return invalidTransition(current.status, knowl.StatusFailed)
		}
		return updateOperationTx(ctx, tx, id, `status = ?, failure_class = ?, failure_reason = ?,
			lease_token = '', lease_expires_at = '', work_lease_token = '', work_lease_expires_at = '', updated_at = ?`,
			knowl.StatusFailed, failure.Class, failure.Reason, nowString())
	})
}

// Operation reads one operation within its scope.
func (store *Store) Operation(ctx context.Context, scope knowl.ScopeRef, id knowl.OperationID) (knowl.Operation, error) {
	var operation knowl.Operation
	var sourceAdapter, sourceID, sourceVersion, sourceDigest, schemaDigest, maintenanceGeneration, maintenanceDiagnostics string
	var kind, status, failureClass, failureReason, readyAt, updatedAt string
	var retrievalReport, contextReport, correctionReport sql.NullString
	var planDigest string
	var planFileCount sql.NullInt64
	err := store.db.QueryRowContext(ctx, `
		SELECT operation_id, work_kind, source_adapter, source_id, source_version, source_digest, maintenance_generation,
		       schema_digest, status, attempt, work_attempt, retry_attempt, manual_retry_count,
		       failure_class, failure_reason, maintenance_diagnostics, work_ready_at, updated_at, retrieval_report, retrieval_report_attempt, `+operationContextColumn+`, `+operationCorrectionColumn+`, `+operationPlanDigestColumn+`, plan_file_count
		FROM knowl_operations WHERE scope = ? AND operation_id = ?`, scope, id).
		Scan(&operation.ID, &kind, &sourceAdapter, &sourceID, &sourceVersion, &sourceDigest, &maintenanceGeneration,
			&schemaDigest, &status, &operation.Attempt, &operation.WorkAttempt, &operation.RetryAttempt,
			&operation.ManualRetryCount, &failureClass, &failureReason, &maintenanceDiagnostics, &readyAt, &updatedAt, &retrievalReport, &operation.RetrievalAttempt, &contextReport, &correctionReport, &planDigest, &planFileCount)
	if errors.Is(err, sql.ErrNoRows) {
		return knowl.Operation{}, ErrNotFound
	}
	if err != nil {
		return knowl.Operation{}, fmt.Errorf("read operation: %w", err)
	}
	parsed, err := time.Parse(time.RFC3339Nano, updatedAt)
	if err != nil {
		return knowl.Operation{}, fmt.Errorf("parse operation time: %w", err)
	}
	operation.Kind = knowl.WorkKind(kind)
	if operation.Kind == "" || operation.Kind == knowl.WorkSourceMaintenance {
		operation.Kind = knowl.WorkSourceMaintenance
		operation.Key = knowl.OperationKey{Scope: scope, Source: knowl.SourceRef{Adapter: sourceAdapter, ID: sourceID}, Version: knowl.SourceVersion{Version: sourceVersion, Digest: sourceDigest}, MaintenanceGeneration: maintenanceGeneration}
	} else if operation.Kind != knowl.WorkHierarchy && operation.Kind != knowl.WorkSourceRetirementPage {
		return knowl.Operation{}, app.ErrExecutionDescriptorUnavailable
	}
	operation.Status = knowl.OperationStatus(status)
	operation.UpdatedAt = parsed
	operation.ReadyAt, err = parseOptionalTime(readyAt)
	if err != nil {
		return knowl.Operation{}, fmt.Errorf("parse operation readiness: %w", err)
	}
	if failureClass != "" {
		operation.Failure = &knowl.Failure{Class: failureClass, Reason: failureReason, OperationID: string(operation.ID)}
	}
	operation.Diagnostics, err = app.DecodeMaintenanceDiagnostics(maintenanceDiagnostics)
	if err != nil {
		return knowl.Operation{}, fmt.Errorf("decode maintenance diagnostics: %w", err)
	}
	failureItems, err := store.operationFailureDiagnostics(ctx, scope, id)
	if err != nil {
		return knowl.Operation{}, err
	}
	operation.Diagnostics, err = app.NormalizeMaintenanceDiagnostics(append(operation.Diagnostics, failureItems...))
	if err != nil {
		return knowl.Operation{}, err
	}
	operation.Retrieval, operation.RetrievalAttempt, err = app.DecodeOperationRetrieval(retrievalReport.String, operation.RetrievalAttempt, operation.WorkAttempt)
	if err != nil {
		return knowl.Operation{}, err
	}
	if err := decodeOperationDetails(&operation, operation.WorkAttempt, contextReport.String, correctionReport.String, planDigest, planFileCount); err != nil {
		return knowl.Operation{}, err
	}
	_ = schemaDigest
	return operation, nil
}

type operationRow struct {
	status                 knowl.OperationStatus
	planFileCount          sql.NullInt64
	commitGeneration       string
	failureClass           string
	failureReason          string
	leaseExpiresAt         string
	maintenanceDiagnostics string
}

func (store *Store) transition(ctx context.Context, id knowl.OperationID, update func(*sql.Tx, operationRow) error) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin operation transition: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var current operationRow
	var status string
	if err := tx.QueryRowContext(ctx, `
		SELECT status, commit_generation, failure_class, failure_reason, lease_expires_at, maintenance_diagnostics, plan_file_count
		FROM knowl_operations WHERE operation_id = ?`, id).
		Scan(&status, &current.commitGeneration, &current.failureClass, &current.failureReason, &current.leaseExpiresAt, &current.maintenanceDiagnostics, &current.planFileCount); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return fmt.Errorf("read operation transition: %w", err)
	}
	current.status = knowl.OperationStatus(status)
	if err := update(tx, current); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit operation transition: %w", err)
	}
	return nil
}

func updateOperationTx(ctx context.Context, tx *sql.Tx, id knowl.OperationID, assignments string, args ...any) error {
	result, err := tx.ExecContext(ctx, `UPDATE knowl_operations SET `+assignments+` WHERE operation_id = ?`, append(args, id)...)
	if err != nil {
		return fmt.Errorf("update operation: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("inspect operation update: %w", err)
	}
	if changed != 1 {
		return ErrNotFound
	}
	return nil
}

func invalidTransition(from, to knowl.OperationStatus) error {
	return fmt.Errorf("cannot transition operation from %q to %q: %w", from, to, ErrInvalidState)
}

func parseOptionalTime(value string) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse lease expiry: %w", err)
	}
	return parsed, nil
}

func nowString() string { return time.Now().UTC().Format(time.RFC3339Nano) }

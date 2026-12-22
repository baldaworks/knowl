package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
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
	if err := validateOperationKey(key); err != nil {
		return app.OperationReservation{}, err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	operationIDValue := knowl.OperationID(operationID(key))
	var descriptor knowl.ExecutionDescriptor
	hasDescriptor := meta.AcceptedSource != (knowl.AcceptedSource{}) ||
		meta.Schema.Scope != "" || meta.Schema.Digest != "" || meta.Schema.Version != "" || len(meta.Schema.Content) != 0
	if hasDescriptor {
		var descriptorErr error
		descriptor, descriptorErr = app.ExecutionDescriptorFromMeta(operationIDValue, key, meta)
		if descriptorErr != nil {
			return app.OperationReservation{}, descriptorErr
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

	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return app.OperationReservation{}, fmt.Errorf("begin operation reservation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	now := meta.CreatedAt.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	result, err := tx.ExecContext(ctx, `
		INSERT INTO knowl_operations (
			operation_id, scope, source_adapter, source_id, source_version, source_digest,
			schema_digest, status, created_at, updated_at, accepted_media_type,
			source_manifest_ref, accepted_source_document, schema_version, schema_snapshot, work_ready_at,
			maintenance_generation, configured_source_id, work_priority
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9, $10, $11, $12, $13, $14, $9, $15, $16, $17)
		ON CONFLICT (scope, source_adapter, source_id, source_version, maintenance_generation) DO NOTHING`,
		operationIDValue, key.Scope, key.Source.Adapter, key.Source.ID, key.Version.Version,
		key.Version.Digest, meta.SchemaDigest, knowl.StatusReceived, now,
		descriptor.Source.MediaType, descriptor.Source.ManifestRef, encodedSourceDocument, descriptor.Schema.Version,
		nullBytes(descriptor.Schema.Content), key.MaintenanceGeneration, operationlist.SourceID(encodedSourceDocument), priority)
	if err != nil {
		return app.OperationReservation{}, fmt.Errorf("reserve operation: %w", err)
	}
	created, err := result.RowsAffected()
	if err != nil {
		return app.OperationReservation{}, fmt.Errorf("inspect operation reservation: %w", err)
	}

	var existingID, existingDigest, existingSourceDocument string
	err = tx.QueryRowContext(ctx, `
		SELECT operation_id, source_digest, accepted_source_document
		FROM knowl_operations
		WHERE scope = $1 AND source_adapter = $2 AND source_id = $3 AND source_version = $4 AND maintenance_generation = $5
		FOR UPDATE`,
		key.Scope, key.Source.Adapter, key.Source.ID, key.Version.Version, key.MaintenanceGeneration).
		Scan(&existingID, &existingDigest, &existingSourceDocument)
	if errors.Is(err, sql.ErrNoRows) {
		return app.OperationReservation{}, fmt.Errorf("reserved operation disappeared: %w", ErrNotFound)
	}
	if err != nil {
		return app.OperationReservation{}, fmt.Errorf("inspect existing operation: %w", err)
	}
	if existingDigest != key.Version.Digest {
		return app.OperationReservation{}, ErrConflict
	}
	if encodedSourceDocument != "" && existingSourceDocument == "" {
		if _, err := tx.ExecContext(ctx, `UPDATE knowl_operations SET accepted_source_document = $1, configured_source_id = $3 WHERE operation_id = $2 AND accepted_source_document = ''`, encodedSourceDocument, existingID, operationlist.SourceID(encodedSourceDocument)); err != nil {
			return app.OperationReservation{}, fmt.Errorf("enrich operation source document: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return app.OperationReservation{}, fmt.Errorf("commit operation reservation: %w", err)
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
	return app.OperationReservation{Operation: operation, Descriptor: descriptor, New: created == 1}, nil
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
	now := time.Now().UTC()
	sourceAdapter, sourceID, sourceVersion, sourceDigest := "", "", string(id), ""
	if descriptor.Kind == knowl.WorkSourceRetirementPage {
		sourceAdapter = string(descriptor.RetirementPage.Owner.Adapter)
		sourceID = string(descriptor.RetirementPage.Owner.SourceID)
		sourceVersion = string(descriptor.RetirementPage.PageID)
		sourceDigest = descriptor.RetirementPage.RetirementGeneration
		if descriptor.RetirementPage.Transfer != nil {
			// Concurrent inserts can hit the source generation key before the
			// operation ID arbiter. Serialize only replays of this transfer.
			if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('knowl:transfer:' || $1,0))`, id); err != nil {
				return app.OperationReservation{}, fmt.Errorf("lock transfer reservation: %w", err)
			}
			sourceVersion = string(id)
		}
	}
	result, err := tx.ExecContext(ctx, `
		INSERT INTO knowl_operations (
			operation_id, scope, source_adapter, source_id, source_version, source_digest,
			schema_digest, status, created_at, updated_at, accepted_media_type,
			source_manifest_ref, accepted_source_document, schema_version, schema_snapshot, work_ready_at,
			work_kind, execution_payload
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9, '', '', '', $10, $11, $9, $12, $13)
		ON CONFLICT (operation_id) DO NOTHING`,
		id, identity.Scope, sourceAdapter, sourceID, sourceVersion, sourceDigest, descriptor.Schema.Digest, knowl.StatusReceived, now,
		descriptor.Schema.Version, descriptor.Schema.Content, identity.Kind, payload)
	if err != nil {
		return app.OperationReservation{}, fmt.Errorf("reserve generic operation: %w", err)
	}
	created, err := result.RowsAffected()
	if err != nil {
		return app.OperationReservation{}, fmt.Errorf("inspect generic reservation: %w", err)
	}
	var existingScope, existingKind, existingPayload string
	if err := tx.QueryRowContext(ctx, `SELECT scope, work_kind, execution_payload FROM knowl_operations WHERE operation_id = $1`, id).
		Scan(&existingScope, &existingKind, &existingPayload); err != nil {
		return app.OperationReservation{}, fmt.Errorf("inspect generic operation: %w", err)
	}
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
	return app.OperationReservation{Operation: operation, Descriptor: stored, New: created == 1}, readErr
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
			if err := tx.QueryRowContext(ctx, `SELECT plan_digest = $1 FROM knowl_operations WHERE operation_id = $2`, summary.Digest, id).Scan(&sameDigest); err != nil {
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
		return updateOperationTx(ctx, tx, id,
			"status = $1, plan_digest = $2, maintenance_diagnostics = $3, updated_at = $4, plan_file_count = $5",
			knowl.StatusPlanned, summary.Digest, diagnostics, nowTime(), summary.FileCount)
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
		return updateOperationTx(ctx, tx, id,
			"status = $1, updated_at = $2", knowl.StatusAwaitingReview, nowTime())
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
			if current.leaseExpiresAt.Valid && current.leaseExpiresAt.Time.After(now) {
				return ErrLeaseConflict
			}
		} else if current.status != knowl.StatusPlanned && current.status != knowl.StatusAwaitingReview {
			return invalidTransition(current.status, knowl.StatusApplying)
		}
		return updateOperationTx(ctx, tx, id,
			"status = $1, attempt = attempt + 1, lease_token = $2, lease_expires_at = $3, updated_at = $4",
			knowl.StatusApplying, lease.Token, lease.ExpiresAt.UTC(), now)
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
			result, err := tx.ExecContext(ctx, `UPDATE knowl_operations SET work_lease_token=work_lease_token WHERE operation_id=$1 AND work_lease_token=$2 AND work_lease_expires_at>clock_timestamp()`, id, token)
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
			if err := supersession.Record(ctx, tx, commit, resolved, nowTime(), true); err != nil {
				return err
			}
		}
		return updateOperationTx(ctx, tx, id,
			"status = $1, commit_generation = $2, failure_class = '', failure_reason = '', lease_token = '', lease_expires_at = NULL, work_lease_token = '', work_lease_expires_at = NULL, updated_at = $3",
			knowl.StatusCommitted, commit.Generation, nowTime())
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
		return updateOperationTx(ctx, tx, id,
			"status = $1, failure_class = $2, failure_reason = $3, lease_token = '', lease_expires_at = NULL, work_lease_token = '', work_lease_expires_at = NULL, updated_at = $4",
			knowl.StatusFailed, failure.Class, failure.Reason, nowTime())
	})
}

// Operation reads one operation within its scope.
func (store *Store) Operation(ctx context.Context, scope knowl.ScopeRef, id knowl.OperationID) (knowl.Operation, error) {
	var (
		operationIDValue                                                                string
		sourceAdapter, sourceID, sourceVersion, sourceDigest                            string
		maintenanceGeneration                                                           string
		kind, schemaDigest, status, failureClass, failureReason, maintenanceDiagnostics string
		attempt, workAttempt, retryAttempt, manualRetryCount                            int
		retrievalReport                                                                 sql.NullString
		retrievalAttempt                                                                int
		updatedAt, readyAt                                                              time.Time
	)
	var contextReport, correctionReport sql.NullString
	var planDigest string
	var planFileCount sql.NullInt64
	err := store.db.QueryRowContext(ctx, `
		SELECT operation_id, work_kind, source_adapter, source_id, source_version, source_digest, maintenance_generation,
		       schema_digest, status, attempt, work_attempt, retry_attempt, manual_retry_count,
		       failure_class, failure_reason, maintenance_diagnostics, work_ready_at, updated_at, retrieval_report, retrieval_report_attempt, `+operationContextColumn+`, `+operationCorrectionColumn+`, `+operationPlanDigestColumn+`, plan_file_count
		FROM knowl_operations
		WHERE scope = $1 AND operation_id = $2`,
		scope, id).Scan(
		&operationIDValue, &kind, &sourceAdapter, &sourceID, &sourceVersion, &sourceDigest, &maintenanceGeneration,
		&schemaDigest, &status, &attempt, &workAttempt, &retryAttempt, &manualRetryCount,
		&failureClass, &failureReason, &maintenanceDiagnostics, &readyAt, &updatedAt, &retrievalReport, &retrievalAttempt, &contextReport, &correctionReport, &planDigest, &planFileCount)
	if errors.Is(err, sql.ErrNoRows) {
		return knowl.Operation{}, ErrNotFound
	}
	if err != nil {
		return knowl.Operation{}, fmt.Errorf("read operation: %w", err)
	}
	operation := knowl.Operation{
		ID:   knowl.OperationID(operationIDValue),
		Kind: knowl.WorkKind(kind),
		Key: knowl.OperationKey{
			Scope:                 scope,
			Source:                knowl.SourceRef{Adapter: sourceAdapter, ID: sourceID},
			Version:               knowl.SourceVersion{Version: sourceVersion, Digest: sourceDigest},
			MaintenanceGeneration: maintenanceGeneration,
		},
		Status:           knowl.OperationStatus(status),
		Attempt:          attempt,
		WorkAttempt:      workAttempt,
		RetryAttempt:     retryAttempt,
		ManualRetryCount: manualRetryCount,
		ReadyAt:          readyAt,
		UpdatedAt:        updatedAt,
	}
	switch operation.Kind {
	case knowl.WorkHierarchy, knowl.WorkSourceRetirementPage:
		operation.Key = knowl.OperationKey{}
	case "", knowl.WorkSourceMaintenance:
		operation.Kind = knowl.WorkSourceMaintenance
	default:
		return knowl.Operation{}, app.ErrExecutionDescriptorUnavailable
	}
	if failureClass != "" {
		operation.Failure = &knowl.Failure{Class: failureClass, Reason: failureReason, OperationID: operationIDValue}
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
	operation.Retrieval, operation.RetrievalAttempt, err = app.DecodeOperationRetrieval(retrievalReport.String, retrievalAttempt, workAttempt)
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
	leaseExpiresAt         sql.NullTime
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
	err = tx.QueryRowContext(ctx, `
		SELECT status, commit_generation, failure_class, failure_reason, lease_expires_at, maintenance_diagnostics, plan_file_count
		FROM knowl_operations
		WHERE operation_id = $1
		FOR UPDATE`, id).
		Scan(&status, &current.commitGeneration, &current.failureClass, &current.failureReason, &current.leaseExpiresAt, &current.maintenanceDiagnostics, &current.planFileCount)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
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
	idPlaceholder := strconv.Itoa(len(args) + 1)
	query := "UPDATE knowl_operations SET " + assignments + " WHERE operation_id = $" + idPlaceholder
	args = append(args, id)
	result, err := tx.ExecContext(ctx, query, args...)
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

func nowTime() time.Time { return time.Now().UTC() }

func validateOperationKey(key knowl.OperationKey) error {
	if _, err := app.SourceOperationID(key); err != nil {
		return fmt.Errorf("operation key is incomplete: %w", ErrConflict)
	}
	return nil
}

func operationID(key knowl.OperationKey) string {
	id, _ := app.SourceOperationID(key)
	return string(id)
}

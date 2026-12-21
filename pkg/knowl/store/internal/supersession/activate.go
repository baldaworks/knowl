package supersession

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/readywork"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// Capture binds a run to the exact active successor and its declaration.
// Any config change, including removal followed by re-addition, advances the epoch.
func Capture(ctx context.Context, tx *sql.Tx, r app.BeginSyncRequest) error {
	owner, err := app.SourceOwnerFromType(r.Type, r.Run.SourceID)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE knowl_sync_runs SET handoff_epoch=COALESCE((SELECT l.authority_epoch FROM knowl_source_supersession b JOIN knowl_source_lifecycle l
 ON l.scope=b.scope AND l.adapter=b.successor_adapter AND l.source_id=b.successor_id
 WHERE b.scope=$1 AND b.successor_adapter=$2 AND b.successor_id=$3 AND b.phase='pending' AND l.state='active' AND l.config_digest=$4 LIMIT 1),0) WHERE run_id=$5`,
		r.Run.Scope, owner.Adapter, owner.SourceID, r.Run.ConfigDigest, r.Run.ID)
	return err
}

// Finalize runs inside the same transaction that publishes the projected inventory.
func Finalize(ctx context.Context, tx *sql.Tx, scope knowl.ScopeRef, id knowl.SyncRunID, scan readywork.Scan) error {
	// Serialize with reconciliation and bounded recovery on both engines.
	result, err := tx.ExecContext(ctx, `UPDATE knowl_source_lifecycle_authority SET epoch=epoch WHERE scope=$1 AND epoch=(SELECT handoff_epoch FROM knowl_sync_runs WHERE run_id=$2)`, scope, id)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT b.predecessor_adapter,b.predecessor_id FROM knowl_source_supersession b
 JOIN knowl_source_lifecycle p ON p.scope=b.scope AND p.adapter=b.predecessor_adapter AND p.source_id=b.predecessor_id
 JOIN knowl_sync_runs r ON r.source_id=b.successor_id AND r.scope=b.scope
 WHERE b.scope=$1 AND r.run_id=$2 AND b.phase='pending' AND p.state IN ('active','retiring')`, scope, id)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var owners []knowl.SourceOwner
	for rows.Next() {
		var old knowl.SourceOwner
		if err := rows.Scan(&old.Adapter, &old.SourceID); err != nil {
			return err
		}
		owners = append(owners, old)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, old := range owners {
		accepted, err := Accept(ctx, tx, scope, old, id, scan)
		if err != nil {
			return err
		}
		if !accepted {
			continue
		}
		result, err := tx.ExecContext(ctx, `UPDATE knowl_source_lifecycle SET state='superseded',
 superseded_config_digest=CASE WHEN state='active' THEN config_digest ELSE '' END,retirement_epoch=authority_epoch,retirement_generation=authority_generation,
 retiring_at=(SELECT completed_at FROM knowl_sync_runs WHERE run_id=$1),updated_at=(SELECT completed_at FROM knowl_sync_runs WHERE run_id=$1),
 ready=FALSE,scan_complete=FALSE,scan_cursor='',scan_round_matches=0,replacement_pending=0,blocker_code=''
 WHERE scope=$2 AND adapter=$3 AND source_id=$4 AND state IN ('active','retiring')`, id, scope, old.Adapter, old.SourceID)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n != 1 {
			return app.ErrSourceLifecycleConflict
		}
	}
	return nil
}

// Accept consumes a pending binding only under the authority lock. The caller
// must persist the matching superseded lifecycle in this same transaction.
func Accept(ctx context.Context, tx *sql.Tx, scope knowl.ScopeRef, old knowl.SourceOwner, want knowl.SyncRunID, scan readywork.Scan) (bool, error) {
	var next knowl.SourceOwner
	var id knowl.SyncRunID
	var expected int64
	var sourceType knowl.SourceType
	err := tx.QueryRowContext(ctx, `SELECT l.adapter,l.source_id,r.run_id,r.added+r.updated+r.unchanged,s.source_type
 FROM knowl_source_supersession b JOIN knowl_source_lifecycle l ON l.scope=b.scope AND l.adapter=b.successor_adapter AND l.source_id=b.successor_id
 JOIN knowl_sources s ON s.scope=l.scope AND s.source_id=l.source_id AND s.config_digest=l.config_digest
 JOIN knowl_sync_runs r ON r.scope=s.scope AND r.source_id=s.source_id AND r.run_id=s.last_success_run_id AND r.run_id=s.last_attempt_run_id
 WHERE b.scope=$1 AND b.predecessor_adapter=$2 AND b.predecessor_id=$3 AND b.phase='pending'
 AND l.state='active' AND l.authority_epoch=r.handoff_epoch AND b.generation<=r.handoff_epoch
 AND r.status='succeeded' AND r.complete_scan AND r.failed=0 AND r.failure_class='' AND r.config_digest=l.config_digest
 AND r.checkpoint=s.checkpoint AND r.checkpoint<>'' AND length(r.candidate_digest)=64 AND r.content_generation<>''`, scope, old.Adapter, old.SourceID).Scan(&next.Adapter, &next.SourceID, &id, &expected, &sourceType)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	owner, ownerErr := app.SourceOwnerFromType(sourceType, next.SourceID)
	if ownerErr != nil || owner != next {
		return false, nil
	}
	if want != "" && id != want {
		return false, nil
	}
	ok, err := exactInventory(ctx, tx, scope, next, id, expected, scan)
	if err != nil || !ok {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE knowl_source_supersession SET phase='superseded',accepted_run_id=$1 WHERE scope=$2 AND predecessor_adapter=$3 AND predecessor_id=$4 AND phase='pending'`, id, scope, old.Adapter, old.SourceID)
	if err != nil {
		return false, err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return false, app.ErrSourceLifecycleConflict
	}
	return true, nil
}

// Operation status and the current policy deliberately do not participate.
// The generation bound to this document identifies its durable reservation.
func exactInventory(ctx context.Context, tx *sql.Tx, scope knowl.ScopeRef, next knowl.SourceOwner, id knowl.SyncRunID, expected int64, scan readywork.Scan) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT d.document_id,d.revision,d.accepted_source,d.maintenance_revision,d.maintenance_operation_id,d.maintenance_generation,d.last_seen_run_id
 FROM knowl_source_documents d WHERE d.scope=$1 AND d.source_id=$2 AND NOT d.deleted`, scope, next.SourceID)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	var docs []knowl.DocumentState
	for rows.Next() {
		var d knowl.DocumentState
		var raw string
		if err := rows.Scan(&d.DocumentID, &d.Revision, &raw, &d.MaintenanceRevision, &d.MaintenanceOperationID, &d.MaintenanceGeneration, &d.LastSeenRunID); err != nil {
			return false, err
		}
		expected--
		a := &d.AcceptedSource
		if json.Unmarshal([]byte(raw), a) != nil || app.ValidateAcceptedSourceDescriptor(*a) != nil || a.Scope != scope || a.Source.Adapter != string(next.Adapter) || a.SourceDocument.SourceID != next.SourceID || a.SourceDocument.DocumentID != d.DocumentID || a.SourceDocument.Revision != d.Revision || d.LastSeenRunID != id {
			return false, nil
		}
		textual, err := app.TextualMediaType(a.MediaType)
		if err != nil {
			return false, nil
		}
		if textual {
			docs = append(docs, d)
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if expected != 0 {
		return false, nil
	}
	for _, d := range docs {
		var configured knowl.SourceID
		descriptor, key, err := scan(tx.QueryRowContext(ctx, `SELECT operation_id,scope,work_kind,execution_payload,source_adapter,source_id,source_version,source_digest,maintenance_generation,
 accepted_media_type,source_manifest_ref,accepted_source_document,schema_digest,schema_version,schema_snapshot,configured_source_id
 FROM knowl_operations WHERE scope=$1 AND operation_id=$2`, scope, d.MaintenanceOperationID), &configured)
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, app.ErrExecutionDescriptorUnavailable) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		operationID, err := app.SourceOperationID(key)
		if err != nil || operationID != d.MaintenanceOperationID || d.MaintenanceRevision != d.Revision || key.MaintenanceGeneration != d.MaintenanceGeneration || configured != next.SourceID ||
			descriptor.Kind != knowl.WorkSourceMaintenance || readywork.Validate(scope, key, descriptor) != nil || descriptor.Source != d.AcceptedSource {
			return false, nil
		}
	}
	return true, nil
}

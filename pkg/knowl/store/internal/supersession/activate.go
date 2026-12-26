package supersession

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/internal/citation"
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

// InvalidateChanged resets discovery for a changed live head. SQLite
// stages JSON as bytes and publishes it as text, so compare text on both sides.
func InvalidateChanged(ctx context.Context, tx *sql.Tx, run knowl.SyncRun) error {
	_, err := tx.ExecContext(ctx, `UPDATE knowl_source_lifecycle SET scan_cursor='',scan_complete=FALSE,scan_round_matches=0
 WHERE scope=$1 AND state IN ('superseded','retiring') AND EXISTS(
 SELECT 1 FROM knowl_source_supersession b WHERE b.scope=knowl_source_lifecycle.scope
 AND b.predecessor_adapter=knowl_source_lifecycle.adapter AND b.predecessor_id=knowl_source_lifecycle.source_id
 AND b.phase='superseded' AND b.successor_id=$2)
 AND EXISTS(SELECT 1 FROM knowl_sync_candidates c LEFT JOIN knowl_source_documents d
 ON d.scope=$1 AND d.source_id=$2 AND d.document_id=c.document_id
 WHERE c.run_id=$3 AND (d.document_id IS NULL OR d.deleted<>(c.action='tombstone') OR d.accepted_source<>CAST(c.accepted_source AS TEXT)))`, run.Scope, run.SourceID, run.ID)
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
	inventory, err := verified(ctx, tx, scope, old, true, scan)
	id := inventory.Version.CurrentRun
	if err != nil || id == "" || (want != "" && id != want) {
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

// Read releases the consistent snapshot before any content is opened.
func Read(ctx context.Context, db *sql.DB, scope knowl.ScopeRef, old knowl.SourceOwner, scan readywork.Scan) (citation.Inventory, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return citation.Inventory{}, err
	}
	defer func() { _ = tx.Rollback() }()
	return verified(ctx, tx, scope, old, false, scan)
}

// CheckVersion must run under the consumer's authority and source write locks.
// An invalid or outdated proof requires discarding the entire batch.
func CheckVersion(ctx context.Context, tx *sql.Tx, want citation.Version, scan readywork.Scan) error {
	got, err := verified(ctx, tx, want.Scope, want.Predecessor, false, scan)
	if err != nil {
		return err
	}
	if want.CurrentRun == "" || got.Version != want {
		return app.ErrSourceLifecycleConflict
	}
	return nil
}

func verified(ctx context.Context, tx *sql.Tx, scope knowl.ScopeRef, old knowl.SourceOwner, activating bool, scan readywork.Scan) (citation.Inventory, error) {
	var expected int64
	var sourceType knowl.SourceType
	v := citation.Version{Scope: scope, Predecessor: old}
	var renames string
	const current = `SELECT b.document_renames,l.adapter,l.source_id,r.run_id,r.added+r.updated+r.unchanged,s.source_type,
 b.generation,COALESCE(b.accepted_run_id,''),l.authority_epoch,l.authority_generation,l.config_digest,r.content_generation,r.candidate_digest,r.checkpoint
 FROM knowl_source_supersession b JOIN knowl_source_lifecycle l ON l.scope=b.scope AND l.adapter=b.successor_adapter AND l.source_id=b.successor_id
 JOIN knowl_sources s ON s.scope=l.scope AND s.source_id=l.source_id AND s.config_digest=l.config_digest
 JOIN knowl_sync_runs r ON r.scope=s.scope AND r.source_id=s.source_id AND r.run_id=s.last_success_run_id AND r.run_id=s.last_attempt_run_id
 WHERE b.scope=$1 AND b.predecessor_adapter=$2 AND b.predecessor_id=$3
 AND l.state='active'
 AND r.status='succeeded' AND r.complete_scan AND r.failed=0 AND r.failure_class='' AND r.config_digest=l.config_digest
 AND r.checkpoint=s.checkpoint AND r.checkpoint<>'' AND length(r.candidate_digest)=64 AND r.content_generation<>''`
	const pending = ` AND b.phase='pending' AND l.authority_epoch=r.handoff_epoch AND b.generation<=r.handoff_epoch`
	const active = ` AND NOT b.paused AND b.phase='superseded' AND b.accepted_run_id<>'' AND b.generation<=l.authority_epoch
 AND EXISTS (SELECT 1 FROM knowl_sync_runs accepted WHERE accepted.scope=b.scope AND accepted.source_id=b.successor_id AND accepted.run_id=b.accepted_run_id
 AND accepted.handoff_epoch>=b.generation AND accepted.handoff_epoch<=l.authority_epoch AND accepted.status='succeeded' AND accepted.complete_scan)
 AND EXISTS (SELECT 1 FROM knowl_source_lifecycle p JOIN knowl_source_lifecycle_authority a ON a.scope=p.scope
 WHERE p.scope=b.scope AND p.adapter=b.predecessor_adapter AND p.source_id=b.predecessor_id AND p.state IN ('superseded','retiring')
 AND a.epoch=l.authority_epoch AND a.generation=l.authority_generation AND p.authority_epoch=a.epoch AND p.authority_generation=a.generation)`
	query := current + active
	if activating {
		query = current + pending
	}
	err := tx.QueryRowContext(ctx, query, scope, old.Adapter, old.SourceID).Scan(&renames, &v.Successor.Adapter, &v.Successor.SourceID, &v.CurrentRun, &expected, &sourceType, &v.BindingGeneration, &v.AcceptedRun, &v.AuthorityEpoch, &v.AuthorityGeneration, &v.ConfigDigest, &v.ContentGeneration, &v.CandidateDigest, &v.Checkpoint)
	if errors.Is(err, sql.ErrNoRows) {
		return citation.Inventory{}, nil
	}
	if err != nil {
		return citation.Inventory{}, err
	}
	owner, err := app.SourceOwnerFromType(sourceType, v.Successor.SourceID)
	if err != nil || owner != v.Successor {
		return citation.Inventory{}, nil
	}
	result := citation.Inventory{Version: v}
	if err := json.Unmarshal([]byte(renames), &result.Renames); err != nil {
		return citation.Inventory{}, err
	}
	var heads *[]knowl.AcceptedSource
	if !activating {
		heads = &result.Heads
	}
	ok, err := exactInventory(ctx, tx, scope, owner, v.CurrentRun, expected, scan, heads)
	if err != nil || !ok {
		return citation.Inventory{}, err
	}
	if !activating {
		raw, err := json.Marshal(result.Heads)
		if err != nil {
			return citation.Inventory{}, err
		}
		digest := sha256.Sum256(raw)
		result.Version.HeadsDigest = hex.EncodeToString(digest[:])
	}
	return result, nil
}

// Operation status and the current policy deliberately do not participate.
// The generation bound to this document identifies its durable reservation.
func exactInventory(ctx context.Context, tx *sql.Tx, scope knowl.ScopeRef, next knowl.SourceOwner, id knowl.SyncRunID, expected int64, scan readywork.Scan, heads *[]knowl.AcceptedSource) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT d.document_id,d.revision,d.accepted_source,d.maintenance_revision,d.maintenance_operation_id,d.maintenance_generation,d.last_seen_run_id
 FROM knowl_source_documents d WHERE d.scope=$1 AND d.source_id=$2 AND NOT d.deleted ORDER BY d.document_id`, scope, next.SourceID)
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
		if heads != nil {
			*heads = append(*heads, *a)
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

package supersession

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/internal/citation"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/operationpayload"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/readywork"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// Fence checks the live stored lease (it may have been renewed). Only received
// work can be retired without replaying a staged publication.
func Fence(ctx context.Context, db *sql.DB, scan readywork.Scan, claim knowl.WorkClaim, versions []citation.Version, stale, sqlite bool) error {
	return GuardWrite(ctx, db, scan, claim, versions, stale, sqlite, "", nil, nil)
}

// GuardWrite holds the database writer fence through the canonical write. Staged work
// can be settled only after the caller has ruled out a committed receipt.
func GuardWrite(ctx context.Context, db *sql.DB, scan readywork.Scan, claim knowl.WorkClaim, versions []citation.Version, stale, sqlite bool, digest string, write func() error, counts []citation.Counts) error {
	d := claim.Descriptor
	scope := d.Schema.Scope
	if d.RetirementPage == nil || d.RetirementPage.Transfer == nil || strings.TrimSpace(claim.Lease.Token) == "" || app.ValidateGenericExecutionDescriptor(scope, d) != nil {
		return app.ErrExecutionDescriptorUnavailable
	}
	payload, err := operationpayload.Encode(d)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	status := knowl.StatusReceived
	extra := ""
	if digest != "" {
		status = knowl.StatusApplying
		extra = " AND plan_digest=$6"
		// Serialize against reconciliation and source syncs on other connections.
		if _, err := tx.ExecContext(ctx, `UPDATE knowl_source_lifecycle_authority SET epoch=epoch WHERE scope=$1`, scope); err != nil {
			return err
		}
		if !sqlite {
			for _, v := range versions {
				if _, err := tx.ExecContext(ctx, `SELECT source_id FROM knowl_sources WHERE scope=$1 AND source_id=$2 FOR UPDATE`, scope, v.Successor.SourceID); err != nil {
					return err
				}
			}
		}
	}
	if !stale {
		owners := d.RetirementPage.Transfer.Owners
		if len(owners) != len(versions) {
			return app.ErrSourceLifecycleConflict
		}
		for i, v := range versions {
			if v.Scope != scope || v.Predecessor != owners[i] {
				return app.ErrSourceLifecycleConflict
			}
			if err := CheckVersion(ctx, tx, v, scan); err != nil {
				return err
			}
		}
	}
	set := "work_lease_token=work_lease_token"
	expiry := "work_lease_expires_at>clock_timestamp()"
	if sqlite {
		expiry = "julianday(work_lease_expires_at)>julianday('now')"
	}
	if stale {
		set = "status='committed',commit_generation='superseded-'||source_digest,work_lease_token='',work_lease_expires_at=NULL"
		if sqlite {
			set = "status='committed',commit_generation='superseded-'||source_digest,work_lease_token='',work_lease_expires_at=''"
		}
	}
	args := []any{scope, d.OperationID, claim.Lease.Token, payload, status}
	if digest != "" {
		args = append(args, digest)
	}
	result, err := tx.ExecContext(ctx, `UPDATE knowl_operations SET `+set+` WHERE scope=$1 AND operation_id=$2 AND work_lease_token=$3 AND execution_payload=$4 AND status=$5 AND `+expiry+extra, args...)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return app.ErrWorkLeaseConflict
	}
	if stale {
		if _, err := tx.ExecContext(ctx, `UPDATE knowl_source_lifecycle SET scan_cursor='',scan_round_matches=0,scan_complete=FALSE WHERE scope=$1 AND state IN ('superseded','retiring') AND EXISTS(SELECT 1 FROM knowl_retirement_operation_owners r WHERE r.scope=knowl_source_lifecycle.scope AND r.operation_id=$2 AND r.source_adapter=knowl_source_lifecycle.adapter AND r.source_id=knowl_source_lifecycle.source_id AND r.retirement_generation=knowl_source_lifecycle.retirement_generation)`, scope, d.OperationID); err != nil {
			return err
		}
	}
	if counts != nil {
		if stale || len(counts) != len(versions) {
			return app.ErrSourceLifecycleConflict
		}
		for i, c := range counts {
			v := versions[i]
			if c.Generation != v.BindingGeneration || c.Retries != 0 {
				return app.ErrSourceLifecycleConflict
			}
			raw, _ := json.Marshal(c)
			res, e := tx.ExecContext(ctx, `UPDATE knowl_retirement_operation_owners SET transfer_counts=$1 WHERE scope=$2 AND operation_id=$3 AND source_adapter=$4 AND source_id=$5`, string(raw), scope, d.OperationID, v.Predecessor.Adapter, v.Predecessor.SourceID)
			if e != nil {
				return e
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return app.ErrSourceLifecycleConflict
			}
		}
	}
	if !stale && write != nil {
		if err := write(); err != nil {
			return err
		}
	}
	return tx.Commit()
}

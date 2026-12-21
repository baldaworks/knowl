package supersession

import (
	"context"
	"database/sql"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/internal/citation"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/readywork"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

func Progress(ctx context.Context, db *sql.DB, scan readywork.Scan, before knowl.SourceLifecycle, version citation.Version, cursor string, matches int64, complete bool) error {
	if version.Scope != before.Scope || version.Predecessor != before.Owner || version.AuthorityEpoch != before.AuthorityEpoch {
		return app.ErrSourceLifecycleConflict
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := CheckVersion(ctx, tx, version, scan); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE knowl_source_lifecycle SET scan_cursor=$1,scan_round_matches=$2,scan_complete=$3
 WHERE scope=$4 AND adapter=$5 AND source_id=$6 AND authority_epoch=$7 AND state=$8 AND scan_cursor=$9 AND scan_round_matches=$10 AND scan_complete=$11 AND retirement_generation=$12`,
		cursor, matches, complete, before.Scope, before.Owner.Adapter, before.Owner.SourceID, before.AuthorityEpoch, before.State, before.ScanCursor, before.ScanRoundMatches, before.ScanComplete, before.RetirementGeneration)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return app.ErrSourceLifecycleConflict
	}
	return tx.Commit()
}

func Associate(ctx context.Context, tx *sql.Tx, scope knowl.ScopeRef, d knowl.ExecutionDescriptor, scan readywork.Scan) error {
	page := d.RetirementPage
	if page == nil {
		return nil
	}
	owners := []knowl.SourceOwner{page.Owner}
	if page.Transfer != nil {
		owners = page.Transfer.Owners
	}
	for _, owner := range owners {
		generation := page.RetirementGeneration
		if page.Transfer != nil {
			inv, err := verified(ctx, tx, scope, owner, false, scan)
			if err != nil {
				return err
			}
			if inv.Version.CurrentRun == "" {
				return app.ErrSourceLifecycleConflict
			}
			if err := tx.QueryRowContext(ctx, `SELECT retirement_generation FROM knowl_source_lifecycle WHERE scope=$1 AND adapter=$2 AND source_id=$3`, scope, owner.Adapter, owner.SourceID).Scan(&generation); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO knowl_retirement_operation_owners(operation_id,scope,source_adapter,source_id,retirement_generation,page_id)
 VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT(operation_id,source_adapter,source_id) DO NOTHING`, d.OperationID, scope, owner.Adapter, owner.SourceID, generation, page.PageID); err != nil {
			return err
		}
	}
	return nil
}

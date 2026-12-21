// Package supersession maintains the protected owner set within lifecycle transactions.
package supersession

import (
	"context"
	"database/sql"
	"maps"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

type bindings map[knowl.SourceOwner]knowl.SourceOwner

// Reconcile runs under the authority lock. An epoch mismatch rolls back changes
// in the caller, including any binding-only changes made here.
func Reconcile(ctx context.Context, tx *sql.Tx, r app.SourceLifecycleReconcileRequest, epoch uint64) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT predecessor_adapter, predecessor_id, successor_adapter, successor_id, phase FROM knowl_source_supersession WHERE scope=$1`, r.Scope)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	current := bindings{}
	activated := bindings{}
	for rows.Next() {
		var old, next knowl.SourceOwner
		var phase string
		if err := rows.Scan(&old.Adapter, &old.SourceID, &next.Adapter, &next.SourceID, &phase); err != nil {
			return false, err
		}
		current[old] = next
		if phase == "superseded" {
			activated[old] = next
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	desired := bindings{}
	for _, item := range r.Desired {
		for _, old := range item.Supersedes {
			desired[old] = item.Owner
		}
	}
	// A removed declaration pauses an activated transfer without exposing it to ordinary retirement.
	for old, next := range activated {
		if replacement, ok := desired[old]; ok && replacement != next {
			return false, app.ErrSourceLifecycleConflict
		}
		desired[old] = next
	}
	if maps.Equal(current, desired) {
		return false, nil
	}
	if r.ExpectedAuthorityEpoch != epoch {
		return false, app.ErrSourceLifecycleConflict
	}
	for old, next := range current {
		if desired[old] == next {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM knowl_source_supersession WHERE scope=$1 AND predecessor_adapter=$2 AND predecessor_id=$3`, r.Scope, old.Adapter, old.SourceID); err != nil {
			return false, err
		}
	}
	for old, next := range desired {
		if current[old] == next {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO knowl_source_supersession
 (scope,predecessor_adapter,predecessor_id,successor_adapter,successor_id,phase,generation)
 VALUES ($1,$2,$3,$4,$5,'pending',$6)`, r.Scope, old.Adapter, old.SourceID, next.Adapter, next.SourceID, epoch+1); err != nil {
			return false, err
		}
	}
	return true, nil
}

type reader interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func Protected(ctx context.Context, db reader, scope knowl.ScopeRef, owner knowl.SourceOwner) (bool, error) {
	var protected bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM knowl_source_supersession WHERE scope=$1 AND predecessor_adapter=$2 AND predecessor_id=$3)`, scope, owner.Adapter, owner.SourceID).Scan(&protected)
	return protected, err
}

func Guard(ctx context.Context, tx *sql.Tx, scope knowl.ScopeRef, owner knowl.SourceOwner) error {
	protected, err := Protected(ctx, tx, scope, owner)
	if err != nil {
		return err
	}
	if protected {
		return app.ErrSourceLifecycleConflict
	}
	return nil
}

// Package supersession maintains the protected owner set within lifecycle transactions.
package supersession

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

type bindings map[knowl.SourceOwner]knowl.SourceOwner

// Reconcile runs under the authority lock. An epoch mismatch rolls back changes
// in the caller, including any binding-only changes made here.
func Reconcile(ctx context.Context, tx *sql.Tx, r app.SourceLifecycleReconcileRequest, epoch uint64) (bindings, bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT predecessor_adapter, predecessor_id, successor_adapter, successor_id, phase, paused,document_renames FROM knowl_source_supersession WHERE scope=$1`, r.Scope)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	current := bindings{}
	activated := bindings{}
	stored := map[knowl.SourceOwner]string{}
	paused := map[knowl.SourceOwner]bool{}
	for rows.Next() {
		var old, next knowl.SourceOwner
		var phase, raw string
		var stopped bool
		if err := rows.Scan(&old.Adapter, &old.SourceID, &next.Adapter, &next.SourceID, &phase, &stopped, &raw); err != nil {
			return nil, false, err
		}
		stored[old] = raw
		current[old] = next
		if phase == "superseded" {
			activated[old] = next
			paused[old] = stopped
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	desired := bindings{}
	renames := map[knowl.SourceOwner]string{}
	for _, item := range r.Desired {
		for _, old := range item.Supersedes {
			desired[old] = item.Owner
			pairs := map[knowl.DocumentID]knowl.DocumentID{}
			for _, pair := range item.DocumentRenames {
				pairs[pair.From] = pair.To
			}
			raw, _ := json.Marshal(pairs)
			renames[old] = string(raw)
		}
	}
	// A removed declaration pauses an activated transfer without exposing it to ordinary retirement.
	changes := map[knowl.SourceOwner]bool{}
	for old, next := range activated {
		if replacement, ok := desired[old]; ok && replacement != next {
			return nil, false, app.ErrSourceLifecycleConflict
		}
		if _, present := desired[old]; present == paused[old] {
			changes[old] = !present
		}
		desired[old] = next
		if renames[old] == "" {
			renames[old] = stored[old]
		}
	}
	if len(changes) == 0 && maps.Equal(current, desired) && maps.Equal(stored, renames) {
		return activated, false, nil
	}
	if r.ExpectedAuthorityEpoch != epoch {
		return nil, false, app.ErrSourceLifecycleConflict
	}
	for old, stop := range changes {
		if _, err := tx.ExecContext(ctx, `UPDATE knowl_source_supersession SET paused=$1 WHERE scope=$2 AND predecessor_adapter=$3 AND predecessor_id=$4`, stop, r.Scope, old.Adapter, old.SourceID); err != nil {
			return nil, false, err
		}
	}
	for old, next := range current {
		if desired[old] == next {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM knowl_source_supersession WHERE scope=$1 AND predecessor_adapter=$2 AND predecessor_id=$3`, r.Scope, old.Adapter, old.SourceID); err != nil {
			return nil, false, err
		}
	}
	for old, next := range desired {
		if current[old] == next {
			if stored[old] != renames[old] {
				if _, err := tx.ExecContext(ctx, `UPDATE knowl_source_supersession SET document_renames=$1 WHERE scope=$2 AND predecessor_adapter=$3 AND predecessor_id=$4`, renames[old], r.Scope, old.Adapter, old.SourceID); err != nil {
					return nil, false, err
				}
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO knowl_source_supersession
 (scope,predecessor_adapter,predecessor_id,successor_adapter,successor_id,phase,generation,document_renames)
 VALUES ($1,$2,$3,$4,$5,'pending',$6,$7)`, r.Scope, old.Adapter, old.SourceID, next.Adapter, next.SourceID, epoch+1, renames[old]); err != nil {
			return nil, false, err
		}
	}
	return activated, true, nil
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

// VerifyInventory includes configured predecessors in the authority fence.
// They no longer sync, so only active owners participate in readiness.
func VerifyInventory(ctx context.Context, tx *sql.Tx, authority knowl.SourceLifecycleAuthority, desired []app.DesiredSourceOwner) error {
	rows, err := tx.QueryContext(ctx, `SELECT adapter, source_id, superseded_config_digest, authority_epoch, authority_generation
 FROM knowl_source_lifecycle WHERE scope=$1 AND state IN ('superseded','retiring','deleted') AND superseded_config_digest<>'' LIMIT 129`, authority.Scope)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var item app.DesiredSourceOwner
		var epoch uint64
		var generation string
		if err := rows.Scan(&item.Owner.Adapter, &item.Owner.SourceID, &item.ConfigDigest, &epoch, &generation); err != nil {
			return err
		}
		if len(desired) >= 128 || epoch != authority.Epoch || generation != authority.Generation {
			return app.ErrSourceLifecycleConflict
		}
		desired = append(desired, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if app.SourceLifecycleGeneration(desired) != authority.Generation {
		return app.ErrSourceLifecycleConflict
	}
	return nil
}

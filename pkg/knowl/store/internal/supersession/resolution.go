package supersession

import (
	"context"
	"database/sql"
	"slices"

	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// Record runs only on the applying-to-committed transition. Require both
// original operation membership and the exact projected revision.
func Record(ctx context.Context, tx *sql.Tx, commit knowl.ContentCommit, owners []knowl.SourceOwner, now any, postgres bool) error {
	// Serialize independent page acknowledgements before reading prior receipts.
	if _, err := tx.ExecContext(ctx, `UPDATE knowl_source_lifecycle_authority SET epoch=epoch WHERE scope=$1`, commit.Snapshot.Scope); err != nil {
		return err
	}
	for _, p := range commit.Snapshot.Pages {
		if !slices.Contains(commit.Files, p.Path) || p.Digest == "" {
			continue
		}
		for _, o := range owners {
			_, err := tx.ExecContext(ctx, `INSERT INTO knowl_transfer_resolutions(scope,path,predecessor_adapter,predecessor_id,binding_generation,operation_id,commit_generation,digest)
 SELECT r.scope,p.path,r.source_adapter,r.source_id,b.generation,r.operation_id,$1,p.digest
 FROM knowl_retirement_operation_owners r
 JOIN knowl_source_supersession b ON b.scope=r.scope AND b.predecessor_adapter=r.source_adapter AND b.predecessor_id=r.source_id AND b.phase='superseded'
 JOIN knowl_pages p ON p.scope=r.scope AND p.page_id=r.page_id
 WHERE r.scope=$2 AND r.operation_id=$3 AND r.source_adapter=$4 AND r.source_id=$5 AND p.path=$6 AND p.digest=$7
 ON CONFLICT(scope,path,predecessor_adapter,predecessor_id) DO UPDATE SET binding_generation=excluded.binding_generation,operation_id=excluded.operation_id,commit_generation=excluded.commit_generation,digest=excluded.digest`, commit.Generation, commit.Snapshot.Scope, commit.OperationID, o.Adapter, o.SourceID, p.Path, p.Digest)
			if err != nil {
				return err
			}
		}
	}
	return retryResolved(ctx, tx, commit, now, postgres)
}

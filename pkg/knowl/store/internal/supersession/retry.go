package supersession

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"github.com/baldaworks/knowl/pkg/knowl/internal/citation"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

type receipt struct {
	Operation, Commit string
	Generation        int64
}

func proofs(ctx context.Context, tx *sql.Tx, c knowl.ContentCommit) (map[knowl.MaintenanceDiagnostic]receipt, error) {
	rows, err := tx.QueryContext(ctx, `SELECT r.path,r.predecessor_adapter || ':' || r.predecessor_id,r.operation_id,r.commit_generation,r.binding_generation,r.digest
 FROM knowl_transfer_resolutions r
 JOIN knowl_pages p ON p.scope=r.scope AND p.path=r.path AND p.digest=r.digest
 JOIN knowl_source_supersession b ON b.scope=r.scope AND b.predecessor_adapter=r.predecessor_adapter AND b.predecessor_id=r.predecessor_id AND b.generation=r.binding_generation AND b.phase='superseded'
 WHERE r.scope=$1`, c.Snapshot.Scope)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	pages := make(map[string]string, len(c.Snapshot.Pages))
	for _, p := range c.Snapshot.Pages {
		pages[p.Path] = p.Digest
	}
	out := map[knowl.MaintenanceDiagnostic]receipt{}
	for rows.Next() {
		d := knowl.MaintenanceDiagnostic{Code: app.SourceLifecycleUnownedCode}
		var r receipt
		var digest string
		if err := rows.Scan(&d.Path, &d.Target, &r.Operation, &r.Commit, &r.Generation, &digest); err != nil {
			return nil, err
		}
		if digest != "" && pages[d.Path] == digest {
			out[d] = r
		}
	}
	return out, rows.Err()
}

// Diagnostics are decoded in canonical, deduplicated order. Only the first
// acknowledgement of a transfer contributing to the set can consume it.
func resolutionKey(encoded, operation string, matches map[knowl.MaintenanceDiagnostic]receipt) string {
	ds, err := app.DecodeMaintenanceDiagnostics(encoded)
	if err != nil {
		return ""
	}
	matched := false
	identities := make([]receipt, 0, len(ds))
	for _, d := range ds {
		r, ok := matches[d]
		if !ok || d.Code != app.SourceLifecycleUnownedCode {
			return ""
		}
		matched = matched || r.Operation == operation
		identities = append(identities, r)
	}
	if !matched {
		return ""
	}
	data, _ := json.Marshal(identities)
	key := sha256.Sum256(data)
	return hex.EncodeToString(key[:])
}

type retryCandidate struct {
	id       knowl.OperationID
	encoded  string
	key      knowl.OperationKey
	accepted string
	source   knowl.SourceID
	document knowl.DocumentID
}

func (c retryCandidate) current() bool {
	var a knowl.AcceptedSource
	id, err := app.SourceOperationID(c.key)
	if err != nil || id != c.id || json.Unmarshal([]byte(c.accepted), &a) != nil || app.ValidateAcceptedSourceDescriptor(a) != nil {
		return false
	}
	return a.Scope == c.key.Scope && a.Source == c.key.Source && a.Version == c.key.Version &&
		a.SourceDocument.SourceID == c.source && a.SourceDocument.DocumentID == c.document &&
		a.SourceDocument.Revision == c.key.Version.Version
}

// The acknowledgement has the SQLite writer lock. PostgreSQL takes both
// document and operation locks in stable order before checking eligibility.
func retryResolved(ctx context.Context, tx *sql.Tx, commit knowl.ContentCommit, now any, postgres bool) error {
	matches, err := proofs(ctx, tx, commit)
	if err != nil {
		return err
	}
	if len(matches) == 0 {
		return nil
	}
	query := `SELECT o.operation_id,o.failure_diagnostics,o.source_adapter,o.source_id,o.source_version,o.source_digest,o.maintenance_generation,d.accepted_source,d.source_id,d.document_id
 FROM knowl_source_documents d JOIN knowl_operations o ON o.operation_id=d.maintenance_operation_id AND o.scope=d.scope
 WHERE d.scope=$1 AND NOT d.deleted AND d.maintenance_revision=d.revision AND o.configured_source_id=d.source_id
 AND o.source_version=d.revision AND o.maintenance_generation=d.maintenance_generation AND o.status='failed' AND o.work_kind='source'
 AND o.failure_diagnostics<>'' AND o.operation_id>$2 ORDER BY o.operation_id LIMIT 128`
	expired := ` AND (work_lease_token='' OR julianday(work_lease_expires_at)<=julianday('now')) AND (lease_token='' OR julianday(lease_expires_at)<=julianday('now'))`
	var empty any = ""
	if postgres {
		query += " FOR UPDATE OF d,o"
		expired = ` AND (work_lease_token='' OR work_lease_expires_at<=clock_timestamp()) AND (lease_token='' OR lease_expires_at<=clock_timestamp())`
		empty = nil
	}
	scope := commit.Snapshot.Scope
	credits := map[string]int{}
	var cursor knowl.OperationID
	for {
		rows, err := tx.QueryContext(ctx, query, scope, cursor)
		if err != nil {
			return err
		}
		var batch []retryCandidate
		for rows.Next() {
			var c retryCandidate
			c.key.Scope = scope
			if err := rows.Scan(&c.id, &c.encoded, &c.key.Source.Adapter, &c.key.Source.ID, &c.key.Version.Version, &c.key.Version.Digest, &c.key.MaintenanceGeneration, &c.accepted, &c.source, &c.document); err != nil {
				_ = rows.Close()
				return err
			}
			batch = append(batch, c)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, c := range batch {
			cursor = c.id
			key := resolutionKey(c.encoded, commit.OperationID, matches)
			if key == "" || !c.current() {
				continue
			}
			result, err := tx.ExecContext(ctx, `UPDATE knowl_operations SET status='received', consumed_resolution=$1, work_ready_at=$2, updated_at=$2,
 plan_digest='', commit_generation='', maintenance_diagnostics='', failure_class='',failure_reason='',failure_diagnostics='',retry_attempt=0,
 lease_token='',work_lease_token='',lease_expires_at=$3,work_lease_expires_at=$3
 WHERE operation_id=$4 AND scope=$5 AND status='failed' AND failure_diagnostics=$6 AND consumed_resolution<>$1`+expired, key, now, empty, c.id, scope, c.encoded)
			if err != nil {
				return err
			}
			if n, _ := result.RowsAffected(); n == 1 {
				ds, _ := app.DecodeMaintenanceDiagnostics(c.encoded)
				first := ""
				for _, d := range ds {
					if matches[d].Operation == commit.OperationID && (first == "" || d.Target < first) {
						first = d.Target
					}
				}
				credits[first]++
			}
		}
		if len(batch) < 128 {
			return creditRetries(ctx, tx, commit, credits)
		}
	}
}

func creditRetries(ctx context.Context, tx *sql.Tx, commit knowl.ContentCommit, credits map[string]int) error {
	const where = ` WHERE scope=$1 AND operation_id=$2 AND source_adapter||':'||source_id=$3 AND transfer_counts IS NOT NULL`
	for target, n := range credits {
		var raw string
		err := tx.QueryRowContext(ctx, `SELECT transfer_counts FROM knowl_retirement_operation_owners`+where, commit.Snapshot.Scope, commit.OperationID, target).Scan(&raw)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return err
		}
		var counts citation.Counts
		if err := json.Unmarshal([]byte(raw), &counts); err != nil {
			return err
		}
		counts.Retries = n
		data, _ := json.Marshal(counts)
		if _, err := tx.ExecContext(ctx, `UPDATE knowl_retirement_operation_owners SET transfer_counts=$4`+where, commit.Snapshot.Scope, commit.OperationID, target, string(data)); err != nil {
			return err
		}
	}
	return nil
}

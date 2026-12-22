package supersession

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/internal/citation"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// Stream one ordered snapshot. Within a page, ongoing attempts precede
// finished attempts. Only retry credits accumulate across attempts.
func Status(ctx context.Context, db *sql.DB, scope knowl.ScopeRef, owner knowl.SourceOwner, predecessor bool, projection app.RetirementProjectionReader) ([]knowl.TransferStatus, error) {
	filter := "b.successor_adapter=$2 AND b.successor_id=$3"
	if predecessor {
		filter = "b.predecessor_adapter=$2 AND b.predecessor_id=$3"
	}
	rows, err := db.QueryContext(ctx, `SELECT b.predecessor_adapter,b.predecessor_id,b.successor_adapter,b.successor_id,b.phase,b.paused,b.generation,
 COALESCE(l.state,''),COALESCE(l.scan_complete,FALSE),COALESCE(r.page_id,''),COALESCE(r.transfer_counts,''),
 COALESCE(o.operation_id,''),COALESCE(o.status,''),COALESCE(o.failure_reason,''),COALESCE(o.commit_generation,''),
 SUM(CASE WHEN o.status NOT IN ('committed','failed') THEN 1 ELSE 0 END)
 OVER (PARTITION BY b.predecessor_adapter,b.predecessor_id,r.page_id)
 FROM knowl_source_supersession b
 LEFT JOIN knowl_source_lifecycle l ON l.scope=b.scope AND l.adapter=b.predecessor_adapter AND l.source_id=b.predecessor_id
 LEFT JOIN knowl_retirement_operation_owners r ON r.scope=b.scope AND r.source_adapter=b.predecessor_adapter AND r.source_id=b.predecessor_id AND r.retirement_generation=l.retirement_generation
 LEFT JOIN knowl_operations o ON o.scope=r.scope AND o.operation_id=r.operation_id
 WHERE b.scope=$1 AND `+filter+`
 ORDER BY b.predecessor_adapter,b.predecessor_id,r.page_id,CASE WHEN o.status IN ('committed','failed') THEN 1 ELSE 0 END,o.updated_at DESC,o.operation_id`, scope, owner.Adapter, owner.SourceID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []knowl.TransferStatus
	var last string
	type pending struct {
		index int
		id    knowl.OperationID
	}
	var checks []pending
	for rows.Next() {
		var info knowl.TransferStatus
		var state knowl.SourceLifecycleState
		var phase, page, raw, reason, commit string
		var id knowl.OperationID
		var status knowl.OperationStatus
		var paused bool
		var active int
		var generation uint64
		if err := rows.Scan(&info.Predecessor.Adapter, &info.Predecessor.SourceID, &info.Successor.Adapter, &info.Successor.SourceID, &phase, &paused, &generation, &state, &info.ScanComplete, &page, &raw, &id, &status, &reason, &commit, &active); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].Predecessor != info.Predecessor {
			switch {
			case state == knowl.SourceLifecycleDeleted && phase == "superseded":
				info.Phase = "completed"
			case paused:
				info.Phase = "paused"
				block(&info, "transfer.paused")
			case phase == "pending":
				info.Phase = "pending"
				info.ScanComplete = false
			case state == knowl.SourceLifecycleRetiring:
				info.Phase = "retiring"
			case state == knowl.SourceLifecycleSuperseded:
				info.Phase = "transferring"
			default:
				info.Phase = "unknown"
				block(&info, unknown)
			}
			out = append(out, info)
			last = ""
		}
		if page == "" || strings.HasPrefix(commit, "superseded-") {
			continue
		}
		var c citation.Counts
		valid := json.Unmarshal([]byte(raw), &c) == nil && c.Generation == generation && c.Exact >= 0 && c.Rename >= 0 && c.Changed >= 0 && c.Unresolved >= 0 && c.Retries >= 0
		s := &out[len(out)-1]
		if valid && status == knowl.StatusCommitted {
			s.AutomaticRetries += c.Retries
		}
		if page == last {
			continue
		}
		last = page
		if !valid || active > 1 {
			s.Unknown++
			s.Unclassified++
			block(s, unknown)
			continue
		}
		classified := c.Exact+c.Rename+c.Changed+c.Unresolved > 0
		if !classified {
			s.Unclassified++
		}
		s.Exact += c.Exact
		s.Rename += c.Rename
		s.Changed += c.Changed
		s.Unresolved += c.Unresolved
		if c.Unresolved > 0 {
			block(s, app.RetirementReferencesRemainCode)
		}
		switch status {
		case knowl.StatusCommitted:
			switch {
			case !classified || commit == "":
				s.Unknown++
				block(s, unknown)
			case c.Unresolved > 0:
				s.Blocked++
			default:
				s.Acknowledged++
			}
		case knowl.StatusFailed:
			s.Blocked++
			switch reason {
			case app.RetirementMaintainerFailedCode, app.RetirementPlanInvalidCode, app.RetirementEvidenceUnavailableCode, app.RetirementEvidenceUnsupportedCode:
				block(s, reason)
			default:
				block(s, app.RetirementWorkFailedCode)
			}
		case knowl.StatusApplying:
			checks = append(checks, pending{len(out) - 1, id})
		case knowl.StatusReceived, knowl.StatusPlanned, knowl.StatusAwaitingReview:
			s.Queued++
		default:
			s.Unknown++
			block(s, unknown)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Do not access the filesystem until the SQL cursor has released its connection.
	for _, check := range checks {
		s := &out[check.index]
		if projection == nil {
			s.Unknown++
			block(s, unknown)
			continue
		}
		projected, e := projection.RetirementProjectionPending(ctx, scope, check.id)
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case e != nil:
			s.Unknown++
			block(s, unknown)
		case projected:
			s.PendingProjection++
		default:
			s.Queued++
		}
	}
	return out, nil
}

const unknown = "transfer.evidence_unknown"

func block(s *knowl.TransferStatus, code string) {
	if !slices.Contains(s.Blockers, code) {
		s.Blockers = append(s.Blockers, code)
	}
}

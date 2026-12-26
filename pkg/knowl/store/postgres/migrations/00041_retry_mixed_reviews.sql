-- +goose Up
-- Retry only the most recent failed review for each active page.
UPDATE knowl_operations AS o
SET status = 'received', failure_class = '', failure_reason = '',
    maintenance_diagnostics = '', retry_attempt = 0, work_ready_at = updated_at
WHERE work_kind = 'source_retirement_page' AND status = 'failed'
  AND failure_class = 'retirement_planning' AND failure_reason = 'retirement.plan_invalid'
  AND commit_generation = '' AND plan_digest = ''
  AND EXISTS (
    SELECT 1 FROM knowl_retirement_operation_owners r
    JOIN knowl_source_lifecycle l ON l.scope = r.scope AND l.adapter = r.source_adapter
      AND l.source_id = r.source_id AND l.retirement_generation = r.retirement_generation
    JOIN knowl_source_supersession b ON b.scope = r.scope AND b.predecessor_adapter = r.source_adapter
      AND b.predecessor_id = r.source_id
    WHERE r.scope = o.scope AND r.operation_id = o.operation_id
      AND l.state IN ('superseded', 'retiring') AND b.phase = 'superseded' AND NOT b.paused
      AND NOT EXISTS (
        SELECT 1 FROM knowl_retirement_operation_owners newer
        JOIN knowl_operations op ON op.scope = newer.scope AND op.operation_id = newer.operation_id
        WHERE newer.scope = r.scope AND newer.source_adapter = r.source_adapter
          AND newer.source_id = r.source_id AND newer.page_id = r.page_id
          AND newer.retirement_generation = r.retirement_generation
          AND (op.updated_at > o.updated_at OR (op.updated_at = o.updated_at AND op.operation_id > o.operation_id))
      )
      AND (r.transfer_counts::jsonb ->> 'Generation')::bigint = b.generation
      AND (r.transfer_counts::jsonb ->> 'Changed')::bigint > 0
  );

-- +goose Down
-- Requeued work may already have published. Preserve its current state.
SELECT 1;

-- +goose Up
-- 0 = readable, 1 = removal in progress, 2 = removed
ALTER TABLE knowl_sync_runs ADD COLUMN staging_state INTEGER NOT NULL DEFAULT 0 CHECK (staging_state IN (0,1,2));
CREATE INDEX knowl_sync_retention ON knowl_sync_runs(scope, staging_state DESC, run_id)
    WHERE staging_state < 2 AND status IN ('succeeded','failed');

-- +goose Down
DROP INDEX knowl_sync_retention;
ALTER TABLE knowl_sync_runs DROP COLUMN staging_state;

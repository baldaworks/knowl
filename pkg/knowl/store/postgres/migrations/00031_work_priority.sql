-- +goose Up
ALTER TABLE knowl_operations ADD COLUMN work_priority INTEGER NOT NULL DEFAULT 0 CHECK (work_priority IN (0, 1));

-- +goose Down
ALTER TABLE knowl_operations DROP COLUMN work_priority;

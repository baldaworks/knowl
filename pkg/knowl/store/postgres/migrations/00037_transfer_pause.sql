-- +goose Up
ALTER TABLE knowl_source_supersession ADD COLUMN paused BOOLEAN NOT NULL DEFAULT FALSE;

-- +goose Down
ALTER TABLE knowl_source_supersession DROP COLUMN paused;

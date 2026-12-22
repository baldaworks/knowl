-- +goose Up
CREATE TABLE knowl_transfer_resolutions (
    scope TEXT NOT NULL,
    path TEXT NOT NULL,
    predecessor_adapter TEXT NOT NULL,
    predecessor_id TEXT NOT NULL,
    binding_generation BIGINT NOT NULL,
    operation_id TEXT NOT NULL,
    commit_generation TEXT NOT NULL,
    digest TEXT NOT NULL,
    PRIMARY KEY (scope, path, predecessor_adapter, predecessor_id)
);
ALTER TABLE knowl_operations ADD COLUMN consumed_resolution TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE knowl_operations DROP COLUMN consumed_resolution;
DROP TABLE knowl_transfer_resolutions;

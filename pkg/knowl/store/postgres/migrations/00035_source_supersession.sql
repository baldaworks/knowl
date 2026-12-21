-- +goose Up
CREATE TABLE knowl_source_supersession (
    scope TEXT NOT NULL,
    predecessor_adapter TEXT NOT NULL,
    predecessor_id TEXT NOT NULL,
    successor_adapter TEXT NOT NULL,
    successor_id TEXT NOT NULL,
    phase TEXT NOT NULL CHECK (phase = 'pending'),
    generation BIGINT NOT NULL CHECK (generation > 0),
    accepted_run_id TEXT CHECK (accepted_run_id IS NULL),
    PRIMARY KEY (scope, predecessor_adapter, predecessor_id)
);

-- +goose Down
DROP TABLE knowl_source_supersession;

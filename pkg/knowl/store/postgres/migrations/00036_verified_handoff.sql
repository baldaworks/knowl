-- +goose Up
ALTER TABLE knowl_source_supersession RENAME TO prior_binding;
CREATE TABLE knowl_source_supersession (
    scope TEXT NOT NULL,
    predecessor_adapter TEXT NOT NULL,
    predecessor_id TEXT NOT NULL,
    successor_adapter TEXT NOT NULL,
    successor_id TEXT NOT NULL,
    phase TEXT NOT NULL CHECK (phase IN ('pending','superseded')),
    generation BIGINT NOT NULL CHECK (generation > 0),
    accepted_run_id TEXT CHECK ((phase='pending' AND accepted_run_id IS NULL) OR (phase='superseded' AND accepted_run_id IS NOT NULL AND trim(accepted_run_id) <> '')),
    PRIMARY KEY (scope, predecessor_adapter, predecessor_id)
);

INSERT INTO knowl_source_supersession SELECT * FROM prior_binding;
DROP TABLE prior_binding;
ALTER TABLE knowl_source_lifecycle DROP CONSTRAINT knowl_source_lifecycle_state_check;
ALTER TABLE knowl_source_lifecycle ADD CONSTRAINT knowl_source_lifecycle_state_check CHECK (state IN ('active', 'superseded', 'retiring', 'deleted'));
ALTER TABLE knowl_source_lifecycle DROP CONSTRAINT knowl_source_lifecycle_binding_check;

ALTER TABLE knowl_source_lifecycle ADD CONSTRAINT knowl_source_lifecycle_binding_check CHECK (
 (length(config_digest) = 64 AND recovery_proof_digest = '') OR
 (config_digest = '' AND length(recovery_proof_digest) = 64 AND state IN ('superseded', 'retiring', 'deleted') AND recovery_proof_payload <> '')
);

ALTER TABLE knowl_sync_runs ADD COLUMN handoff_epoch BIGINT NOT NULL DEFAULT 0;

-- Current configuration may differ from the predecessor's immutable evidence.
ALTER TABLE knowl_source_lifecycle ADD COLUMN superseded_config_digest TEXT NOT NULL DEFAULT '' CHECK (length(superseded_config_digest) IN (0,64));

-- +goose Down
ALTER TABLE knowl_source_lifecycle DROP COLUMN superseded_config_digest;
ALTER TABLE knowl_source_supersession RENAME TO prior_binding;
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

INSERT INTO knowl_source_supersession SELECT * FROM prior_binding;
DROP TABLE prior_binding;
ALTER TABLE knowl_source_lifecycle DROP CONSTRAINT knowl_source_lifecycle_state_check;
ALTER TABLE knowl_source_lifecycle ADD CONSTRAINT knowl_source_lifecycle_state_check CHECK (state IN ('active', 'retiring', 'deleted'));
ALTER TABLE knowl_source_lifecycle DROP CONSTRAINT knowl_source_lifecycle_binding_check;

ALTER TABLE knowl_source_lifecycle ADD CONSTRAINT knowl_source_lifecycle_binding_check CHECK (
 (length(config_digest) = 64 AND recovery_proof_digest = '') OR
 (config_digest = '' AND length(recovery_proof_digest) = 64 AND state IN ('retiring', 'deleted') AND recovery_proof_payload <> '')
);

ALTER TABLE knowl_sync_runs DROP COLUMN handoff_epoch;

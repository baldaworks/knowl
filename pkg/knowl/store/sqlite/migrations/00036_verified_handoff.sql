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
ALTER TABLE knowl_source_lifecycle RENAME TO knowl_source_lifecycle_prior_handoff;
CREATE TABLE knowl_source_lifecycle (
 scope TEXT NOT NULL,
 adapter TEXT COLLATE BINARY NOT NULL CHECK (adapter IN ('wiki-filesystem', 'git', 'llms-txt')),
 source_id TEXT COLLATE BINARY NOT NULL,
 state TEXT NOT NULL CHECK (state IN ('active', 'superseded', 'retiring', 'deleted')),
 config_digest TEXT NOT NULL,
 authority_generation TEXT NOT NULL CHECK (length(authority_generation) = 64),
 authority_epoch INTEGER NOT NULL DEFAULT 0 CHECK (authority_epoch >= 0),
 activated_generation TEXT NOT NULL CHECK (length(activated_generation) = 64),
 activated_epoch INTEGER NOT NULL DEFAULT 0 CHECK (activated_epoch >= 0),
 retirement_generation TEXT NOT NULL DEFAULT '' CHECK (retirement_generation = '' OR length(retirement_generation) = 64),
 retirement_epoch INTEGER NOT NULL DEFAULT 0 CHECK (retirement_epoch >= 0),
 scan_cursor TEXT NOT NULL DEFAULT '' CHECK (length(CAST(scan_cursor AS BLOB)) <= 4096),
 scan_round_matches INTEGER NOT NULL DEFAULT 0 CHECK (scan_round_matches >= 0),
 scan_complete INTEGER NOT NULL DEFAULT 0 CHECK (scan_complete IN (0, 1)),
 ready INTEGER NOT NULL DEFAULT 0 CHECK (ready IN (0, 1)),
 blocker_code TEXT NOT NULL DEFAULT '' CHECK (length(CAST(blocker_code AS BLOB)) <= 128),
 activated_at TEXT NOT NULL, retiring_at TEXT NOT NULL DEFAULT '', deleted_at TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL,
 replacement_pending INTEGER NOT NULL DEFAULT 0 CHECK (replacement_pending BETWEEN 0 AND 128),
 recovery_proof_payload TEXT NOT NULL DEFAULT '' CHECK (length(CAST(recovery_proof_payload AS BLOB)) <= 65536),
 recovery_proof_digest TEXT NOT NULL DEFAULT '' CHECK (recovery_proof_digest = '' OR length(recovery_proof_digest) = 64),
 CHECK ((length(config_digest) = 64 AND recovery_proof_digest = '') OR (config_digest = '' AND length(recovery_proof_digest) = 64 AND state IN ('superseded', 'retiring', 'deleted') AND recovery_proof_payload <> '')),
 PRIMARY KEY(scope, adapter, source_id)
);
INSERT INTO knowl_source_lifecycle SELECT * FROM knowl_source_lifecycle_prior_handoff;
DROP TABLE knowl_source_lifecycle_prior_handoff;
CREATE INDEX knowl_source_lifecycle_scope_state ON knowl_source_lifecycle(scope, state, adapter, source_id);
CREATE INDEX knowl_source_lifecycle_scan_eligibility ON knowl_source_lifecycle(scope, state, scan_complete, adapter, source_id);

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
ALTER TABLE knowl_source_lifecycle RENAME TO knowl_source_lifecycle_prior_handoff;
CREATE TABLE knowl_source_lifecycle (
 scope TEXT NOT NULL,
 adapter TEXT COLLATE BINARY NOT NULL CHECK (adapter IN ('wiki-filesystem', 'git', 'llms-txt')),
 source_id TEXT COLLATE BINARY NOT NULL,
 state TEXT NOT NULL CHECK (state IN ('active', 'retiring', 'deleted')),
 config_digest TEXT NOT NULL,
 authority_generation TEXT NOT NULL CHECK (length(authority_generation) = 64),
 authority_epoch INTEGER NOT NULL DEFAULT 0 CHECK (authority_epoch >= 0),
 activated_generation TEXT NOT NULL CHECK (length(activated_generation) = 64),
 activated_epoch INTEGER NOT NULL DEFAULT 0 CHECK (activated_epoch >= 0),
 retirement_generation TEXT NOT NULL DEFAULT '' CHECK (retirement_generation = '' OR length(retirement_generation) = 64),
 retirement_epoch INTEGER NOT NULL DEFAULT 0 CHECK (retirement_epoch >= 0),
 scan_cursor TEXT NOT NULL DEFAULT '' CHECK (length(CAST(scan_cursor AS BLOB)) <= 4096),
 scan_round_matches INTEGER NOT NULL DEFAULT 0 CHECK (scan_round_matches >= 0),
 scan_complete INTEGER NOT NULL DEFAULT 0 CHECK (scan_complete IN (0, 1)),
 ready INTEGER NOT NULL DEFAULT 0 CHECK (ready IN (0, 1)),
 blocker_code TEXT NOT NULL DEFAULT '' CHECK (length(CAST(blocker_code AS BLOB)) <= 128),
 activated_at TEXT NOT NULL, retiring_at TEXT NOT NULL DEFAULT '', deleted_at TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL,
 replacement_pending INTEGER NOT NULL DEFAULT 0 CHECK (replacement_pending BETWEEN 0 AND 128),
 recovery_proof_payload TEXT NOT NULL DEFAULT '' CHECK (length(CAST(recovery_proof_payload AS BLOB)) <= 65536),
 recovery_proof_digest TEXT NOT NULL DEFAULT '' CHECK (recovery_proof_digest = '' OR length(recovery_proof_digest) = 64),
 CHECK ((length(config_digest) = 64 AND recovery_proof_digest = '') OR (config_digest = '' AND length(recovery_proof_digest) = 64 AND state IN ('retiring', 'deleted') AND recovery_proof_payload <> '')),
 PRIMARY KEY(scope, adapter, source_id)
);
INSERT INTO knowl_source_lifecycle SELECT * FROM knowl_source_lifecycle_prior_handoff;
DROP TABLE knowl_source_lifecycle_prior_handoff;
CREATE INDEX knowl_source_lifecycle_scope_state ON knowl_source_lifecycle(scope, state, adapter, source_id);
CREATE INDEX knowl_source_lifecycle_scan_eligibility ON knowl_source_lifecycle(scope, state, scan_complete, adapter, source_id);

ALTER TABLE knowl_sync_runs DROP COLUMN handoff_epoch;

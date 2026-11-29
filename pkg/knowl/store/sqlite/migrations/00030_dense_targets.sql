-- +goose Up
-- Revisions are independent of the lexical rows, which are replaced on every
-- commit. Desired membership and the target are committed with those rows.
CREATE TABLE knowl_dense_targets (
    scope TEXT PRIMARY KEY NOT NULL,
    generation BIGINT NOT NULL CHECK (generation > 0),
    snapshot_digest TEXT NOT NULL,
    space TEXT NOT NULL,
    dimensions INTEGER NOT NULL CHECK ((dimensions = 0 AND space = '') OR (dimensions BETWEEN 1 AND 4096 AND length(space) = 64)),
    ready BOOLEAN NOT NULL DEFAULT FALSE,
    gc_after BIGINT NOT NULL DEFAULT 0,
    ready_chunks BIGINT NOT NULL DEFAULT 0 CHECK (ready_chunks >= 0)
);

CREATE TABLE knowl_dense_revisions (
    scope TEXT NOT NULL,
    space TEXT NOT NULL,
    page_id TEXT NOT NULL,
    revision TEXT NOT NULL,
    next_ordinal INTEGER NOT NULL DEFAULT 0 CHECK (next_ordinal >= 0),
    complete BOOLEAN NOT NULL DEFAULT FALSE,
    claim_token TEXT NOT NULL DEFAULT '',
    lease_until BIGINT NOT NULL DEFAULT 0,
    failure_reason TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (scope, space, page_id, revision)
);

CREATE INDEX knowl_dense_pending ON knowl_dense_revisions(scope, space, complete, lease_until, page_id, revision);

CREATE INDEX knowl_dense_failures ON knowl_dense_revisions(scope, space, lease_until DESC, page_id)
    WHERE complete=FALSE AND failure_reason<>'';

CREATE TABLE knowl_dense_pages (
    scope TEXT NOT NULL,
    page_id TEXT NOT NULL,
    page_digest TEXT NOT NULL,
    revision TEXT NOT NULL,
    space TEXT NOT NULL,
    PRIMARY KEY (scope, page_id),
    FOREIGN KEY (scope, space, page_id, revision)
        REFERENCES knowl_dense_revisions(scope, space, page_id, revision)
);

CREATE TABLE knowl_dense_chunks (
    scope TEXT NOT NULL,
    space TEXT NOT NULL,
    page_id TEXT NOT NULL,
    revision TEXT NOT NULL,
    ordinal INTEGER NOT NULL CHECK (ordinal >= 0),
    content_hash TEXT NOT NULL CHECK (length(content_hash) = 64),
    dimensions INTEGER NOT NULL CHECK (dimensions BETWEEN 1 AND 4096),
    vector BLOB NOT NULL CHECK (length(vector) = dimensions * 4),
    PRIMARY KEY (scope, space, page_id, revision, ordinal),
    FOREIGN KEY (scope, space, page_id, revision)
        REFERENCES knowl_dense_revisions(scope, space, page_id, revision) ON DELETE CASCADE
);
CREATE INDEX knowl_dense_reuse ON knowl_dense_chunks(scope, space, page_id, content_hash);

DELETE FROM knowl_embedding_state;

-- +goose Down
DROP TABLE knowl_dense_chunks;
DROP TABLE knowl_dense_pages;
DROP TABLE knowl_dense_revisions;
DROP TABLE knowl_dense_targets;

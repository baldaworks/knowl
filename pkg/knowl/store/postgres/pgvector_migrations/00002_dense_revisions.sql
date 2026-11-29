-- +goose Up
-- +goose StatementBegin
DO $$
DECLARE
    extension_schema text;
BEGIN
    SELECT n.nspname INTO STRICT extension_schema
    FROM pg_extension e JOIN pg_namespace n ON n.oid=e.extnamespace
    JOIN pg_type t ON t.typnamespace=n.oid AND t.typname='vector'
    JOIN pg_depend d ON d.classid='pg_type'::regclass AND d.objid=t.oid AND d.refclassid='pg_extension'::regclass AND d.refobjid=e.oid AND d.deptype='e'
    WHERE e.extname='vector';
    EXECUTE format($ddl$
CREATE TABLE knowl_dense_chunks (
    scope TEXT NOT NULL,
    space TEXT NOT NULL,
    page_id TEXT NOT NULL,
    revision TEXT NOT NULL,
    ordinal INTEGER NOT NULL CHECK (ordinal >= 0),
    content_hash TEXT NOT NULL CHECK (length(content_hash) = 64),
    dimensions INTEGER NOT NULL CHECK (dimensions BETWEEN 1 AND 4096),
    vector %1$I.vector NOT NULL CHECK (%1$I.vector_dims(vector) = dimensions),
    PRIMARY KEY (scope, space, page_id, revision, ordinal),
    FOREIGN KEY (scope, space, page_id, revision)
        REFERENCES knowl_dense_revisions(scope, space, page_id, revision) ON DELETE CASCADE
)
$ddl$, extension_schema);
END $$;
-- +goose StatementEnd
CREATE INDEX knowl_dense_reuse ON knowl_dense_chunks(scope, space, page_id, content_hash);

-- +goose Down
DROP TABLE knowl_dense_chunks;
UPDATE knowl_dense_targets SET ready=FALSE, ready_chunks=0;
UPDATE knowl_dense_revisions SET complete=FALSE, next_ordinal=0, claim_token='', lease_until=0, failure_reason='';

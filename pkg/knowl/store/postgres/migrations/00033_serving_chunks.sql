-- +goose Up
-- Only previously published, still-current memberships may serve during indexing.
ALTER TABLE knowl_dense_pages ADD COLUMN served_chunks INTEGER NOT NULL DEFAULT 0 CHECK (served_chunks >= 0);
ALTER TABLE knowl_dense_targets ADD COLUMN retained_chunks BIGINT NOT NULL DEFAULT 0 CHECK (retained_chunks >= 0);

UPDATE knowl_dense_pages AS d SET served_chunks=r.next_ordinal
FROM knowl_dense_revisions r JOIN knowl_dense_targets t USING(scope,space)
WHERE t.ready AND r.complete AND d.scope=r.scope AND d.space=r.space
  AND d.page_id=r.page_id AND d.revision=r.revision;

-- +goose Down
ALTER TABLE knowl_dense_targets DROP COLUMN retained_chunks;
ALTER TABLE knowl_dense_pages DROP COLUMN served_chunks;

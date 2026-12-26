-- +goose Up
ALTER TABLE knowl_source_supersession ADD COLUMN document_renames TEXT NOT NULL DEFAULT '{}';

-- Rediscover remaining citations, including those on partially transferred pages.
UPDATE knowl_source_lifecycle SET scan_cursor='', scan_round_matches=0, scan_complete=FALSE
WHERE state='superseded';

-- +goose Down
ALTER TABLE knowl_source_supersession DROP COLUMN document_renames;

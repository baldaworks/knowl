-- +goose Up
ALTER TABLE knowl_source_lifecycle DROP CONSTRAINT knowl_source_lifecycle_adapter_check;
ALTER TABLE knowl_source_lifecycle ADD CONSTRAINT knowl_source_lifecycle_adapter_check CHECK (adapter IN ('wiki-filesystem', 'git', 'llms-txt'));

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM knowl_source_lifecycle WHERE adapter = 'llms-txt') THEN
  RAISE EXCEPTION 'retire llms-txt source owners before downgrade' USING ERRCODE = '55000';
 END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE knowl_source_lifecycle DROP CONSTRAINT knowl_source_lifecycle_adapter_check;
ALTER TABLE knowl_source_lifecycle ADD CONSTRAINT knowl_source_lifecycle_adapter_check CHECK (adapter IN ('wiki-filesystem', 'git'));

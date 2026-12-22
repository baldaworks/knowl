-- +goose Up
ALTER TABLE knowl_retirement_operation_owners ADD COLUMN transfer_counts TEXT;

-- +goose Down
ALTER TABLE knowl_retirement_operation_owners DROP COLUMN transfer_counts;

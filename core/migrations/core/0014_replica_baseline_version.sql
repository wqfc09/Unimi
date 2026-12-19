-- +goose Up
ALTER TABLE res_replica_baseline ADD COLUMN resource_version INTEGER NOT NULL DEFAULT 0;

-- +goose Down
-- Core migrations are forward-only; preserving the recorded baseline version
-- is required for candidate reconciliation.

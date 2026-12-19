-- +goose Up
-- A Workspace may fan out one immutable Baseline into multiple independent
-- child-Agent Replicas. The prior index reserved the whole Workspace for one
-- active Replica and made a failed materialization block later children.
DROP INDEX IF EXISTS replica_active_workspace;

-- +goose Down
-- Forward-only: restoring the one-Replica-per-Workspace index would reject
-- valid child fan-out and cannot be done safely while multiple rows exist.

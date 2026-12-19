-- +goose Up
ALTER TABLE authz_client ADD COLUMN agent_thread TEXT CHECK (agent_thread IS NULL OR (auth_kind='api_key' AND substr(agent_thread,1,4)='thr_'));

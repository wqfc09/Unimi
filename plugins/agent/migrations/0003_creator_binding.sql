-- +goose Up
ALTER TABLE p_agent_thread ADD COLUMN creator_ref TEXT;
CREATE INDEX p_agent_thread_creator ON p_agent_thread(creator_ref) WHERE creator_ref IS NOT NULL;

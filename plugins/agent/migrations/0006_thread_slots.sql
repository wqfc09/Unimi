ALTER TABLE p_agent_thread ADD COLUMN compute_mode TEXT NOT NULL DEFAULT 'auto' CHECK (compute_mode IN ('auto','explicit','agent'));
ALTER TABLE p_agent_thread ADD COLUMN compute_node TEXT;
ALTER TABLE p_agent_thread ADD COLUMN storage_node TEXT;
ALTER TABLE p_agent_thread ADD COLUMN slot_selection TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(slot_selection));

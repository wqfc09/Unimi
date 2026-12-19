ALTER TABLE p_agent_thread ADD COLUMN replica_recovery_state TEXT NOT NULL DEFAULT '' CHECK (replica_recovery_state IN ('','pending','blocked'));
ALTER TABLE p_agent_thread ADD COLUMN replica_recovery_reason TEXT;

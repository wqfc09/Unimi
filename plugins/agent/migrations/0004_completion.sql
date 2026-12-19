CREATE TABLE p_agent_completion (
  thread TEXT PRIMARY KEY REFERENCES p_agent_thread(id),
  plan TEXT NOT NULL,
  plan_version INTEGER NOT NULL,
  handoff TEXT NOT NULL,
  note TEXT,
  work TEXT NOT NULL,
  requested_at INTEGER NOT NULL,
  cleaned_at INTEGER
) STRICT;

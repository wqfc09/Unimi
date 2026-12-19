CREATE TABLE p_collab_plan (
  id TEXT PRIMARY KEY,
  workspace TEXT,
  session TEXT NOT NULL,
  goal TEXT NOT NULL,
  state TEXT NOT NULL CHECK (state IN ('active','done','abandoned','archived')),
  pending_delivery INTEGER NOT NULL DEFAULT 0 CHECK (pending_delivery IN (0,1)),
  version INTEGER NOT NULL DEFAULT 1,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
) STRICT;

CREATE TABLE p_collab_step (
  plan TEXT NOT NULL REFERENCES p_collab_plan(id),
  ordinal INTEGER NOT NULL,
  title TEXT NOT NULL,
  state TEXT NOT NULL CHECK (state IN ('todo','claimed','claimed_done','done','skipped')),
  claimed_by TEXT,
  lease TEXT,
  evidence TEXT,
  PRIMARY KEY (plan, ordinal)
) STRICT;

CREATE TABLE p_collab_note (
  id TEXT PRIMARY KEY,
  kind TEXT NOT NULL CHECK (kind IN ('finding','decision','gotcha','handoff')),
  scope TEXT NOT NULL CHECK (scope IN ('personal','workspace','session','work')),
  scope_ref TEXT,
  session TEXT,
  body TEXT NOT NULL,
  supersedes TEXT,
  machine INTEGER NOT NULL DEFAULT 0 CHECK (machine IN (0,1)),
  pending_delivery INTEGER NOT NULL DEFAULT 0 CHECK (pending_delivery IN (0,1)),
  archived_at INTEGER,
  created_by TEXT NOT NULL,
  created_at INTEGER NOT NULL
) STRICT;

CREATE INDEX p_collab_note_scope_idx ON p_collab_note(scope,scope_ref,id DESC);

CREATE TABLE IF NOT EXISTS p_filesystem_checkout (
  id TEXT PRIMARY KEY,
  workspace TEXT NOT NULL,
  snapshot TEXT NOT NULL,
  requester TEXT NOT NULL,
  method TEXT NOT NULL CHECK (method IN ('local_snapshot','git_clone','restic_restore','mcp_only','blocked')),
  location TEXT,
  freshness TEXT NOT NULL DEFAULT 'latest' CHECK (freshness IN ('latest','available')),
  backfill_work TEXT,
  path TEXT,
  stale_note TEXT,
  base_resource_version INTEGER,
  base_source_revision TEXT,
  replica_id TEXT,
  created_at INTEGER NOT NULL,
  released_at INTEGER
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS p_filesystem_checkout_active_owner
  ON p_filesystem_checkout(workspace, snapshot, requester)
  WHERE released_at IS NULL;

-- ReplicaMaterializer 的 provider 私有投影。Core 只消费 opaque 引用；path
-- 仅供本插件在受控根内读写，绝不出现在回执、Work intent 或事件中。
CREATE TABLE IF NOT EXISTS p_filesystem_replica_baseline (
  id           TEXT PRIMARY KEY,
  workspace    TEXT NOT NULL,
  source_ref   TEXT NOT NULL,
  revision     TEXT NOT NULL,
  manifest_ref TEXT NOT NULL,
  manifest     TEXT NOT NULL CHECK (json_valid(manifest)),
  excludes     TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(excludes)),
  owner        TEXT NOT NULL,
  resource_version INTEGER NOT NULL DEFAULT 0,
  captured_at  INTEGER NOT NULL,
  UNIQUE (workspace, source_ref, revision)
) STRICT;

CREATE TABLE IF NOT EXISTS p_filesystem_replica (
  id              TEXT PRIMARY KEY,
  workspace       TEXT NOT NULL,
  owner           TEXT NOT NULL,
  provider        TEXT NOT NULL,
  materializer    TEXT NOT NULL,
  baseline_id     TEXT NOT NULL,
  baseline_ref    TEXT NOT NULL,
  baseline_manifest_ref TEXT,
  mode            TEXT NOT NULL CHECK (mode IN ('manifest_copy','overlay_fuse','git_clone')),
  state           TEXT NOT NULL CHECK (state IN ('candidate','materializing','materialized','capturing','released','retained','unknown')),
  path_ref        TEXT NOT NULL,
  path            TEXT NOT NULL,
  manifest_ref    TEXT,
  delta_ref       TEXT,
  candidate_ref   TEXT,
  work_ref        TEXT,
  lease_id        TEXT,
  lease_expires_at INTEGER,
  created_at      INTEGER NOT NULL,
  materialized_at INTEGER,
  released_at     INTEGER,
  version         INTEGER NOT NULL DEFAULT 1
) STRICT;
CREATE INDEX IF NOT EXISTS p_filesystem_replica_workspace ON p_filesystem_replica(workspace, state, created_at);
CREATE INDEX IF NOT EXISTS p_filesystem_replica_owner ON p_filesystem_replica(owner, state);
CREATE UNIQUE INDEX IF NOT EXISTS p_filesystem_replica_active_workspace
  ON p_filesystem_replica(workspace)
  WHERE state IN ('candidate','materializing','materialized','capturing','unknown');

CREATE TABLE IF NOT EXISTS p_filesystem_replica_lease (
  id          TEXT PRIMARY KEY,
  replica     TEXT NOT NULL,
  owner       TEXT NOT NULL,
  expires_at  INTEGER NOT NULL,
  renewed_at  INTEGER NOT NULL,
  released_at INTEGER
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS p_filesystem_replica_active_lease
  ON p_filesystem_replica_lease(replica)
  WHERE released_at IS NULL;

CREATE TABLE IF NOT EXISTS p_filesystem_replica_manifest (
  ref         TEXT PRIMARY KEY,
  replica     TEXT,
  baseline    TEXT,
  entries     TEXT NOT NULL CHECK (json_valid(entries)),
  created_at  INTEGER NOT NULL
) STRICT;

CREATE TABLE IF NOT EXISTS p_filesystem_replica_artifact (
  ref         TEXT PRIMARY KEY,
  replica     TEXT NOT NULL,
  kind        TEXT NOT NULL CHECK (kind IN ('file','change_set','manifest')),
  path        TEXT NOT NULL,
  size        INTEGER NOT NULL CHECK (size >= 0),
  digest      TEXT,
  created_at  INTEGER NOT NULL,
  released_at INTEGER
) STRICT;
CREATE INDEX IF NOT EXISTS p_filesystem_replica_artifact_by_replica
  ON p_filesystem_replica_artifact(replica, released_at);

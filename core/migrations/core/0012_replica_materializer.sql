-- +goose Up
-- Replica 的持久事实只保存 opaque 引用。宿主绝对路径、restic 仓库地址和秘密
-- 留在 provider 私有存储中，禁止进入 Core 事件或资源投影。
CREATE TABLE res_replica_baseline (
  id           TEXT PRIMARY KEY,                 -- base_ + ULID
  workspace    TEXT NOT NULL REFERENCES res_workspace(id),
  source_ref   TEXT NOT NULL,                    -- S-... 或其他逻辑资源引用
  revision     TEXT NOT NULL,
  manifest_ref TEXT NOT NULL,                    -- manifest_ + ULID
  excludes     TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(excludes)),
  owner        TEXT NOT NULL,
  captured_at  INTEGER NOT NULL,
  UNIQUE (workspace, source_ref, revision)
) STRICT;

CREATE TABLE res_replica (
  id             TEXT PRIMARY KEY,               -- rep_ + ULID
  workspace      TEXT NOT NULL REFERENCES res_workspace(id),
  owner          TEXT NOT NULL,                  -- thr_ / ses_ / coordinator ref
  provider       TEXT NOT NULL,                  -- selected provider ID
  materializer   TEXT NOT NULL,                  -- replica.materializer@1
  baseline_id    TEXT NOT NULL REFERENCES res_replica_baseline(id),
  baseline_ref   TEXT NOT NULL,
  baseline_manifest_ref TEXT,
  mode           TEXT NOT NULL CHECK (mode IN ('manifest_copy','overlay_fuse','git_clone')),
  state          TEXT NOT NULL CHECK (state IN ('candidate','materializing','materialized','capturing','released','retained','unknown')),
  path_ref       TEXT NOT NULL,                  -- opaque provider handle
  manifest_ref   TEXT,
  delta_ref      TEXT,
  candidate_ref  TEXT,
  work_ref       TEXT,
  created_at     INTEGER NOT NULL,
  materialized_at INTEGER,
  released_at    INTEGER,
  version        INTEGER NOT NULL DEFAULT 1
) STRICT;
CREATE INDEX replica_by_workspace ON res_replica(workspace, state, created_at);
CREATE INDEX replica_by_owner ON res_replica(owner, state);
CREATE UNIQUE INDEX replica_active_workspace ON res_replica(workspace)
  WHERE state IN ('candidate','materializing','materialized','capturing','unknown');

CREATE TABLE res_replica_lease (
  id          TEXT PRIMARY KEY,                  -- ls_ + ULID
  replica     TEXT NOT NULL REFERENCES res_replica(id),
  owner       TEXT NOT NULL,
  expires_at  INTEGER NOT NULL,
  renewed_at  INTEGER NOT NULL,
  released_at INTEGER
) STRICT;
CREATE UNIQUE INDEX replica_active_lease ON res_replica_lease(replica)
  WHERE released_at IS NULL;

CREATE TABLE res_replica_artifact (
  ref         TEXT PRIMARY KEY,                  -- art_ + ULID
  replica     TEXT NOT NULL REFERENCES res_replica(id),
  kind        TEXT NOT NULL CHECK (kind IN ('file','change_set','manifest')),
  size        INTEGER NOT NULL CHECK (size >= 0),
  digest      TEXT,
  created_at  INTEGER NOT NULL,
  released_at INTEGER
) STRICT;
CREATE INDEX replica_artifact_by_replica ON res_replica_artifact(replica, released_at);

-- Candidate 只持有 opaque Replica 引用；兼容旧 homes 时该列由 migration 添加。
ALTER TABLE res_candidate ADD COLUMN replica_id TEXT;
CREATE INDEX candidate_replica ON res_candidate(replica_id)
  WHERE replica_id IS NOT NULL;

-- +goose Down
-- Core migrations are forward-only; dropping these tables would discard
-- ownership and cleanup evidence.

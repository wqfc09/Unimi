-- +goose Up
CREATE TABLE sync_snapshot_presence (
  workspace TEXT NOT NULL,
  snapshot TEXT NOT NULL,
  source_node TEXT NOT NULL,
  provider TEXT NOT NULL,
  artifact_ref TEXT NOT NULL,
  revision TEXT NOT NULL,
  digest_sha256 TEXT NOT NULL,
  size_bytes INTEGER NOT NULL,
  observed_at INTEGER NOT NULL,
  expires_at INTEGER,
  PRIMARY KEY (workspace, snapshot, source_node, provider, artifact_ref)
) STRICT;
CREATE INDEX sync_snapshot_presence_lookup ON sync_snapshot_presence(workspace, snapshot, observed_at);

-- +goose Down
DROP TABLE sync_snapshot_presence;

-- +goose Up
CREATE TABLE store_config_revision (
  version      INTEGER PRIMARY KEY CHECK (version > 0),
  node_id      TEXT NOT NULL,
  node_profile TEXT NOT NULL CHECK (node_profile IN ('agent','storage','relay','minimal')),
  node_listen  TEXT NOT NULL,
  log_info_ms  INTEGER NOT NULL CHECK (log_info_ms >= 86400000),
  log_warn_ms  INTEGER NOT NULL CHECK (log_warn_ms >= 86400000),
  log_error_ms INTEGER NOT NULL CHECK (log_error_ms >= 86400000),
  created_at   INTEGER NOT NULL
) STRICT;

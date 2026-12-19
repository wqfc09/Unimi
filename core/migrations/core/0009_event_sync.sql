-- +goose Up
-- 0001 was already shipped in some development homes with unsigned outbox
-- rows and a single message-ID cursor. Do not invent signatures for those
-- rows: a non-empty outbox requires rebuilding the local state database.
CREATE TABLE _unimi_0009_outbox_guard (must_be_empty INTEGER NOT NULL CHECK (must_be_empty = 0)) STRICT;
INSERT INTO _unimi_0009_outbox_guard SELECT 1 FROM outbox LIMIT 1;
DROP TABLE _unimi_0009_outbox_guard;

-- A legacy last_event cursor has no source/resource dimensions. Preserve the
-- clean contract by requiring a rebuild instead of guessing its position.
CREATE TABLE _unimi_0009_cursor_guard (must_be_empty INTEGER NOT NULL CHECK (must_be_empty = 0)) STRICT;
INSERT INTO _unimi_0009_cursor_guard SELECT 1 FROM consumer_cursor LIMIT 1;
DROP TABLE _unimi_0009_cursor_guard;

DROP INDEX IF EXISTS outbox_resource_seq;
DROP INDEX IF EXISTS outbox_undelivered;
DROP TABLE outbox;
CREATE TABLE outbox (
  id           TEXT PRIMARY KEY,
  type         TEXT NOT NULL,
  node         TEXT NOT NULL,
  resource     TEXT NOT NULL,
  seq          INTEGER NOT NULL,
  op           TEXT,
  at           INTEGER NOT NULL,
  data         TEXT NOT NULL CHECK (json_valid(data)),
  signature    TEXT NOT NULL CHECK (json_valid(signature)),
  resource_version TEXT NOT NULL,
  delivered_at INTEGER
) STRICT;
CREATE UNIQUE INDEX outbox_resource_seq ON outbox(node, resource, seq);
CREATE INDEX outbox_undelivered ON outbox(delivered_at) WHERE delivered_at IS NULL;

DROP TABLE IF EXISTS consumer_cursor;
CREATE TABLE consumer_cursor (
  consumer      TEXT NOT NULL,
  source_node   TEXT NOT NULL,
  resource_id   TEXT NOT NULL,
  received_seq  INTEGER NOT NULL DEFAULT 0 CHECK (received_seq >= 0),
  applied_seq   INTEGER NOT NULL DEFAULT 0 CHECK (applied_seq >= 0 AND applied_seq <= received_seq),
  updated_at    INTEGER NOT NULL,
  PRIMARY KEY (consumer, source_node, resource_id)
) STRICT;

DROP TABLE IF EXISTS agent_notification_cursor;
CREATE TABLE agent_notification_cursor (
  consumer   TEXT PRIMARY KEY,
  last_rowid INTEGER NOT NULL DEFAULT 0 CHECK (last_rowid >= 0),
  updated_at INTEGER NOT NULL
) STRICT;

-- +goose Down
-- Core migrations are forward-only; reverting would discard signed event data.

-- +goose Up
-- Node synchronization is an independent, expiring capability.  It is not
-- inherited from authz_node_delegation and never grants ordinary operations.
CREATE TABLE authz_sync_delegation (
  delegate_node TEXT NOT NULL REFERENCES res_node(id),
  operation    TEXT NOT NULL CHECK (operation IN ('sync.summary','sync.pull','sync.resync')),
  resource     TEXT NOT NULL,
  expires_at   INTEGER NOT NULL,
  updated_at   INTEGER NOT NULL,
  updated_by   TEXT NOT NULL REFERENCES authz_principal(id),
  PRIMARY KEY (delegate_node, operation, resource)
) STRICT;
CREATE INDEX authz_sync_delegation_expiry ON authz_sync_delegation(delegate_node, expires_at);

-- Durable sender-side acknowledgement.  delivered_at remains the local
-- plugin-delivery marker and is intentionally not used for remote progress.
CREATE TABLE sync_remote_cursor (
  peer          TEXT NOT NULL REFERENCES res_node(id),
  source_node   TEXT NOT NULL REFERENCES res_node(id),
  resource_id   TEXT NOT NULL,
  applied_seq   INTEGER NOT NULL DEFAULT 0 CHECK (applied_seq >= 0),
  updated_at    INTEGER NOT NULL,
  PRIMARY KEY (peer, source_node, resource_id)
) STRICT;

-- Durable evidence that this sender actually put an event on the wire. An
-- ACK cannot advance a cursor for an event that was never sent by this peer.
CREATE TABLE sync_remote_sent (
  peer          TEXT NOT NULL REFERENCES res_node(id),
  source_node   TEXT NOT NULL REFERENCES res_node(id),
  resource_id   TEXT NOT NULL,
  seq           INTEGER NOT NULL CHECK (seq >= 1),
  -- pending is a durable send claim; sent means the wire write returned
  -- successfully. Pending claims are retried after the attempted_at window.
  status        TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','sent')),
  attempted_at  INTEGER NOT NULL,
  sent_at       INTEGER,
  PRIMARY KEY (peer, source_node, resource_id, seq)
) STRICT;

-- Local bootstrap manifest for pullers. It is configured out-of-band on the
-- replica and only names resources to ask the source for; it does not grant
-- access and is never a public discovery operation.
CREATE TABLE sync_peer_resource (
  peer        TEXT NOT NULL REFERENCES res_node(id),
  resource_id TEXT NOT NULL,
  enabled     INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0,1)),
  PRIMARY KEY (peer, resource_id)
) STRICT;

-- Projection versions are independent from event sequence numbers.  A
-- resource adapter may only move this value forward.
CREATE TABLE sync_resource_version (
  source_node      TEXT NOT NULL REFERENCES res_node(id),
  resource_id      TEXT NOT NULL,
  resource_version TEXT NOT NULL,
  PRIMARY KEY (source_node, resource_id)
) STRICT;

-- Preserve scheduler state for trusted peers that already existed before this
-- migration. Future pairings create the initial idle row at the explicit
-- pairing boundary; ordinary events cannot enroll a peer.
INSERT INTO sync_peer(peer,mode,stale)
SELECT id,'idle',0 FROM res_node WHERE is_self=0 AND state='trusted'
ON CONFLICT(peer) DO NOTHING;

-- +goose Down
-- Core migrations are forward-only; reverting would discard sync state.

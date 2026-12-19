-- +goose Up
-- 一次性凭据及完整邀请码只在内存；此表仅保存请求墓碑和公开配对回执。
CREATE TABLE pairing_invitation (
  principal TEXT NOT NULL REFERENCES authz_principal(id),
  request_key TEXT NOT NULL,
  id TEXT NOT NULL UNIQUE,
  address TEXT NOT NULL,
  expires_at INTEGER NOT NULL,
  state TEXT NOT NULL CHECK (state IN ('pending','used','expired')),
  claim TEXT CHECK (claim IS NULL OR json_valid(claim)),
  receipt TEXT CHECK (receipt IS NULL OR json_valid(receipt)),
  PRIMARY KEY(principal, request_key)
) STRICT;

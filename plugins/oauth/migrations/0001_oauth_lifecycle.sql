CREATE TABLE p_oauth_client (
  id TEXT PRIMARY KEY,
  label TEXT NOT NULL,
  secret_sha256 TEXT,
  redirect_uris TEXT NOT NULL CHECK (json_valid(redirect_uris)),
  scopes TEXT NOT NULL CHECK (json_valid(scopes)),
  allow_registration INTEGER NOT NULL CHECK (allow_registration IN (0,1)),
  is_dynamic INTEGER NOT NULL CHECK (is_dynamic IN (0,1)),
  template_client TEXT,
  template_fingerprint TEXT,
  active INTEGER NOT NULL CHECK (active IN (0,1)),
  updated_at INTEGER NOT NULL
) STRICT;

CREATE TABLE p_oauth_grant (
  id TEXT PRIMARY KEY,
  client_id TEXT NOT NULL REFERENCES p_oauth_client(id),
  subject TEXT NOT NULL,
  delegating_client TEXT NOT NULL,
  resource TEXT NOT NULL,
  scopes TEXT NOT NULL CHECK (json_valid(scopes)),
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  revoked_at INTEGER
) STRICT;
CREATE INDEX p_oauth_grant_client ON p_oauth_grant(client_id, revoked_at, expires_at);
CREATE INDEX p_oauth_grant_delegation ON p_oauth_grant(delegating_client, revoked_at, expires_at);

CREATE TABLE p_oauth_code (
  code_hash TEXT PRIMARY KEY,
  grant_id TEXT NOT NULL REFERENCES p_oauth_grant(id),
  redirect_uri TEXT NOT NULL,
  code_challenge TEXT NOT NULL,
  expires_at INTEGER NOT NULL,
  used_at INTEGER
) STRICT;
CREATE INDEX p_oauth_code_expiry ON p_oauth_code(expires_at);

CREATE TABLE p_oauth_access (
  token_hash TEXT PRIMARY KEY,
  grant_id TEXT NOT NULL REFERENCES p_oauth_grant(id),
  expires_at INTEGER NOT NULL,
  revoked_at INTEGER
) STRICT;
CREATE INDEX p_oauth_access_grant ON p_oauth_access(grant_id, revoked_at, expires_at);

CREATE TABLE p_oauth_refresh (
  token_hash TEXT PRIMARY KEY,
  grant_id TEXT NOT NULL REFERENCES p_oauth_grant(id),
  expires_at INTEGER NOT NULL,
  revoked_at INTEGER,
  replaced_by TEXT
) STRICT;
CREATE INDEX p_oauth_refresh_grant ON p_oauth_refresh(grant_id, revoked_at, expires_at);

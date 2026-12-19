CREATE TABLE p_inbox_message (
  id          TEXT PRIMARY KEY,
  to_ref      TEXT NOT NULL,
  from_ref    TEXT NOT NULL,
  thread_ref  TEXT,
  kind        TEXT NOT NULL CHECK (kind IN ('message','approval_card','notice','decision_request')),
  body        TEXT NOT NULL CHECK (json_valid(body)),
  created_at  INTEGER NOT NULL
) STRICT;

CREATE TABLE p_inbox_receipt (
  message      TEXT NOT NULL REFERENCES p_inbox_message(id),
  recipient    TEXT NOT NULL,
  delivered_at INTEGER,
  read_at      INTEGER,
  processed_at INTEGER,
  PRIMARY KEY (message, recipient)
) STRICT;

CREATE INDEX p_inbox_receipt_list_idx ON p_inbox_receipt(recipient, processed_at, message DESC);

-- +goose Up
ALTER TABLE res_snapshot ADD COLUMN source_revision TEXT;

-- +goose StatementBegin
CREATE TRIGGER snapshot_source_revision_immutable
BEFORE UPDATE OF source_revision ON res_snapshot
WHEN OLD.source_revision IS NOT NULL AND NEW.source_revision IS NOT OLD.source_revision
BEGIN
  SELECT RAISE(ABORT, 'snapshot source revision is immutable');
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER snapshot_source_revision_immutable;
ALTER TABLE res_snapshot DROP COLUMN source_revision;

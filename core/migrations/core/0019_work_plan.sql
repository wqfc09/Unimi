-- +goose Up
-- 完整计划仅供执行器续跑，避免混入通用任务查询。
CREATE TABLE work_plan (
  work TEXT PRIMARY KEY REFERENCES work(id) ON DELETE CASCADE,
  plan TEXT NOT NULL CHECK (json_valid(plan)),
  recovered INTEGER NOT NULL DEFAULT 0 CHECK (recovered IN (0,1))
) STRICT;

CREATE TABLE work_stream (
  work TEXT PRIMARY KEY REFERENCES work(id) ON DELETE CASCADE,
  output BLOB NOT NULL
) STRICT;

-- +goose StatementBegin
CREATE TRIGGER work_plan_cleanup
AFTER UPDATE OF state ON work
WHEN NEW.state IN ('cancel_requested','cancelled','succeeded','failed')
BEGIN
  DELETE FROM work_plan WHERE work = NEW.id;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER work_plan_cleanup;
DROP TABLE work_stream;
DROP TABLE work_plan;

-- +goose Up
-- 同一 Replica 只能形成一个逻辑候选；NULL 保留给兼容 checkout 候选。
CREATE UNIQUE INDEX candidate_replica_unique
  ON res_candidate(replica_id)
  WHERE replica_id IS NOT NULL;

-- +goose Down
DROP INDEX candidate_replica_unique;

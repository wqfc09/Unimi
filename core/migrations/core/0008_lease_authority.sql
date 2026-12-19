-- +goose Up
-- 租约是最小的权利事实；签发者与上级操作用于追溯授权链。
ALTER TABLE work_lease ADD COLUMN issuer TEXT;
ALTER TABLE work_lease ADD COLUMN parent TEXT;

-- +goose Down
-- SQLite 不支持安全地删除列；Core 迁移只向前推进。

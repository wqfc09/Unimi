-- +goose Up
-- NULL 表示历史配置沿用入口默认插件；[] 明确禁用全部插件。
ALTER TABLE store_config_revision ADD COLUMN plugins_enabled_json TEXT;
ALTER TABLE store_config_revision ADD COLUMN roles_json TEXT NOT NULL DEFAULT '{}';

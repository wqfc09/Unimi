-- +goose Up
ALTER TABLE store_config_revision ADD COLUMN plugin_parameters_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(plugin_parameters_json));

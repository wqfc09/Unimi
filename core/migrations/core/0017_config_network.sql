-- +goose Up
ALTER TABLE store_config_revision ADD COLUMN network_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(network_json));

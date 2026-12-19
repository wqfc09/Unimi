-- +goose Up
-- C-T6 keeps the original candidate columns readable while recording the
-- checkout binding and private payload metadata needed for plain workspaces.
ALTER TABLE res_candidate ADD COLUMN checkout_id TEXT;
ALTER TABLE res_candidate ADD COLUMN base_resource_version TEXT;
ALTER TABLE res_candidate ADD COLUMN provenance TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(provenance));
ALTER TABLE res_candidate ADD COLUMN payload_artifact TEXT;
ALTER TABLE res_candidate ADD COLUMN reject_note TEXT;
CREATE UNIQUE INDEX candidate_checkout ON res_candidate(checkout_id) WHERE checkout_id IS NOT NULL;

-- +goose Down
DROP INDEX candidate_checkout;

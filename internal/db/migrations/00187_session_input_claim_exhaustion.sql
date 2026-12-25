-- +goose Up
ALTER TABLE session_events ADD COLUMN IF NOT EXISTS claim_exhausted boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE session_events DROP COLUMN claim_exhausted;

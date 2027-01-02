-- +goose Up
ALTER TABLE code_sessions
    ADD COLUMN IF NOT EXISTS worker_claim_is_recovery boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE code_sessions
    DROP COLUMN IF EXISTS worker_claim_is_recovery;

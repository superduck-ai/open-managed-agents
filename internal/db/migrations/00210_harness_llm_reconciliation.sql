-- +goose Up
ALTER TABLE harness_llm_attempts
    ADD COLUMN charge_uuid uuid,
    ADD COLUMN review_at timestamptz;
CREATE INDEX harness_llm_review_due ON harness_llm_attempts(created_at,uuid)
    WHERE pricing <> 'confirmed' AND review_at IS NULL;

CREATE TABLE harness_llm_charges (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    uuid uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    external_id text NOT NULL DEFAULT ('llmc_' || gen_random_uuid()) UNIQUE,
    organization_uuid uuid NOT NULL,
    workspace_uuid uuid NOT NULL,
    provider_account text NOT NULL CHECK (length(provider_account) BETWEEN 1 AND 256),
    charge_key text NOT NULL CHECK (length(charge_key) BETWEEN 1 AND 256),
    owner_uuid uuid,
    revision bigint NOT NULL DEFAULT 0,
    cents bigint NOT NULL DEFAULT 0 CHECK (cents >= 0),
    UNIQUE (organization_uuid, workspace_uuid, provider_account, charge_key)
);
CREATE TABLE harness_llm_receipts (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    uuid uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    external_id text NOT NULL DEFAULT ('llmr_' || gen_random_uuid()) UNIQUE,
    charge_uuid uuid NOT NULL,
    attempt_uuid uuid NOT NULL,
    revision bigint NOT NULL CHECK (revision > 0),
    cents bigint NOT NULL CHECK (cents >= 0),
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','applied','conflict')),
    created_at timestamptz NOT NULL DEFAULT now(),
    processed_at timestamptz,
    UNIQUE (charge_uuid,attempt_uuid,revision,cents)
);
CREATE INDEX harness_llm_receipts_pending ON harness_llm_receipts(created_at,uuid) WHERE status='pending';

-- +goose Down
DROP TABLE harness_llm_receipts;
DROP TABLE harness_llm_charges;
ALTER TABLE harness_llm_attempts DROP COLUMN charge_uuid, DROP COLUMN review_at;

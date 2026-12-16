-- +goose Up
CREATE TABLE harness_llm_attempts (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    uuid uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    external_id text NOT NULL DEFAULT ('llma_' || gen_random_uuid()) UNIQUE,
    organization_uuid uuid NOT NULL,
    workspace_uuid uuid NOT NULL,
    session_uuid uuid NOT NULL,
    thread_uuid uuid NOT NULL,
    turn_uuid uuid NOT NULL,
    worker_epoch bigint NOT NULL,
    operation_uuid uuid NOT NULL,
    start_event_id text NOT NULL,
    model text NOT NULL,
    state text NOT NULL DEFAULT 'armed' CHECK (state IN ('armed','unknown','returned')),
    pricing text NOT NULL DEFAULT 'unresolved' CHECK (pricing IN ('unresolved','estimated','confirmed')),
    cost_usd numeric CHECK (cost_usd >= 0 AND cost_usd < 'Infinity'::numeric),
    input_tokens bigint CHECK (input_tokens >= 0),
    output_tokens bigint CHECK (output_tokens >= 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    observed_at timestamptz,
    CHECK ((pricing = 'unresolved') = (cost_usd IS NULL)),
    CHECK ((state = 'armed') = (observed_at IS NULL)),
    CHECK (state <> 'armed' OR pricing = 'unresolved')
);
CREATE INDEX harness_llm_operation_idx ON harness_llm_attempts(workspace_uuid, operation_uuid, created_at);
CREATE INDEX harness_llm_pending_idx ON harness_llm_attempts(created_at, uuid) WHERE pricing <> 'confirmed';

CREATE TABLE harness_llm_shadow_totals (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    uuid uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    external_id text NOT NULL DEFAULT ('llmt_' || gen_random_uuid()) UNIQUE,
    organization_uuid uuid NOT NULL,
    workspace_uuid uuid NOT NULL,
    session_uuid uuid NOT NULL,
    cost_usd numeric NOT NULL DEFAULT 0 CHECK (cost_usd >= 0),
    pending bigint NOT NULL DEFAULT 0 CHECK (pending >= 0),
    estimated bigint NOT NULL DEFAULT 0 CHECK (estimated >= 0),
    UNIQUE (organization_uuid, workspace_uuid, session_uuid)
);

-- +goose Down
DROP TABLE harness_llm_shadow_totals;
DROP TABLE harness_llm_attempts;

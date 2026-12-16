-- +goose Up
ALTER TABLE harness_llm_attempts ADD COLUMN price_snapshot jsonb,
    ADD COLUMN token_usage jsonb,
    ADD COLUMN token_state text CHECK (token_state IN ('started','unknown','partial','settled'));
CREATE TABLE harness_token_totals (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    uuid uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    external_id text NOT NULL DEFAULT ('tok_' || gen_random_uuid()) UNIQUE,
    organization_uuid uuid NOT NULL,
    workspace_uuid uuid NOT NULL,
    session_uuid uuid NOT NULL,
    cost_usd numeric NOT NULL DEFAULT 0 CHECK (cost_usd >= 0),
    pending bigint NOT NULL DEFAULT 0 CHECK (pending >= 0),
    estimated bigint NOT NULL DEFAULT 0 CHECK (estimated >= 0),
    UNIQUE(organization_uuid,workspace_uuid,session_uuid)
);
CREATE TABLE session_cost_rollups (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    uuid uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    external_id text NOT NULL DEFAULT ('cost_' || gen_random_uuid()) UNIQUE,
    workspace_uuid uuid NOT NULL,
    session_uuid uuid NOT NULL,
    model_base text,
    tool_base text,
    model_delta numeric NOT NULL DEFAULT 0,
    UNIQUE(workspace_uuid,session_uuid)
);
-- +goose StatementBegin
CREATE FUNCTION maintain_session_cost_rollup() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    amount text;
BEGIN
    IF TG_OP <> 'INSERT' AND OLD.event_type IN ('span.model_request_end','agent.tool_use','agent.tool_result') THEN
        UPDATE session_cost_rollups SET
            model_base=CASE WHEN OLD.event_type='span.model_request_end' THEN NULL ELSE model_base END,
            tool_base=CASE WHEN OLD.event_type='span.model_request_end' THEN tool_base ELSE NULL END
        WHERE workspace_uuid=OLD.workspace_uuid AND session_uuid=OLD.session_uuid;
    END IF;
    IF TG_OP='DELETE' OR NEW.deleted_at IS NOT NULL THEN RETURN NULL; END IF;
    IF NEW.event_type='span.model_request_end' THEN
        amount := NEW.payload->'billing'->>'list_cost';
        IF TG_OP='INSERT' AND amount ~ '^[0-9]{1,32}[.][0-9]{6}$'
            AND NEW.payload->'billing'->>'currency'='USD'
            AND NEW.payload->'billing'->>'list_cost_micro_cents' IS NULL
            AND NEW.payload->'_provider_cost'->>'usd_cents' IS NULL THEN
            UPDATE session_cost_rollups SET model_delta=model_delta+amount::numeric
            WHERE workspace_uuid=NEW.workspace_uuid AND session_uuid=NEW.session_uuid AND model_base IS NOT NULL;
        ELSE
            UPDATE session_cost_rollups SET model_base=NULL
            WHERE workspace_uuid=NEW.workspace_uuid AND session_uuid=NEW.session_uuid;
        END IF;
    ELSIF NEW.event_type IN ('agent.tool_use','agent.tool_result') THEN
        UPDATE session_cost_rollups SET tool_base=NULL
        WHERE workspace_uuid=NEW.workspace_uuid AND session_uuid=NEW.session_uuid;
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER session_cost_rollup_change AFTER INSERT OR DELETE OR UPDATE OF
    payload,deleted_at,session_uuid,workspace_uuid,event_type,tool_use_id,payload_blob_uuid,external_id,session_external_id
    ON session_events FOR EACH ROW EXECUTE FUNCTION maintain_session_cost_rollup();

-- +goose Down
DROP TRIGGER session_cost_rollup_change ON session_events;
DROP FUNCTION maintain_session_cost_rollup();
DROP TABLE session_cost_rollups;
DROP TABLE harness_token_totals;
ALTER TABLE harness_llm_attempts DROP COLUMN price_snapshot, DROP COLUMN token_usage, DROP COLUMN token_state;

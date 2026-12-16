-- +goose Up
ALTER TABLE session_cost_rollups
    ADD COLUMN web_search_requests bigint,
    ADD COLUMN input_tokens bigint,
    ADD COLUMN output_tokens bigint,
    ADD COLUMN cache_read_input_tokens bigint,
    ADD COLUMN cache_creation_input_tokens bigint,
    ADD COLUMN cache_write_5m_tokens bigint,
    ADD COLUMN cache_write_1h_tokens bigint,
    ADD COLUMN list_cost_micro_cents bigint,
    ADD COLUMN model_request_ms bigint;

CREATE INDEX session_model_start_refs ON session_events(workspace_uuid, session_uuid, (payload->>'model_request_start_id'))
    WHERE event_type='span.model_request_end' AND deleted_at IS NULL;

CREATE FUNCTION oma_usage_count(v text) RETURNS bigint LANGUAGE SQL IMMUTABLE AS
    'SELECT CASE WHEN v ~ ''^[0-9]+$'' THEN v::bigint ELSE 0 END';

-- +goose StatementBegin
CREATE FUNCTION maintain_session_usage_rollup() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    u jsonb;
    elapsed bigint;
    cents bigint;
BEGIN
    IF TG_OP <> 'INSERT' THEN
        UPDATE session_cost_rollups SET input_tokens=NULL
        WHERE workspace_uuid=OLD.workspace_uuid AND session_uuid=OLD.session_uuid AND input_tokens IS NOT NULL;
    END IF;
    IF TG_OP='DELETE' OR NEW.deleted_at IS NOT NULL THEN RETURN NULL; END IF;
    IF NOT EXISTS (SELECT FROM session_cost_rollups WHERE workspace_uuid=NEW.workspace_uuid
        AND session_uuid=NEW.session_uuid AND input_tokens IS NOT NULL) THEN RETURN NULL; END IF;
    IF TG_OP='UPDATE' OR EXISTS (
        SELECT FROM session_events WHERE workspace_uuid=NEW.workspace_uuid AND session_uuid=NEW.session_uuid
        AND event_type='span.model_request_end' AND deleted_at IS NULL
        AND payload->>'model_request_start_id'=NEW.external_id
    ) THEN
        UPDATE session_cost_rollups SET input_tokens=NULL
        WHERE workspace_uuid=NEW.workspace_uuid AND session_uuid=NEW.session_uuid;
    ELSIF NEW.event_type='span.model_request_end' THEN
        u := COALESCE(NEW.payload->'model_usage',NEW.payload->'usage');
        cents := CASE WHEN NEW.payload->'billing'->>'list_cost_micro_cents' ~ '^[0-9]+$'
            THEN (NEW.payload->'billing'->>'list_cost_micro_cents')::bigint
            ELSE oma_usage_count(NEW.payload->'billing'->>'list_cost') * 1000000 END;
        SELECT GREATEST(ROUND(EXTRACT(EPOCH FROM (NEW.created_at - created_at))*1000)::bigint,0)
        INTO elapsed FROM session_events WHERE workspace_uuid=NEW.workspace_uuid
            AND session_external_id=NEW.session_external_id AND external_id=NEW.payload->>'model_request_start_id'
            AND deleted_at IS NULL;
        UPDATE session_cost_rollups SET
            input_tokens=input_tokens+oma_usage_count(u->>'input_tokens'),
            output_tokens=output_tokens+oma_usage_count(u->>'output_tokens'),
            cache_read_input_tokens=cache_read_input_tokens+oma_usage_count(u->>'cache_read_input_tokens'),
            cache_creation_input_tokens=cache_creation_input_tokens+oma_usage_count(u->>'cache_creation_input_tokens'),
            cache_write_5m_tokens=cache_write_5m_tokens+oma_usage_count(u->'cache_creation'->>'ephemeral_5m_input_tokens'),
            cache_write_1h_tokens=cache_write_1h_tokens+oma_usage_count(u->'cache_creation'->>'ephemeral_1h_input_tokens'),
            list_cost_micro_cents=list_cost_micro_cents+cents,
            model_request_ms=model_request_ms+COALESCE(elapsed,0)
        WHERE workspace_uuid=NEW.workspace_uuid AND session_uuid=NEW.session_uuid AND input_tokens IS NOT NULL;
    END IF;
    RETURN NULL;
EXCEPTION WHEN numeric_value_out_of_range THEN
    UPDATE session_cost_rollups SET input_tokens=NULL
    WHERE workspace_uuid=NEW.workspace_uuid AND session_uuid=NEW.session_uuid;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER session_usage_rollup_change AFTER INSERT OR DELETE OR UPDATE OF
    payload,deleted_at,session_uuid,workspace_uuid,event_type,created_at,external_id,session_external_id
    ON session_events FOR EACH ROW EXECUTE FUNCTION maintain_session_usage_rollup();

-- +goose Down
DROP TRIGGER session_usage_rollup_change ON session_events;
DROP FUNCTION maintain_session_usage_rollup();
DROP FUNCTION oma_usage_count(text);
DROP INDEX session_model_start_refs;
ALTER TABLE session_cost_rollups DROP COLUMN web_search_requests, DROP COLUMN input_tokens,
    DROP COLUMN output_tokens, DROP COLUMN cache_read_input_tokens, DROP COLUMN cache_creation_input_tokens,
    DROP COLUMN cache_write_5m_tokens, DROP COLUMN cache_write_1h_tokens, DROP COLUMN list_cost_micro_cents,
    DROP COLUMN model_request_ms;

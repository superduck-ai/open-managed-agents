-- +goose Up
-- +goose StatementBegin
CREATE FUNCTION maintain_model_end_rollup() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    amount text := NEW.payload->'billing'->>'list_cost';
    delta numeric;
    u jsonb;
    elapsed bigint;
    cents bigint;
BEGIN
    IF amount ~ '^[0-9]{1,32}[.][0-9]{6}$'
        AND NEW.payload->'billing'->>'currency'='USD'
        AND NEW.payload->'billing'->>'list_cost_micro_cents' IS NULL
        AND NEW.payload->'_provider_cost'->>'usd_cents' IS NULL THEN
        delta := amount::numeric;
    END IF;
    IF EXISTS (SELECT FROM session_cost_rollups WHERE workspace_uuid=NEW.workspace_uuid
        AND session_uuid=NEW.session_uuid AND input_tokens IS NOT NULL)
        AND NOT EXISTS (SELECT FROM session_events WHERE workspace_uuid=NEW.workspace_uuid
            AND session_uuid=NEW.session_uuid AND event_type='span.model_request_end'
            AND deleted_at IS NULL AND payload->>'model_request_start_id'=NEW.external_id) THEN
        u := COALESCE(NEW.payload->'model_usage',NEW.payload->'usage');
        cents := CASE WHEN NEW.payload->'billing'->>'list_cost_micro_cents' ~ '^[0-9]+$'
            THEN (NEW.payload->'billing'->>'list_cost_micro_cents')::bigint
            ELSE oma_usage_count(amount) * 1000000 END;
        SELECT GREATEST(ROUND(EXTRACT(EPOCH FROM (NEW.created_at - created_at))*1000)::bigint,0)
        INTO elapsed FROM session_events WHERE workspace_uuid=NEW.workspace_uuid
            AND session_external_id=NEW.session_external_id AND external_id=NEW.payload->>'model_request_start_id'
            AND deleted_at IS NULL;
        UPDATE session_cost_rollups SET
            model_base=CASE WHEN delta IS NOT NULL THEN model_base END,
            model_delta=model_delta+COALESCE(delta,0),
            input_tokens=input_tokens+oma_usage_count(u->>'input_tokens'),
            output_tokens=output_tokens+oma_usage_count(u->>'output_tokens'),
            cache_read_input_tokens=cache_read_input_tokens+oma_usage_count(u->>'cache_read_input_tokens'),
            cache_creation_input_tokens=cache_creation_input_tokens+oma_usage_count(u->>'cache_creation_input_tokens'),
            cache_write_5m_tokens=cache_write_5m_tokens+oma_usage_count(u->'cache_creation'->>'ephemeral_5m_input_tokens'),
            cache_write_1h_tokens=cache_write_1h_tokens+oma_usage_count(u->'cache_creation'->>'ephemeral_1h_input_tokens'),
            list_cost_micro_cents=list_cost_micro_cents+cents,
            model_request_ms=model_request_ms+COALESCE(elapsed,0)
        WHERE workspace_uuid=NEW.workspace_uuid AND session_uuid=NEW.session_uuid AND input_tokens IS NOT NULL;
        IF FOUND THEN RETURN NULL; END IF;
    END IF;
    UPDATE session_cost_rollups SET
        model_base=CASE WHEN delta IS NOT NULL THEN model_base END,
        model_delta=model_delta+COALESCE(delta,0), input_tokens=NULL
    WHERE workspace_uuid=NEW.workspace_uuid AND session_uuid=NEW.session_uuid
        AND (model_base IS NOT NULL OR input_tokens IS NOT NULL);
    RETURN NULL;
EXCEPTION WHEN numeric_value_out_of_range THEN
    UPDATE session_cost_rollups SET model_base=NULL,input_tokens=NULL
    WHERE workspace_uuid=NEW.workspace_uuid AND session_uuid=NEW.session_uuid;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

DROP TRIGGER session_cost_rollup_change ON session_events;
DROP TRIGGER session_usage_rollup_change ON session_events;
CREATE TRIGGER session_cost_rollup_change AFTER DELETE OR UPDATE OF
    payload,deleted_at,session_uuid,workspace_uuid,event_type,tool_use_id,payload_blob_uuid,external_id,session_external_id
    ON session_events FOR EACH ROW EXECUTE FUNCTION maintain_session_cost_rollup();
CREATE TRIGGER session_usage_rollup_change AFTER DELETE OR UPDATE OF
    payload,deleted_at,session_uuid,workspace_uuid,event_type,created_at,external_id,session_external_id
    ON session_events FOR EACH ROW EXECUTE FUNCTION maintain_session_usage_rollup();
CREATE TRIGGER session_cost_rollup_insert AFTER INSERT ON session_events FOR EACH ROW
    WHEN (NEW.event_type IN ('agent.tool_use','agent.tool_result'))
    EXECUTE FUNCTION maintain_session_cost_rollup();
CREATE TRIGGER session_usage_rollup_insert AFTER INSERT ON session_events FOR EACH ROW
    WHEN (NEW.event_type IS DISTINCT FROM 'span.model_request_end')
    EXECUTE FUNCTION maintain_session_usage_rollup();
CREATE TRIGGER session_model_end_rollup AFTER INSERT ON session_events FOR EACH ROW
    WHEN (NEW.event_type='span.model_request_end' AND NEW.deleted_at IS NULL)
    EXECUTE FUNCTION maintain_model_end_rollup();

-- +goose Down
DROP TRIGGER session_model_end_rollup ON session_events;
DROP TRIGGER session_cost_rollup_insert ON session_events;
DROP TRIGGER session_usage_rollup_insert ON session_events;
DROP TRIGGER session_cost_rollup_change ON session_events;
DROP TRIGGER session_usage_rollup_change ON session_events;
DROP FUNCTION maintain_model_end_rollup();
CREATE TRIGGER session_cost_rollup_change AFTER INSERT OR DELETE OR UPDATE OF
    payload,deleted_at,session_uuid,workspace_uuid,event_type,tool_use_id,payload_blob_uuid,external_id,session_external_id
    ON session_events FOR EACH ROW EXECUTE FUNCTION maintain_session_cost_rollup();
CREATE TRIGGER session_usage_rollup_change AFTER INSERT OR DELETE OR UPDATE OF
    payload,deleted_at,session_uuid,workspace_uuid,event_type,created_at,external_id,session_external_id
    ON session_events FOR EACH ROW EXECUTE FUNCTION maintain_session_usage_rollup();

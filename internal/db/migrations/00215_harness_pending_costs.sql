-- +goose Up
CREATE TABLE harness_pending_costs (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    uuid uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    external_id text NOT NULL DEFAULT ('due_' || gen_random_uuid()) UNIQUE,
    workspace_uuid uuid NOT NULL,
    session_uuid uuid NOT NULL,
    attempts bigint NOT NULL CHECK (attempts >= 0),
    unpriced bigint NOT NULL CHECK (unpriced BETWEEN 0 AND attempts),
    amount numeric NOT NULL CHECK (amount >= 0 AND (attempts > unpriced OR amount = 0)),
    UNIQUE(workspace_uuid, session_uuid)
);

-- +goose StatementBegin
CREATE FUNCTION maintain_harness_pending_costs() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    was_due boolean := TG_OP <> 'INSERT' AND OLD.settlement_due IS NOT NULL;
    now_due boolean := TG_OP <> 'DELETE' AND NEW.settlement_due IS NOT NULL;
BEGIN
    IF was_due AND now_due AND (OLD.workspace_uuid, OLD.session_uuid) = (NEW.workspace_uuid, NEW.session_uuid) THEN
        IF OLD.cost_usd IS DISTINCT FROM NEW.cost_usd THEN
            UPDATE harness_pending_costs SET
                unpriced = unpriced - (OLD.cost_usd IS NULL)::int + (NEW.cost_usd IS NULL)::int,
                amount = amount - coalesce(OLD.cost_usd,0) + coalesce(NEW.cost_usd,0)
            WHERE workspace_uuid=OLD.workspace_uuid AND session_uuid=OLD.session_uuid;
            IF NOT FOUND THEN RAISE EXCEPTION 'missing pending cost'; END IF;
        END IF;
        RETURN NULL;
    END IF;
    IF was_due THEN
        UPDATE harness_pending_costs SET attempts=attempts-1,
            unpriced=unpriced-(OLD.cost_usd IS NULL)::int, amount=amount-coalesce(OLD.cost_usd,0)
        WHERE workspace_uuid=OLD.workspace_uuid AND session_uuid=OLD.session_uuid;
        IF NOT FOUND THEN RAISE EXCEPTION 'missing pending cost'; END IF;
    END IF;
    IF now_due THEN
        UPDATE harness_pending_costs SET attempts=attempts+1,
            unpriced=unpriced+(NEW.cost_usd IS NULL)::int, amount=amount+coalesce(NEW.cost_usd,0)
        WHERE workspace_uuid=NEW.workspace_uuid AND session_uuid=NEW.session_uuid;
        IF FOUND THEN RETURN NULL; END IF;
        INSERT INTO harness_pending_costs AS p (workspace_uuid,session_uuid,attempts,unpriced,amount)
        VALUES (NEW.workspace_uuid,NEW.session_uuid,1,(NEW.cost_usd IS NULL)::int,coalesce(NEW.cost_usd,0))
        ON CONFLICT (workspace_uuid,session_uuid) DO UPDATE SET
            attempts=p.attempts+1, unpriced=p.unpriced+excluded.unpriced, amount=p.amount+excluded.amount;
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER harness_pending_cost_change AFTER INSERT OR UPDATE OR DELETE ON harness_llm_attempts
FOR EACH ROW EXECUTE FUNCTION maintain_harness_pending_costs();

INSERT INTO harness_pending_costs(workspace_uuid,session_uuid,attempts,unpriced,amount)
SELECT workspace_uuid,session_uuid,count(*),count(*)-count(cost_usd),coalesce(sum(cost_usd),0)
FROM harness_llm_attempts WHERE settlement_due IS NOT NULL GROUP BY workspace_uuid,session_uuid;

-- +goose Down
DROP TRIGGER harness_pending_cost_change ON harness_llm_attempts;
DROP FUNCTION maintain_harness_pending_costs();
DROP TABLE harness_pending_costs;

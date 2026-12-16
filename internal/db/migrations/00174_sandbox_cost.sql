-- +goose Up
CREATE TABLE sandbox_cost_daily (
	id bigint GENERATED ALWAYS AS IDENTITY,
	uuid uuid NOT NULL DEFAULT gen_random_uuid(),
	organization_uuid uuid NOT NULL,
	workspace_uuid uuid NOT NULL,
	session_uuid uuid NOT NULL,
	usage_date date NOT NULL,
	currency text NOT NULL,
	amount numeric(20, 6) NOT NULL,
	provisional boolean NOT NULL,
	synced_at timestamptz NOT NULL,
	CONSTRAINT sandbox_cost_daily_id_pk PRIMARY KEY (id),
	CONSTRAINT sandbox_cost_daily_uuid_key UNIQUE (uuid),
	CONSTRAINT sandbox_cost_daily_session_day_key UNIQUE (session_uuid, usage_date, currency)
);

CREATE INDEX sandbox_cost_daily_org_date_idx ON sandbox_cost_daily (organization_uuid, usage_date);
CREATE INDEX sandbox_cost_daily_workspace_date_idx ON sandbox_cost_daily (workspace_uuid, usage_date);
CREATE INDEX sandbox_cost_daily_date_idx ON sandbox_cost_daily (usage_date);

CREATE TABLE sandbox_cost_sync_state (
	id bigint GENERATED ALWAYS AS IDENTITY,
	uuid uuid NOT NULL DEFAULT gen_random_uuid(),
	name text NOT NULL,
	enabled_since timestamptz NOT NULL,
	last_synced_at timestamptz,
	last_as_of timestamptz,
	CONSTRAINT sandbox_cost_sync_state_id_pk PRIMARY KEY (id),
	CONSTRAINT sandbox_cost_sync_state_uuid_key UNIQUE (uuid),
	CONSTRAINT sandbox_cost_sync_state_name_key UNIQUE (name)
);

ALTER TABLE environment_sandboxes
	ADD COLUMN cost_amount numeric(20, 6),
	ADD COLUMN cost_currency text,
	ADD COLUMN cost_as_of timestamptz,
	ADD COLUMN cost_stable_after timestamptz;

-- +goose Down
ALTER TABLE environment_sandboxes
	DROP COLUMN cost_stable_after,
	DROP COLUMN cost_as_of,
	DROP COLUMN cost_currency,
	DROP COLUMN cost_amount;
DROP TABLE sandbox_cost_sync_state;
DROP TABLE sandbox_cost_daily;

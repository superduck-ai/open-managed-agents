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
	CONSTRAINT sandbox_cost_daily_id_pk PRIMARY KEY (id),
	CONSTRAINT sandbox_cost_daily_uuid_key UNIQUE (uuid),
	CONSTRAINT sandbox_cost_daily_session_day_key UNIQUE (session_uuid, usage_date, currency)
);

CREATE INDEX sandbox_cost_daily_org_date_idx ON sandbox_cost_daily (organization_uuid, usage_date);
CREATE INDEX sandbox_cost_daily_date_idx ON sandbox_cost_daily (usage_date);

CREATE TABLE sandbox_cost_sync_state (
	id bigint GENERATED ALWAYS AS IDENTITY,
	uuid uuid NOT NULL DEFAULT gen_random_uuid(),
	name text NOT NULL,
	last_as_of timestamptz,
	last_full_sync_at timestamptz,
	CONSTRAINT sandbox_cost_sync_state_id_pk PRIMARY KEY (id),
	CONSTRAINT sandbox_cost_sync_state_uuid_key UNIQUE (uuid),
	CONSTRAINT sandbox_cost_sync_state_name_key UNIQUE (name)
);

INSERT INTO sandbox_cost_sync_state (name) VALUES ('daily');

-- +goose Down
DROP TABLE sandbox_cost_sync_state;
DROP TABLE sandbox_cost_daily;

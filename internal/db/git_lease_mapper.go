package db

import "context"

//go:generate go tool sqlmapgen -dir $PWD -mapper GitLeaseMapper -sql ./git_lease_mapper.xml -out ./git_lease_mapper.sqlmap.gen.go -dialect postgres

type gitLeaseScopeRow struct {
	EnvironmentExternalID string `db:"environment_external_id"`
	EnvironmentConfig     []byte `db:"environment_config"`
	AgentSnapshot         []byte `db:"agent_snapshot"`
}

type GitLeaseMapper interface {
	FindScope(ctx context.Context, organizationUUID, workspaceUUID, sessionExternalID, sandboxUUID string) (gitLeaseScopeRow, bool, error)
}

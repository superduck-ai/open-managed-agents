package db

import (
	"bytes"
	"context"
	"encoding/json"
)

type GitLeaseScope struct {
	EnvironmentExternalID string
	EnvironmentConfig     json.RawMessage
	AgentSnapshot         json.RawMessage
}

func (d *DB) GetGitLeaseScope(ctx context.Context, organizationUUID, workspaceUUID, sessionExternalID, sandboxUUID string) (GitLeaseScope, error) {
	row, found, err := NewGitLeaseMapper(d.mapperDB).FindScope(ctx, organizationUUID, workspaceUUID, sessionExternalID, sandboxUUID)
	if err != nil {
		return GitLeaseScope{}, err
	}
	if !found {
		return GitLeaseScope{}, ErrNotFound
	}
	return GitLeaseScope{
		EnvironmentExternalID: row.EnvironmentExternalID,
		EnvironmentConfig:     bytes.Clone(row.EnvironmentConfig),
		AgentSnapshot:         bytes.Clone(row.AgentSnapshot),
	}, nil
}

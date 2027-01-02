package db

import "context"

//go:generate go tool sqlmapgen -dir $PWD -mapper ChannelCredentialMapper -sql ./channel_credentials_mapper.xml -out ./channel_credentials_mapper.sqlmap.gen.go -dialect postgres

type channelCredentialRow struct {
	ExternalID      string `db:"external_id"`
	Envelope        string `db:"envelope"`
	Status          string `db:"status"`
	RuntimeUserUUID string `db:"runtime_user_uuid"`
}

type workspaceChannelCredentialRow struct {
	WorkspaceDisplayID string `db:"workspace_display_id"`
	ExternalID         string `db:"external_id"`
	Envelope           string `db:"envelope"`
	Status             string `db:"status"`
	RuntimeUserUUID    string `db:"runtime_user_uuid"`
}

func (r workspaceChannelCredentialRow) credential() (channelCredentialRow, bool) {
	if r.ExternalID == "" {
		return channelCredentialRow{}, false
	}
	return channelCredentialRow{
		ExternalID:      r.ExternalID,
		Envelope:        r.Envelope,
		Status:          r.Status,
		RuntimeUserUUID: r.RuntimeUserUUID,
	}, true
}

type insertChannelCredentialParams struct {
	ExternalID       string
	OrganizationUUID string
	WorkspaceUUID    string
	APIKeyUUID       string
	Envelope         string
}

type ChannelCredentialMapper interface {
	FindWorkspaceCredential(ctx context.Context, organizationUUID, workspaceUUID string) (workspaceChannelCredentialRow, error)
	LockWorkspace(ctx context.Context, organizationUUID, workspaceUUID string) (string, error)
	Find(ctx context.Context, organizationUUID, workspaceUUID string) (channelCredentialRow, bool, error)
	Insert(ctx context.Context, params insertChannelCredentialParams) error
}

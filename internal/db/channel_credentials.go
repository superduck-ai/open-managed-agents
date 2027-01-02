package db

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/platform"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
	"github.com/superduck-ai/yourbatis"
)

func (d *DB) EnsureChannelWorkspaceCredential(ctx context.Context, input platform.CreateConsoleAPIKeyInput, cipher *secrets.Service) (string, error) {
	readMapper := NewChannelCredentialMapper(d.mapperDB)
	if _, err := readMapper.FindWorkspace(ctx, input.OrgUUID, input.WorkspaceUUID); err != nil {
		return "", mapNoRows(err)
	}
	row, found, err := readMapper.Find(ctx, input.OrgUUID, input.WorkspaceUUID)
	if err != nil {
		return "", err
	}
	if found {
		if row.Status != "active" {
			return "", ErrChannelCredentialInactive
		}
		if row.RuntimeUserUUID == "" {
			if input.RuntimeUserUUID == "" {
				return "", ErrChannelCredentialUserRequired
			}
			row, err = d.bindChannelCredentialRuntimeUser(ctx, input)
			if err != nil {
				return "", err
			}
		}
		return openChannelCredentialEnvelope(ctx, input, row, cipher)
	}
	if input.RuntimeUserUUID == "" {
		return "", ErrChannelCredentialUserRequired
	}
	externalID, keyUUID := consolePrefixedID("apikey", 18), uuid.NewV4().String()
	binding := channelCredentialBinding(input, externalID)
	rawKey := "sk-ant-api03-" + consoleRandomToken(32)
	envelope, err := cipher.Seal(ctx, binding, []byte(rawKey))
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return "", err
	}
	var existingRow *channelCredentialRow
	err = d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewChannelCredentialMapper(executor)
		displayID, err := mapper.LockWorkspace(ctx, input.OrgUUID, input.WorkspaceUUID)
		if err != nil {
			return mapNoRows(err)
		}
		existing, found, err := mapper.Find(ctx, input.OrgUUID, input.WorkspaceUUID)
		if err != nil {
			return err
		}
		if found {
			if err := ensureExistingChannelCredentialActiveAndBoundTx(ctx, executor, input, existing); err != nil {
				return err
			}
			existingRow = &existing
			return nil
		}
		input.Name, input.WorkspaceDisplayID = "飞书渠道专用", displayID
		if _, err := insertConsoleAPIKey(ctx, executor, input, externalID, keyUUID, rawKey); err != nil {
			return err
		}
		return mapper.Insert(ctx, insertChannelCredentialParams{ExternalID: externalID, OrganizationUUID: input.OrgUUID, WorkspaceUUID: input.WorkspaceUUID, APIKeyUUID: keyUUID, Envelope: string(encoded)})
	})
	if err != nil {
		return "", err
	}
	if existingRow != nil {
		return openChannelCredentialEnvelope(ctx, input, *existingRow, cipher)
	}
	return rawKey, nil
}

func (d *DB) bindChannelCredentialRuntimeUser(ctx context.Context, input platform.CreateConsoleAPIKeyInput) (channelCredentialRow, error) {
	var current channelCredentialRow
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewChannelCredentialMapper(executor)
		if _, err := mapper.LockWorkspace(ctx, input.OrgUUID, input.WorkspaceUUID); err != nil {
			return mapNoRows(err)
		}
		row, found, err := mapper.Find(ctx, input.OrgUUID, input.WorkspaceUUID)
		if err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		if err := ensureExistingChannelCredentialActiveAndBoundTx(ctx, executor, input, row); err != nil {
			return err
		}
		current = row
		return nil
	})
	return current, err
}

func ensureExistingChannelCredentialActiveAndBoundTx(ctx context.Context, executor yourbatis.Executor, input platform.CreateConsoleAPIKeyInput, row channelCredentialRow) error {
	if row.Status != "active" {
		return ErrChannelCredentialInactive
	}
	if row.RuntimeUserUUID != "" {
		return nil
	}
	if input.RuntimeUserUUID == "" {
		return ErrChannelCredentialUserRequired
	}
	rows, err := NewAdminAPIKeyMapper(executor).BindEmptyRuntimeUser(ctx, input.OrgUUID, input.WorkspaceUUID, row.ExternalID, input.RuntimeUserUUID)
	if err != nil {
		return err
	}
	if rows != 1 {
		return ErrNotFound
	}
	return nil
}

func channelCredentialBinding(input platform.CreateConsoleAPIKeyInput, credentialExternalID string) secrets.Binding {
	return secrets.Binding{
		OrganizationUUID:     input.OrgUUID,
		WorkspaceUUID:        input.WorkspaceUUID,
		VaultExternalID:      "channel-runtime",
		CredentialExternalID: credentialExternalID,
	}
}

func openChannelCredentialEnvelope(ctx context.Context, input platform.CreateConsoleAPIKeyInput, row channelCredentialRow, cipher *secrets.Service) (string, error) {
	var envelope secrets.Envelope
	if err := json.Unmarshal([]byte(row.Envelope), &envelope); err != nil {
		return "", fmt.Errorf("%w: %w", ErrChannelCredentialUnreadable, err)
	}
	plaintext, err := cipher.Open(ctx, channelCredentialBinding(input, row.ExternalID), envelope)
	defer clear(plaintext)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrChannelCredentialUnreadable, err)
	}
	return string(plaintext), nil
}

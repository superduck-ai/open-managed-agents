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
	for range 3 {
		wsRow, err := readMapper.FindWorkspaceCredential(ctx, input.OrgUUID, input.WorkspaceUUID)
		if err != nil {
			return "", mapNoRows(err)
		}
		if row, found := wsRow.credential(); found {
			plaintext, retry, err := d.openAndBindChannelCredential(ctx, input, row, cipher)
			if err != nil {
				return "", err
			}
			if !retry {
				return plaintext, nil
			}
			continue
		}
		if input.RuntimeUserUUID == "" {
			return "", ErrChannelCredentialUserRequired
		}
		rawKey, created, err := d.createChannelCredential(ctx, input, cipher)
		if err != nil {
			return "", err
		}
		if created {
			return rawKey, nil
		}
	}
	return "", ErrVersionConflict
}

func (d *DB) openAndBindChannelCredential(ctx context.Context, input platform.CreateConsoleAPIKeyInput, row channelCredentialRow, cipher *secrets.Service) (string, bool, error) {
	if row.Status != "active" {
		return "", false, ErrChannelCredentialInactive
	}
	if row.RuntimeUserUUID == "" && input.RuntimeUserUUID == "" {
		return "", false, ErrChannelCredentialUserRequired
	}
	plaintext, err := openChannelCredentialEnvelope(ctx, input, row, cipher)
	if err != nil {
		return "", false, err
	}
	if row.RuntimeUserUUID != "" {
		return plaintext, false, nil
	}
	recheck, err := d.bindChannelCredentialRuntimeUser(ctx, input, row)
	if err != nil {
		return "", false, err
	}
	if recheck {
		return "", true, nil
	}
	return plaintext, false, nil
}

func (d *DB) createChannelCredential(ctx context.Context, input platform.CreateConsoleAPIKeyInput, cipher *secrets.Service) (string, bool, error) {
	externalID, keyUUID := consolePrefixedID("apikey", 18), uuid.NewV4().String()
	rawKey := "sk-ant-api03-" + consoleRandomToken(32)
	envelope, err := cipher.Seal(ctx, channelCredentialBinding(input, externalID), []byte(rawKey))
	if err != nil {
		return "", false, err
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return "", false, err
	}
	created := false
	err = d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		displayID, _, found, err := lockWorkspaceChannelCredentialTx(ctx, executor, input.OrgUUID, input.WorkspaceUUID)
		if err != nil || found {
			return err
		}
		input.Name, input.WorkspaceDisplayID = "飞书渠道专用", displayID
		if _, err := insertConsoleAPIKey(ctx, executor, input, externalID, keyUUID, rawKey); err != nil {
			return err
		}
		if err := NewChannelCredentialMapper(executor).Insert(ctx, insertChannelCredentialParams{
			ExternalID:       externalID,
			OrganizationUUID: input.OrgUUID,
			WorkspaceUUID:    input.WorkspaceUUID,
			APIKeyUUID:       keyUUID,
			Envelope:         string(encoded),
		}); err != nil {
			return err
		}
		created = true
		return nil
	})
	if err != nil {
		return "", false, err
	}
	return rawKey, created, nil
}

func (d *DB) bindChannelCredentialRuntimeUser(ctx context.Context, input platform.CreateConsoleAPIKeyInput, expected channelCredentialRow) (bool, error) {
	recheck := false
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		_, current, found, err := lockWorkspaceChannelCredentialTx(ctx, executor, input.OrgUUID, input.WorkspaceUUID)
		if err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		if current.Status != "active" {
			return ErrChannelCredentialInactive
		}
		if current.ExternalID != expected.ExternalID || current.Envelope != expected.Envelope {
			recheck = true
			return nil
		}
		if current.RuntimeUserUUID != "" {
			return nil
		}
		rows, err := NewAdminAPIKeyMapper(executor).BindEmptyRuntimeUser(ctx, input.OrgUUID, input.WorkspaceUUID, current.ExternalID, input.RuntimeUserUUID)
		if err != nil {
			return err
		}
		if rows != 1 {
			return ErrNotFound
		}
		return nil
	})
	return recheck, err
}

func lockWorkspaceChannelCredentialTx(ctx context.Context, executor yourbatis.Executor, orgUUID, workspaceUUID string) (string, channelCredentialRow, bool, error) {
	mapper := NewChannelCredentialMapper(executor)
	displayID, err := mapper.LockWorkspace(ctx, orgUUID, workspaceUUID)
	if err != nil {
		return "", channelCredentialRow{}, false, mapNoRows(err)
	}
	row, found, err := mapper.Find(ctx, orgUUID, workspaceUUID)
	return displayID, row, found, err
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

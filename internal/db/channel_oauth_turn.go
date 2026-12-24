package db

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/superduck-ai/yourbatis"
)

const ChannelOAuthTurnHeader = "X-OMA-Channel-OAuth-Turn"

var ErrChannelOAuthTurnStale = errors.New("channel oauth turn origin is stale")

type ChannelOAuthTurnGuard struct {
	ChannelExternalID string `json:"channel_external_id"`
	ChannelUUID       string `json:"channel_uuid"`
	ChannelType       string `json:"channel_type"`
	AccountID         string `json:"account_id"`
	ScopeKey          string `json:"scope_key"`
	Provider          string `json:"provider"`
	OriginID          string `json:"origin_id"`
	OriginMessageID   string `json:"origin_message_id"`
	SessionID         string `json:"session_id"`
}

func channelAllowsOAuthTurn(raw, provider string) bool {
	var mounts struct {
		PersonalOAuthProviders []struct {
			Provider string `json:"provider"`
		} `json:"personal_oauth_providers"`
		PairingProvider string `json:"pairing_oauth_provider"`
	}
	if json.Unmarshal([]byte(raw), &mounts) != nil || provider == "" {
		return false
	}
	if len(mounts.PersonalOAuthProviders) == 0 {
		return mounts.PairingProvider == provider
	}
	for _, item := range mounts.PersonalOAuthProviders {
		if item.Provider == provider {
			return true
		}
	}
	return false
}

func validateChannelOAuthTurnTx(ctx context.Context, executor yourbatis.Executor, session Session, guard ChannelOAuthTurnGuard) error {
	if guard.SessionID != session.ExternalID || guard.ChannelExternalID == "" || guard.ChannelUUID == "" || guard.ScopeKey == "" || guard.Provider == "" {
		return ErrChannelOAuthTurnStale
	}
	scope := ChannelInputScope{
		OrganizationUUID: session.OrganizationUUID, WorkspaceUUID: session.WorkspaceUUID,
		ChannelUUID: guard.ChannelUUID, ChannelType: guard.ChannelType, AccountID: guard.AccountID,
	}
	inputs := NewChannelInputMapper(executor)
	if _, err := inputs.LockScope(ctx, scope.lockKey(guard.ScopeKey)); err != nil {
		return err
	}
	mapper := NewChannelRecordMapper(executor)
	channel, err := mapper.FindChannelByID(ctx, session.OrganizationUUID, session.WorkspaceUUID, guard.ChannelExternalID)
	if err != nil {
		if errors.Is(mapNoRows(err), ErrNotFound) {
			return ErrChannelOAuthTurnStale
		}
		return err
	}
	if channel.UUID != guard.ChannelUUID || channel.ChannelType != guard.ChannelType || channel.AppID != guard.AccountID ||
		!channel.Enabled || channel.EntryClosed || channel.Mode != "pairing" || channel.ExecutionMode == nil || *channel.ExecutionMode != "pairing" ||
		!channelAllowsOAuthTurn(channel.Mounts, guard.Provider) {
		return ErrChannelOAuthTurnStale
	}
	bound, err := mapper.FindChannelSession(ctx, guard.ChannelExternalID, guard.ScopeKey)
	if err != nil {
		if errors.Is(mapNoRows(err), ErrNotFound) {
			return ErrChannelOAuthTurnStale
		}
		return err
	}
	if bound != session.ExternalID {
		return ErrChannelOAuthTurnStale
	}
	origin, found, err := inputs.OAuthOrigin(ctx, scope, guard.ScopeKey, session.ExternalID)
	if err != nil {
		return err
	}
	if !found || origin.UUID != guard.OriginID || origin.MessageID != guard.OriginMessageID {
		return ErrChannelOAuthTurnStale
	}
	return nil
}

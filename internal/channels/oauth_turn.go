package channels

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"slices"

	"github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/networkpolicy"
)

const continueCLIMessage = "飞书个人授权已完成。请根据上一轮用户的原始要求，继续执行因等待授权而尚未执行的飞书 CLI 操作。不要重放整段脚本，不要重复已执行或结果不明的操作。"

func (s *Service) QueueOAuthTurn(ctx context.Context, code db.CodeSession, request codesessions.OAuthRequest) error {
	if !s.AllowsToolOAuth(ctx, code) {
		return errOAuthProviderNotAllowed
	}
	_, meta, err := s.toolOAuthSession(ctx, code)
	if err != nil {
		return err
	}
	record, err := s.store.GetChannelRecordByID(ctx, code.OrganizationUUID, code.WorkspaceUUID, meta.ChannelID)
	if err != nil {
		return err
	}
	if !allowTurnProvider(record, request.Provider) {
		return errOAuthProviderNotAllowed
	}
	if err := s.validateTurnProviderRequest(ctx, request); err != nil {
		return err
	}
	scope := channelInputScope(record)
	origin, err := s.store.ChannelOAuthOrigin(ctx, scope, meta.ScopeKey, code.SessionExternalID)
	if err != nil {
		return err
	}
	msg, err := newOAuthTurn(origin, meta, request)
	if err != nil {
		return err
	}
	if request.Reason == contracts.OAuthReauthorizationRequired {
		if request.FailedCredentialID != "" {
			msg.OAuthTurn.CredentialID = request.FailedCredentialID
			msg.OAuthTurn.CredentialVersion = request.FailedCredentialVersion
		} else if meta.VaultID != "" {
			credentials, err := s.store.ListActiveVaultCredentialsForVaultIDs(ctx, code.WorkspaceUUID, []string{meta.VaultID})
			if err != nil {
				return err
			}
			credential, err := matchingEnvCredential(credentials, request.SecretName, request.Provider)
			if err != nil {
				return err
			}
			if credential != nil {
				msg.OAuthTurn.CredentialID = credential.ExternalID
				msg.OAuthTurn.CredentialVersion = credential.SecretVersion
			}
		}
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return s.store.EnqueueChannelOAuthTurn(ctx, scope, db.ChannelInput{MessageID: msg.MessageID, ScopeKey: origin.ScopeKey, Payload: string(data)})
}

func (s *Service) validateTurnProviderRequest(ctx context.Context, request codesessions.OAuthRequest) error {
	if s.oauthProviders == nil {
		if request.SecretName == "LARKSUITE_CLI_USER_ACCESS_TOKEN" && request.TargetHost == "open.feishu.cn" {
			return nil
		}
		return errOAuthProviderNotAllowed
	}
	provider, err := s.oauthProviders.ResolveEnvOAuthProvider(ctx, request.Provider)
	if err != nil || !provider.Enabled || !provider.Configured || provider.DefaultSecretName == "" || provider.DefaultSecretName != request.SecretName {
		return errOAuthProviderNotAllowed
	}
	if provider.NetworkingType != "unrestricted" {
		host, port, err := net.SplitHostPort(request.TargetHost)
		if err != nil {
			host = request.TargetHost
			port = "443"
		} else if port == "" {
			port = "443"
		}
		allowed, err := networkpolicy.AllowsHost(provider.DefaultAllowedHosts, host, port)
		if err != nil || !allowed {
			return errOAuthProviderNotAllowed
		}
	}
	return nil
}

func activePairingChannel(record db.ChannelRecord) bool {
	return record.Enabled && !record.EntryClosed && record.Mode == "pairing" && record.ExecutionMode != nil && *record.ExecutionMode == "pairing"
}

func allowTurnProvider(record db.ChannelRecord, provider string) bool {
	return activePairingChannel(record) && slices.ContainsFunc(parseChannelMounts(record.Mounts).PersonalOAuthProviders, func(p personalOAuthProvider) bool { return p.Provider == provider })
}

func oauthTurnContinueMessage(providerName string) string {
	if providerName == "" || providerName == "飞书" {
		return continueCLIMessage
	}
	return fmt.Sprintf("%s个人授权已完成。请根据上一轮用户的原始要求，继续执行因等待授权而尚未执行的 CLI 操作。不要重放整段脚本，不要重复已执行或结果不明的操作。", providerName)
}

func newOAuthTurn(origin db.ChannelInput, meta toolOAuthMetadata, request codesessions.OAuthRequest) (channelMessage, error) {
	var source channelMessage
	if err := json.Unmarshal([]byte(origin.Payload), &source); err != nil {
		return channelMessage{}, err
	}
	if source.OAuthTurn != nil || source.UserID != meta.ActorID || source.ChatType != meta.ChatType || source.ChatID == "" || !scopeMatchesChat(meta.ScopeKey, source.ChatID) || origin.ScopeKey != meta.ScopeKey || source.MessageID != origin.MessageID {
		return channelMessage{}, db.ErrInvalidState
	}
	id := fmt.Sprintf("oauth:%x", sha256.Sum256([]byte(origin.UUID+"\x00"+request.Provider)))
	return channelMessage{
		MessageID: id, MessageIDs: []string{id}, ChatID: source.ChatID, ChatType: source.ChatType, UserID: source.UserID,
		RootID: source.RootID, ThreadID: source.ThreadID, Content: oauthTurnContinueMessage(request.ProviderName), PairingID: id, PairingProvider: request.Provider,
		OAuthTurn: &contracts.OAuthTurn{SessionID: origin.SessionExternalID, OriginID: origin.UUID, ReplyTo: origin.MessageID, Reason: request.Reason},
	}, nil
}

func (s *Service) checkOAuthTurn(ctx context.Context, record db.ChannelRecord, msg *channelMessage) error {
	if !allowTurnProvider(record, msg.PairingProvider) {
		return db.ErrInvalidState
	}
	turn := msg.OAuthTurn
	sessionID, err := s.store.GetChannelSessionBinding(ctx, record.ExternalID, msg.Input.ScopeKey)
	if err != nil {
		return err
	}
	if sessionID != turn.SessionID {
		return db.ErrInvalidState
	}
	origin, err := s.store.ChannelOAuthOrigin(ctx, channelInputScope(record), msg.Input.ScopeKey, sessionID)
	if err != nil {
		return err
	}
	if origin.UUID != turn.OriginID || origin.MessageID != turn.ReplyTo {
		return db.ErrInvalidState
	}
	return nil
}

func (s *Service) oauthTurnTarget(ctx context.Context, record db.ChannelRecord, msg *channelMessage, c *db.OAuthContinuation) (OAuthTarget, error) {
	if c.PairingProvider != msg.PairingProvider || msg.PairingID != msg.MessageID {
		return OAuthTarget{}, db.ErrInvalidState
	}
	if err := s.checkOAuthTurn(ctx, record, msg); err != nil {
		return OAuthTarget{}, err
	}
	scope, err := s.boundOAuthContext(ctx, record.ExternalID, msg.OAuthTurn.SessionID)
	if err != nil {
		return OAuthTarget{}, err
	}
	if scope.ActorID != msg.UserID || scope.ChatID != msg.ChatID || scope.ChatType != msg.ChatType {
		return OAuthTarget{}, db.ErrInvalidState
	}
	id, active, err := s.lookupPersonalVault(ctx, record, msg.UserID)
	if err != nil {
		return OAuthTarget{}, err
	}
	var metadata toolOAuthMetadata
	if !active || json.Unmarshal(scope.Session.Metadata, &metadata) != nil || metadata.VaultID != id || !slices.Contains(scope.Session.VaultIDs, id) {
		return OAuthTarget{}, db.ErrInvalidState
	}
	vault, err := s.store.GetPersonalChannelVault(ctx, record.WorkspaceUUID, id)
	if err != nil {
		return OAuthTarget{}, err
	}
	p, err := s.oauthProviders.ResolveEnvOAuthProvider(ctx, msg.PairingProvider)
	if err != nil {
		return OAuthTarget{}, err
	}
	if p.DefaultSecretName == "" || !envOAuthProviderReady(p, p.DefaultSecretName) || p.ProviderKey != msg.PairingProvider {
		return OAuthTarget{}, errOAuthProviderNotAllowed
	}
	return OAuthTarget{Scope: scope, Vault: vault, Continuation: c, Request: codesessions.OAuthRequest{NextTurn: true, Kind: "env_oauth", Provider: p.ProviderKey, ProviderName: p.Name, SecretName: p.DefaultSecretName}}, nil
}

func (s *Service) processOAuthTurn(ctx context.Context, w *channelWorker, msg *channelMessage) error {
	target, err := s.oauthTurnTarget(ctx, w.record, msg, &db.OAuthContinuation{PairingProvider: msg.PairingProvider})
	if errors.Is(err, db.ErrNotFound) || errors.Is(err, db.ErrInvalidState) || errors.Is(err, errOAuthProviderNotAllowed) {
		return w.completeInput(ctx, msg)
	}
	if err != nil {
		return err
	}
	ready := func() (bool, error) {
		credentials, err := s.store.ListActiveVaultCredentialsForVaultIDs(ctx, w.record.WorkspaceUUID, []string{target.Vault.ExternalID})
		if err != nil {
			return false, err
		}
		credential, err := matchingEnvCredential(credentials, target.Request.SecretName, msg.PairingProvider)
		if err != nil {
			return false, err
		}
		if oauthTurnNeedsNewCredential(msg.OAuthTurn, credential) {
			return false, nil
		}
		return s.pairingCredentialReady(ctx, credential)
	}
	connected, err := ready()
	if err != nil {
		return err
	}
	if !connected {
		receipt := pairingOAuthReceipt{PairingID: msg.PairingID, Provider: msg.PairingProvider, Reconnect: true}
		return w.sendPairingOAuth(ctx, msg, target.Request.ProviderName, msg.OAuthTurn.Reason, receipt, ready)
	}
	if msg.PairingCard != "" {
		view := contracts.Reply{Status: "已连接", Blocks: []contracts.ReplyBlock{{Text: "已连接"}}, Ended: true}
		if err := w.adapter.ResumeReply(msg.PairingCard).Update(ctx, view); err != nil {
			s.logger.WarnContext(ctx, "更新工具授权卡失败", "input_uuid", msg.Input.UUID, "error", err)
		}
	}
	return w.prepareInputMessage(ctx, msg, msg.Input.ScopeKey)
}

func oauthTurnNeedsNewCredential(turn *contracts.OAuthTurn, credential *db.VaultCredential) bool {
	if turn == nil || turn.Reason != contracts.OAuthReauthorizationRequired || turn.CredentialID == "" || credential == nil {
		return false
	}
	return credential.ExternalID == turn.CredentialID && credential.SecretVersion <= turn.CredentialVersion
}

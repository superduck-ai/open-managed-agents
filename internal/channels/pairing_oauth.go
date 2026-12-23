package channels

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/url"

	"github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/vaults"
)

type pairingOAuthReceipt struct {
	PairingID string `json:"pairing_id"`
	Provider  string `json:"oauth_provider"`
	Card      string `json:"oauth_card"`
	Reconnect bool   `json:"oauth_reconnect,omitempty"`
}

func privateOAuthRecipient(msg *channelMessage) *channelMessage {
	if msg.ChatType == "group" {
		return &channelMessage{ChatType: "p2p", UserID: msg.UserID}
	}
	return msg
}

func (s *Service) promptPairingOAuth(ctx context.Context, w *channelWorker, msg *channelMessage) (bool, error) {
	if !w.active(ctx) {
		return true, db.ErrInvalidState
	}
	allowed, err := w.authorize(ctx, msg)
	if err != nil {
		return true, err
	}
	if !allowed {
		return true, w.completeInput(ctx, msg)
	}
	recipient := privateOAuthRecipient(msg)
	ingress := channelIngress(w.record, recipient, msg.Input.ScopeKey)
	pair, err := s.supervisor.ingress.PrepareSelfPairing(ctx, ingress)
	if err != nil {
		return true, err
	}
	mounts := parseChannelMounts(w.record.Mounts)
	provider := mounts.PairingProvider
	p, err := s.oauthProviders.ResolveEnvOAuthProvider(ctx, provider)
	if err != nil && !errors.Is(err, vaults.ErrEnvOAuthProviderUnavailable) {
		return true, err
	}
	if err != nil || p.DefaultSecretName == "" || !envOAuthProviderReady(p, p.DefaultSecretName) {
		return true, w.rejectPairingOAuth(ctx, msg, "个人授权暂不可用，请联系管理员检查渠道授权配置后重发。")
	}
	lookup := func() (*db.VaultCredential, error) {
		vaultID, active, err := s.supervisor.personalVaultLookup(ctx, w.record, msg.UserID)
		if err != nil || !active {
			return nil, err
		}
		return s.matchingEnvCredential(ctx, w.record.WorkspaceUUID, vaultID, p.DefaultSecretName, provider)
	}
	cred, err := lookup()
	if errors.Is(err, errChannelPersonalIdentityDisabled) {
		return true, w.rejectPairingOAuth(ctx, msg, "个人执行身份已停用，请联系管理员。")
	}
	if err != nil {
		return true, err
	}
	connected, err := s.pairingCredentialReady(ctx, cred)
	if err != nil {
		w.supervisor.logger.WarnContext(ctx, "prepare channel OAuth credential", "channel_id", w.record.ExternalID, "credential_id", cred.ExternalID, "error", err)
		return true, w.rejectPairingOAuth(ctx, msg, "暂时无法检查个人授权，请稍后重发消息。")
	}
	if connected {
		if pair.Status == "pending" {
			err = s.supervisor.ingress.ConfirmSelfPairing(ctx, ingress, pair.ExternalID, nil)
		}
		return false, err
	}
	ready := func() (bool, error) {
		latest, err := lookup()
		if err != nil || latest == nil {
			return false, err
		}
		if cred != nil && latest.UUID == cred.UUID && latest.SecretVersion == cred.SecretVersion {
			return false, nil
		}
		return s.pairingCredentialReady(ctx, latest)
	}
	receipt := pairingOAuthReceipt{PairingID: pair.ExternalID, Provider: provider, Reconnect: pair.Status == "active"}
	reason := "missing"
	if cred != nil {
		reason = contracts.OAuthReauthorizationRequired
	}
	return true, w.sendPairingOAuth(ctx, msg, p.Name, reason, receipt, ready)
}

func (s *Service) pairingCredentialReady(ctx context.Context, cred *db.VaultCredential) (bool, error) {
	if cred == nil {
		return false, nil
	}
	err := s.prepareEnvOAuth(ctx, *cred)
	if errors.Is(err, vaults.ErrEnvOAuthReauthorizationRequired) {
		return false, nil
	}
	if request, ok := errors.AsType[*url.Error](err); ok {
		return false, request.Err
	}
	return err == nil, err
}

func (w *channelWorker) rejectPairingOAuth(ctx context.Context, msg *channelMessage, notice string) error {
	if err := w.replyText(ctx, msg, notice); err != nil {
		return err
	}
	return w.completeInput(ctx, msg)
}

func (w *channelWorker) sendPairingOAuth(ctx context.Context, msg *channelMessage, name, reason string, receipt pairingOAuthReceipt, ready func() (bool, error)) error {
	data, err := json.Marshal(map[string]string{"provider_name": name, "reason": reason})
	if err != nil {
		return err
	}
	action := contracts.Interaction{Kind: "oauth", Name: "RequestOAuth", Input: string(data), Value: channelActionValue{Kind: "pairing_oauth", ChatType: "p2p", ChannelID: w.record.ExternalID, SourceID: msg.Input.UUID}}
	stream, err := w.adapter.OpenReply(ctx, privateOAuthRecipient(msg), contracts.Reply{DeliveryKey: msg.Input.UUID, Title: oauthCardTitle(name, reason), Status: "等待授权", OAuthOrigin: w.supervisor.oauthOrigin, Interactions: []contracts.Interaction{action}})
	if err != nil {
		return err
	}
	receipt.Card = stream.Receipt()
	patch, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	if err = w.supervisor.store.HoldPairingOAuth(ctx, w.inputScope(), msg.Input.UUID, w.deliveryOwner, string(patch)); err != nil {
		return err
	}
	closeErr := stream.Close(ctx)
	if receipt.Reconnect {
		connected, err := ready()
		if err != nil {
			return errors.Join(closeErr, err)
		}
		if connected {
			input := db.ChannelPairingResume{MessageID: msg.MessageID, ScopeKey: msg.Input.ScopeKey, ActorID: msg.UserID, PairingID: receipt.PairingID}
			_, err = w.resumePairingInput(ctx, input)
			return errors.Join(closeErr, err)
		}
	}
	if closeErr != nil {
		return closeErr
	}
	if msg.ChatType == "group" {
		return w.replyText(ctx, msg, "已私聊发送授权卡片。授权后会在这里继续回复，无需重发。")
	}
	return nil
}

func (s *Service) pairingOAuthTarget(ctx context.Context, c *db.OAuthContinuation, completed bool) (OAuthTarget, *channelWorker, db.ChannelInput, error) {
	s.supervisor.mu.Lock()
	w := s.supervisor.workers[c.ChannelID]
	s.supervisor.mu.Unlock()
	var target OAuthTarget
	var row db.ChannelInput
	if w == nil || !w.active(ctx) || w.record.UUID != c.ChannelUUID {
		return target, w, row, db.ErrNotFound
	}
	row, err := s.store.PairingOAuthInput(ctx, w.inputScope(), c.InputUUID)
	if err != nil {
		return target, w, row, err
	}
	if row.State != "pairing_wait" && !completed {
		return target, w, row, db.ErrInvalidState
	}
	var msg channelMessage
	var receipt pairingOAuthReceipt
	if json.Unmarshal([]byte(row.Payload), &msg) != nil || json.Unmarshal([]byte(row.Payload), &receipt) != nil || (msg.ChatType != "p2p" && msg.ChatType != "group") || msg.UserID == "" || receipt.PairingID == "" || receipt.Provider == "" {
		return target, w, row, db.ErrInvalidState
	}
	current, err := s.store.GetChannelRecordByID(ctx, w.record.OrganizationUUID, w.record.WorkspaceUUID, c.ChannelID)
	if err != nil {
		return target, w, row, err
	}
	if !current.Enabled || current.EntryClosed || current.AppID != w.record.AppID || current.ExecutionMode == nil || *current.ExecutionMode != "pairing" || current.Mode != "pairing" || parseChannelMounts(current.Mounts).PairingProvider != receipt.Provider {
		return target, w, row, db.ErrInvalidState
	}
	if err := s.validateOAuthPairing(ctx, current, receipt.PairingID, msg.UserID, completed || receipt.Reconnect); err != nil {
		return target, w, row, err
	}
	allowed, err := w.authorize(ctx, &msg)
	if err != nil {
		return target, w, row, err
	}
	if !allowed {
		return target, w, row, db.ErrInvalidState
	}
	v, err := s.ensurePersonalVault(ctx, current, msg.UserID)
	if err != nil {
		return target, w, row, err
	}
	vault, err := s.store.GetVault(ctx, current.WorkspaceUUID, v)
	if err != nil {
		return target, w, row, err
	}
	p, err := s.oauthProviders.ResolveEnvOAuthProvider(ctx, receipt.Provider)
	if err != nil {
		return target, w, row, err
	}
	if !envOAuthProviderReady(p, p.DefaultSecretName) {
		return target, w, row, db.ErrInvalidState
	}
	target = OAuthTarget{Scope: OAuthContext{Channel: current, ActorID: msg.UserID, ChatID: msg.ChatID, ChatType: msg.ChatType, adapter: w.adapter}, Vault: vault, Request: codesessions.OAuthRequest{Kind: "env_oauth", Provider: receipt.Provider, ProviderName: p.Name, SecretName: p.DefaultSecretName}, Continuation: c}
	return target, w, row, nil
}

func (s *Service) validateOAuthPairing(ctx context.Context, current db.ChannelRecord, id, actor string, completed bool) error {
	pairing, err := s.store.FindScopePairing(ctx, current.WorkspaceUUID, id)
	if err != nil {
		return err
	}
	if pairing.ChannelUUID != current.UUID || pairing.PlatformAccount != current.AppID || pairing.ScopeKind != "direct" || pairing.RemoteID != actor || (pairing.Status != "pending" && !(completed && pairing.Status == "active")) {
		return db.ErrInvalidState
	}
	return nil
}

func (s *Service) BeginPairingOAuth(ctx context.Context, channelID, inputID, browser string) (string, error) {
	s.supervisor.mu.Lock()
	w := s.supervisor.workers[channelID]
	s.supervisor.mu.Unlock()
	if w == nil {
		return "", db.ErrNotFound
	}
	c := &db.OAuthContinuation{ChannelID: channelID, ChannelUUID: w.record.UUID, InputUUID: inputID, BrowserHash: browser, Identity: true}
	target, _, _, err := s.pairingOAuthTarget(ctx, c, false)
	if err != nil {
		return "", err
	}
	return s.beginActorCheck(ctx, target)
}

func (s *Service) CompletePairingOAuth(ctx context.Context, workspace string, c *db.OAuthContinuation, credentialID string) error {
	t, w, row, err := s.pairingOAuthTarget(ctx, c, true)
	if err != nil {
		return err
	}
	if workspace != t.Scope.Channel.WorkspaceUUID {
		return db.ErrNotFound
	}
	cred, err := s.store.GetVaultCredential(ctx, workspace, t.Vault.ExternalID, credentialID)
	if err != nil {
		return err
	}
	provider, err := vaults.EnvOAuthCredentialProvider(cred.Auth)
	if err != nil || provider != t.Request.Provider || cred.CredentialKey != t.Request.SecretName || cred.ArchivedAt != nil {
		return db.ErrInvalidState
	}
	var receipt pairingOAuthReceipt
	if err = json.Unmarshal([]byte(row.Payload), &receipt); err != nil {
		return err
	}
	if row.State != "pairing_wait" {
		return nil
	}
	msg := &channelMessage{UserID: t.Scope.ActorID, ChatID: t.Scope.ChatID, ChatType: "p2p"}
	if t.Scope.ChatType == "group" {
		msg.ChatID, err = s.store.FindChannelDirectChat(ctx, w.inputScope(), t.Scope.Channel.ExternalID, msg.UserID)
		if err != nil {
			return err
		}
	}
	ingress := channelIngress(t.Scope.Channel, msg, row.ScopeKey)
	resume := db.ChannelOAuthResume{Scope: w.inputScope(), ActorID: msg.UserID, ChatID: msg.ChatID, Provider: t.Request.Provider}
	ingress.ResumeOAuth = &resume
	if err = s.supervisor.ingress.ConfirmSelfPairing(ctx, ingress, receipt.PairingID, nil); err != nil {
		return err
	}
	waiters, err := s.store.ResumeOAuthWaiters(ctx, resume.Scope, db.ChannelPairingResume{ActorID: resume.ActorID, PairingID: receipt.PairingID}, resume.ChatID, resume.Provider)
	if err != nil {
		return err
	}
	var dispatchErr error
	for _, waiter := range waiters {
		dispatchErr = errors.Join(dispatchErr, w.claimAndDispatchInput(ctx, waiter.UUID))
	}
	return dispatchErr
}

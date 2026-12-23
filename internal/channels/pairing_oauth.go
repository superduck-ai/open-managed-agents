package channels

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"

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

func (r pairingOAuthReceipt) matches(mounts channelMounts, provider string) bool {
	return r.Provider == cmp.Or(provider, mounts.PairingProvider) &&
		slices.Contains(mounts.PersonalOAuthProviders, personalOAuthProvider{Provider: r.Provider, Trigger: "pairing"})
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
	if msg.PairingID != "" && msg.PairingID != pair.ExternalID {
		return true, w.rejectPairingOAuth(ctx, msg, "原配对已失效，请重新发送消息。")
	}
	next, err := s.nextPairingOAuth(ctx, w.record, msg.UserID, "")
	if errors.Is(err, vaults.ErrEnvOAuthProviderUnavailable) || errors.Is(err, errOAuthSecretBound) {
		return true, w.rejectPairingOAuth(ctx, msg, "个人授权暂不可用，请联系管理员检查渠道授权配置后重发。")
	}
	if errors.Is(err, errChannelPersonalIdentityDisabled) {
		return true, w.rejectPairingOAuth(ctx, msg, "个人执行身份已停用，请联系管理员。")
	}
	if err != nil {
		return true, err
	}
	if next == nil {
		if pair.Status == "pending" {
			err = s.supervisor.ingress.ConfirmSelfPairing(ctx, ingress, pair.ExternalID, nil)
		}
		return false, err
	}
	receipt := pairingOAuthReceipt{PairingID: pair.ExternalID, Provider: next.ProviderKey, Reconnect: pair.Status == "active"}
	return true, w.sendPairingOAuth(ctx, msg, next.Name, receipt, func() (bool, error) {
		pending, err := s.nextPairingOAuth(ctx, w.record, msg.UserID, "")
		return pending == nil || pending.ProviderKey != receipt.Provider, err
	})
}

func (s *Service) nextPairingOAuth(ctx context.Context, record db.ChannelRecord, actor, vaultID string) (*vaults.EnvOAuthProviderSnapshot, error) {
	var credentials []db.VaultCredential
	for _, item := range parseChannelMounts(record.Mounts).PersonalOAuthProviders {
		if item.Trigger != "pairing" {
			continue
		}
		p, err := s.oauthProviders.ResolveEnvOAuthProvider(ctx, item.Provider)
		if err != nil {
			return nil, err
		}
		if p.ProviderKey != item.Provider || p.DefaultSecretName == "" || !envOAuthProviderReady(p, p.DefaultSecretName) {
			return nil, vaults.ErrEnvOAuthProviderUnavailable
		}
		if vaultID == "" {
			id, active, err := s.lookupPersonalVault(ctx, record, actor)
			if err != nil {
				return nil, err
			}
			if !active {
				return &p, nil
			}
			vaultID = id
		}
		if credentials == nil {
			credentials, err = s.store.ListActiveVaultCredentialsForVaultIDs(ctx, record.WorkspaceUUID, []string{vaultID})
			if err != nil {
				return nil, err
			}
		}
		cred, err := matchingEnvCredential(credentials, p.DefaultSecretName, item.Provider)
		if err != nil {
			return nil, err
		}
		if cred == nil {
			return &p, nil
		}
	}
	return nil, nil
}

func (w *channelWorker) rejectPairingOAuth(ctx context.Context, msg *channelMessage, notice string) error {
	if err := w.replyText(ctx, msg, notice); err != nil {
		return err
	}
	return w.completeInput(ctx, msg)
}

func (w *channelWorker) sendPairingOAuth(ctx context.Context, msg *channelMessage, name string, receipt pairingOAuthReceipt, ready func() (bool, error)) error {
	data, err := json.Marshal(map[string]string{"provider_name": name, "provider": receipt.Provider})
	if err != nil {
		return err
	}
	action := contracts.Interaction{Kind: "oauth", Name: "RequestOAuth", Input: string(data), Value: channelActionValue{Kind: "pairing_oauth", ChatType: "p2p", ChannelID: w.record.ExternalID, SourceID: msg.Input.UUID}}
	key := sha256.Sum256([]byte(msg.Input.UUID + ":" + receipt.Provider))
	stream, err := w.adapter.OpenReply(ctx, privateOAuthRecipient(msg), contracts.Reply{DeliveryKey: fmt.Sprintf("%x", key[:16]), Title: "连接 " + name, Status: "等待授权", OAuthOrigin: w.supervisor.oauthOrigin, Interactions: []contracts.Interaction{action}})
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
	if ready != nil {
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
	if msg.ChatType == "group" && msg.PairingCard == "" {
		return w.replyText(ctx, msg, "已私聊发送授权卡片。完成全部授权后会在这里继续回复，无需重发。")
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
	if !current.Enabled || current.EntryClosed || current.AppID != w.record.AppID || current.ExecutionMode == nil || *current.ExecutionMode != "pairing" || current.Mode != "pairing" {
		return target, w, row, db.ErrInvalidState
	}
	if !receipt.matches(parseChannelMounts(current.Mounts), c.PairingProvider) {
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

func (s *Service) BeginPairingOAuth(ctx context.Context, channelID, inputID, provider, browser string) (string, error) {
	s.supervisor.mu.Lock()
	w := s.supervisor.workers[channelID]
	s.supervisor.mu.Unlock()
	if w == nil {
		return "", db.ErrNotFound
	}
	c := &db.OAuthContinuation{ChannelID: channelID, ChannelUUID: w.record.UUID, InputUUID: inputID, PairingProvider: provider, BrowserHash: browser, Identity: true}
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
	next, err := s.nextPairingOAuth(ctx, t.Scope.Channel, msg.UserID, t.Vault.ExternalID)
	if err != nil {
		return err
	}
	if next == nil {
		ingress.ResumeOAuth = &resume
		if err = s.supervisor.ingress.ConfirmSelfPairing(ctx, ingress, receipt.PairingID, nil); err != nil {
			return err
		}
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

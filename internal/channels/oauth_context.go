package channels

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/vaults"
)

type OAuthContext struct {
	Channel  db.ChannelRecord
	Session  db.Session
	ActorID  string
	ChatID   string
	ChatType string
	APIKey   string
	adapter  channelAdapter
}

func allowsPersonalOAuth(channel db.ChannelRecord, chatType, chatID, actorID, scopeKey string) bool {
	return chatType == "p2p" || groupOAuth(channel, chatType) && chatID != "" && actorID != "" && scopeMatchesChat(scopeKey, chatID) && strings.HasSuffix(scopeKey, actorScopeSuffix(actorID))
}

type toolOAuthMetadata struct {
	ChannelID string `json:"channel_id"`
	ScopeKey  string `json:"scope_id"`
	ChatType  string `json:"chat_type"`
	ActorID   string `json:"actor_id"`
	ChatID    string `json:"chat_id"`
	VaultID   string `json:"oauth_vault_id"`
}

func (s *Service) toolOAuthSession(ctx context.Context, code db.CodeSession) (db.Session, toolOAuthMetadata, error) {
	var metadata toolOAuthMetadata
	session, found, err := s.store.GetSession(ctx, code.WorkspaceUUID, code.SessionExternalID)
	if err != nil {
		return db.Session{}, metadata, err
	}
	if !found {
		return db.Session{}, metadata, db.ErrNotFound
	}
	if len(session.Metadata) > 0 {
		err = json.Unmarshal(session.Metadata, &metadata)
	}
	return session, metadata, err
}

func (s *Service) channelOAuthAccess(ctx context.Context, org, workspace, channelID string) (codesessions.EnvOAuthAccess, error) {
	access := codesessions.EnvOAuthAccess{Restricted: true}
	channel, err := s.local.store.GetChannelRecordByID(ctx, org, workspace, channelID)
	if errors.Is(err, db.ErrNotFound) {
		return access, nil
	}
	if err != nil {
		return access, err
	}
	if !channel.Enabled || channel.DeletedAt != nil || channel.BindingStatus != "bound" {
		return access, nil
	}
	mounts := parseChannelMounts(channel.Mounts)
	access.ReuseExisting = true
	for _, p := range mounts.PersonalOAuthProviders {
		access.Providers = append(access.Providers, p.Provider)
	}
	return access, nil
}

func (s *Service) AllowedEnvOAuthProviders(ctx context.Context, code db.CodeSession) (codesessions.EnvOAuthAccess, error) {
	if code.SessionExternalID == "" {
		return codesessions.EnvOAuthAccess{}, nil
	}
	_, metadata, err := s.toolOAuthSession(ctx, code)
	if err != nil || metadata.ChannelID == "" {
		return codesessions.EnvOAuthAccess{}, err
	}
	return s.channelOAuthAccess(ctx, code.OrganizationUUID, code.WorkspaceUUID, metadata.ChannelID)
}

func (s *Service) PendingEnvOAuthCandidates(ctx context.Context, session db.Session) ([]vaults.PendingEnvOAuthCandidate, error) {
	if s.oauthProviders == nil || session.ArchivedAt != nil || session.Status == "terminated" || len(session.Metadata) == 0 {
		return nil, nil
	}
	var metadata toolOAuthMetadata
	if err := json.Unmarshal(session.Metadata, &metadata); err != nil {
		return nil, nil
	}
	if metadata.ChannelID == "" || metadata.ScopeKey == "" || metadata.VaultID == "" || !slices.Contains(session.VaultIDs, metadata.VaultID) {
		return nil, nil
	}
	channel, err := s.store.GetChannelRecordByID(ctx, session.OrganizationUUID, session.WorkspaceUUID, metadata.ChannelID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if !activePairingChannel(channel) || channel.DeletedAt != nil || channel.BindingStatus != "bound" ||
		!allowsPersonalOAuth(channel, metadata.ChatType, metadata.ChatID, metadata.ActorID, metadata.ScopeKey) {
		return nil, nil
	}
	matched, err := s.sessionMatchesChannelBinding(ctx, session, channel.ExternalID, metadata.ScopeKey)
	if err != nil || !matched {
		return nil, err
	}
	mounts := parseChannelMounts(channel.Mounts)
	if len(mounts.PersonalOAuthProviders) == 0 {
		return nil, nil
	}
	candidates := make([]vaults.PendingEnvOAuthCandidate, 0, len(mounts.PersonalOAuthProviders))
	for _, item := range mounts.PersonalOAuthProviders {
		provider, err := s.oauthProviders.ResolveEnvOAuthProvider(ctx, item.Provider)
		if err != nil {
			continue
		}
		if !provider.Enabled || !provider.Configured || provider.DefaultSecretName == "" {
			continue
		}
		candidates = append(candidates, vaults.PendingEnvOAuthCandidate{
			ProviderKey:    provider.ProviderKey,
			ProviderName:   provider.Name,
			SecretName:     provider.DefaultSecretName,
			NetworkingType: provider.NetworkingType,
			AllowedHosts:   provider.DefaultAllowedHosts,
		})
	}
	return candidates, nil
}

const firstBindingFallbackWindow = 30 * time.Second

func eligibleForFirstBindingFallback(session db.Session) bool {
	if session.ArchivedAt != nil || session.DeletedAt != nil || (session.Status != "" && session.Status != "idle") {
		return false
	}
	return session.CreatedAt.IsZero() || time.Since(session.CreatedAt) <= firstBindingFallbackWindow
}

func (s *Service) sessionMatchesChannelBinding(ctx context.Context, session db.Session, channelExternalID, scopeKey string) (bool, error) {
	boundSession, err := s.store.GetChannelSessionBinding(ctx, channelExternalID, scopeKey)
	if err == nil {
		return boundSession == session.ExternalID, nil
	}
	if !errors.Is(err, db.ErrNotFound) {
		return false, err
	}
	if !eligibleForFirstBindingFallback(session) {
		return false, nil
	}
	identity, err := s.store.FindSessionIdentity(ctx, session.WorkspaceUUID, session.ExternalID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return identity.ChannelExternalID == channelExternalID && identity.ScopeKey == scopeKey, nil
}

func (s *Service) AllowsToolOAuth(ctx context.Context, code db.CodeSession) bool {
	if code.SessionExternalID == "" || s.supervisor.oauthOrigin == "" {
		return false
	}
	session, metadata, err := s.toolOAuthSession(ctx, code)
	if err != nil {
		s.logger.WarnContext(ctx, "load session for tool OAuth", "code_session_id", code.ExternalID, "error", err)
		return false
	}
	if session.ArchivedAt != nil || session.Status == "terminated" {
		return false
	}
	if metadata.ChannelID == "" || metadata.ScopeKey == "" || metadata.VaultID == "" || !slices.Contains(session.VaultIDs, metadata.VaultID) {
		return false
	}
	channel, err := s.store.GetChannelRecordByID(ctx, code.OrganizationUUID, code.WorkspaceUUID, metadata.ChannelID)
	if err != nil {
		if !errors.Is(err, db.ErrNotFound) {
			s.logger.WarnContext(ctx, "load channel for tool OAuth", "code_session_id", code.ExternalID, "error", err)
		}
		return false
	}
	if !channel.Enabled || channel.DeletedAt != nil || channel.BindingStatus != "bound" || !allowsPersonalOAuth(channel, metadata.ChatType, metadata.ChatID, metadata.ActorID, metadata.ScopeKey) {
		return false
	}
	boundSession, err := s.store.GetChannelSessionBinding(ctx, channel.ExternalID, metadata.ScopeKey)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		s.logger.WarnContext(ctx, "load channel session binding for tool OAuth", "code_session_id", code.ExternalID, "error", err)
	}
	return err == nil && boundSession == session.ExternalID
}

func (s *Service) OAuthContext(ctx context.Context, channelID, sessionID string) (OAuthContext, error) {
	scope, err := s.boundOAuthContext(ctx, channelID, sessionID)
	if err != nil {
		return OAuthContext{}, err
	}
	scope.APIKey, err = s.supervisor.apiKey(ctx, scope.Channel)
	return scope, err
}

func (s *Service) boundOAuthContext(ctx context.Context, channelID, sessionID string) (OAuthContext, error) {
	s.supervisor.mu.Lock()
	worker := s.supervisor.workers[channelID]
	s.supervisor.mu.Unlock()
	if worker == nil || !worker.active(ctx) {
		return OAuthContext{}, db.ErrNotFound
	}
	session, found, err := s.store.GetSession(ctx, worker.record.WorkspaceUUID, sessionID)
	if err != nil {
		return OAuthContext{}, err
	}
	if !found || session.ArchivedAt != nil || session.Status == "terminated" {
		return OAuthContext{}, db.ErrNotFound
	}
	var metadata map[string]string
	if err := json.Unmarshal(session.Metadata, &metadata); err != nil {
		return OAuthContext{}, err
	}
	scopeKey := metadata["scope_id"]
	chatID := metadata["chat_id"]
	if legacyChatID, ok := strings.CutPrefix(scopeKey, "chat:"); chatID == "" && ok {
		chatID = legacyChatID
	}
	if metadata["channel_id"] != channelID || metadata["app_id"] != worker.record.AppID || !allowsPersonalOAuth(worker.record, metadata["chat_type"], chatID, metadata["actor_id"], scopeKey) || metadata["actor_id"] == "" || chatID == "" || !scopeMatchesChat(scopeKey, chatID) {
		return OAuthContext{}, errors.New("个人 OAuth 只能用于原消息发送者的会话")
	}
	if worker.currentSession(ctx, scopeKey) != sessionID {
		return OAuthContext{}, db.ErrNotFound
	}
	allowed, err := worker.cardAuthorized(ctx, channelActionValue{ChatType: metadata["chat_type"], OpenID: metadata["actor_id"]}, metadata["actor_id"], chatID)
	if err != nil || !allowed {
		return OAuthContext{}, errors.Join(db.ErrNotFound, err)
	}
	return OAuthContext{Channel: worker.record, Session: session, ActorID: metadata["actor_id"], ChatID: chatID, ChatType: metadata["chat_type"], adapter: worker.adapter}, nil
}

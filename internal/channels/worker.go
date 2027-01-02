package channels

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/ids"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
)

type channelWorker struct {
	deliveryOwner string
	supervisor    *runtimeSupervisor
	record        db.ChannelRecord
	adapter       channelAdapter
	cancel        context.CancelFunc
	online        atomic.Bool

	mu            sync.Mutex
	checkedInputs map[string]string
	scopes        map[string]*scopeQueue
	replies       map[string][]*channelReplyTask
	ctx           context.Context
}

type channelReplyTask struct {
	artifactBaseline  artifactBaseline
	ctx               context.Context
	scopeKey          string
	sessionID         string
	inputEventID      string
	inbound           map[string]struct{}
	listener          bool
	cancel            context.CancelFunc
	done              chan struct{}
	usedTools         bool
	normalEnd         bool
	runner            *replyRunner
	delivery          *db.ChannelReplyDelivery
	resumed           bool
	terminal          bool
	deliveryRenewedAt time.Time
}

func (w *channelWorker) outdated(record db.ChannelRecord) bool {
	return w.record.AppID != record.AppID || w.record.UpdatedAt.Before(record.UpdatedAt)
}

func (w *channelWorker) start() {
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	w.mu.Lock()
	w.ctx = ctx
	w.mu.Unlock()
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		var replyRecovery time.Time
		renewed := time.Now()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if w.online.Load() {
					if !time.Now().Before(replyRecovery) {
						w.restoreReplies(ctx)
						replyRecovery = time.Now().Add(channelReconcileInterval)
						next, found, err := w.supervisor.store.NextChannelReplyRecovery(ctx, w.deliveryScope(), w.deliveryOwner)
						if err != nil {
							w.supervisor.logger.WarnContext(ctx, "schedule channel reply recovery", "channel_id", w.record.ExternalID, "error", err)
						} else if found && next.Before(replyRecovery) {
							replyRecovery = next
						}
					}
					if time.Since(renewed) >= 10*time.Second {
						if err := w.supervisor.store.RenewChannelInputs(ctx, w.inputScope(), w.deliveryOwner); err != nil {
							w.supervisor.logger.WarnContext(ctx, "renew channel inputs", "channel_id", w.record.ExternalID, "error", err)
						}
						renewed = time.Now()
					}
					if w.active(ctx) {
						w.restoreInputs(ctx)
					}
				}
			}
		}
	}()
	go func() {
		defer w.online.Store(false)
		if err := w.adapter.Start(ctx); err != nil && ctx.Err() == nil {
			w.supervisor.logger.WarnContext(ctx, "channel disconnected", "channel_id", w.record.ExternalID, "error", err)
		}
		w.supervisor.forget(w.record.ExternalID, w)
	}()
}

func (w *channelWorker) close() {
	w.online.Store(false)
	if w.cancel != nil {
		w.cancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, task := range w.stopAllReplies() {
		select {
		case <-task.done:
		case <-ctx.Done():
			return
		}
	}
	if err := w.adapter.Close(ctx); err != nil {
		w.supervisor.logger.DebugContext(ctx, "stop channel", "channel_id", w.record.ExternalID, "error", err)
	}
}

func (w *channelWorker) active(ctx context.Context) bool {
	record, err := w.supervisor.store.GetChannelRecord(ctx, w.record.OrganizationUUID, w.record.WorkspaceUUID, w.record.AgentExternalID, w.record.ExternalID)
	if err != nil {
		return false
	}
	return record.Enabled && record.DeletedAt == nil && record.BindingStatus == "bound"
}

func (w *channelWorker) sessionFor(ctx context.Context, msg *channelMessage, scopeKey string) (string, error) {
	decision, err := w.executionDecision(ctx, msg, scopeKey, true)
	if err != nil {
		return "", err
	}
	if decision.Mode == "hold" {
		if err := w.replyText(ctx, msg, decision.Notice); err != nil {
			return "", err
		}
		return "", errChannelExecutionHeld
	}
	if decision.Mode == "execute" {
		return w.sessionForDecision(ctx, msg, scopeKey, decision)
	}
	environmentID, err := w.supervisor.store.GetChannelAgentEnvironment(ctx, w.record.OrganizationUUID, w.record.WorkspaceUUID, w.record.AgentExternalID)
	if err != nil {
		return "", err
	}
	apiKey, err := w.supervisor.apiKey(ctx, w.record)
	if err != nil {
		return "", err
	}
	personalID := ""
	if msg.ChatType == "p2p" && w.supervisor.personalVault != nil {
		personalID, err = w.supervisor.personalVault(ctx, w.record, msg.UserID)
		if err != nil {
			return "", err
		}
	}
	sessionID, err := w.supervisor.store.GetChannelSessionBinding(ctx, w.record.ExternalID, scopeKey)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return "", errors.Join(errChannelSessionUnconfirmed, err)
	}
	if err == nil && sessionID != "" {
		session, sessionErr := w.supervisor.oma.getSession(ctx, apiKey, sessionID)
		if sessionErr != nil {
			return "", errors.Join(errChannelSessionUnconfirmed, sessionErr)
		}
		if session.ArchivedAt == nil && session.Metadata["identity_id"] == "" && w.compatibleSessionConfiguration(session, environmentID, personalID) {
			return sessionID, nil
		}
	}
	resources, err := channelSessionResources(ctx, w.supervisor.cipher, w.record)
	if err != nil {
		return "", err
	}
	version := parseChannelMounts(w.record.Mounts).AgentVersion
	metadata := channelSessionMetadata(w.record, msg, scopeKey, version)
	metadata["channel_resources"] = resources.Fingerprint
	metadata["credential_binding_mode"] = "first_vault"
	if personalID != "" {
		if !slices.Contains(resources.VaultIDs, personalID) {
			resources.VaultIDs = append(resources.VaultIDs, personalID)
		}
		metadata["personal_vault_id"] = personalID
		metadata["oauth_vault_id"] = personalID
	}
	created, err := w.createLegacySession(ctx, apiKey, version, environmentID, channelSessionTitle(msg.Content), metadata, resources.Resources, resources.VaultIDs, personalID)
	if err != nil {
		return "", err
	}
	if err := w.supervisor.store.SetChannelSessionBinding(ctx, w.record.ExternalID, scopeKey, created, "", 0); err != nil {
		return "", err
	}
	return created, nil
}

func (w *channelWorker) createLegacySession(ctx context.Context, apiKey string, version int, environmentID, title string, metadata map[string]string, resources []map[string]any, vaultIDs []string, personalID string) (string, error) {
	if personalID != "" && w.supervisor.createIdentitySession != nil {
		body, err := json.Marshal(sessionCreationBody(w.record.AgentExternalID, version, environmentID, title, metadata, resources, vaultIDs))
		if err != nil {
			return "", err
		}
		return w.supervisor.createIdentitySession(ctx, apiKey, body, db.InsertSessionIdentityParams{
			PersonalVaultID:   personalID,
			ChannelExternalID: w.record.ExternalID,
		})
	}
	return w.supervisor.oma.createSession(ctx, apiKey, w.record.AgentExternalID, version, environmentID, title, metadata, resources, vaultIDs)
}

func channelSessionMetadata(record db.ChannelRecord, msg *channelMessage, scopeKey string, version int) map[string]string {
	metadata := map[string]string{"source": record.ChannelType, "channel_id": record.ExternalID, "app_id": record.AppID, "scope_id": scopeKey, "chat_type": channelChatType(msg.ChatType), "actor_id": msg.UserID}
	if isDirectTopicScope(msg.ChatType, scopeKey) || groupOAuth(record, msg.ChatType) {
		metadata["chat_id"] = msg.ChatID
	}
	if version > 0 {
		metadata["agent_version"] = strconv.Itoa(version)
	}
	if record.ChannelType == "feishu" {
		metadata["open_id"] = msg.UserID
	}
	return metadata
}

func (w *channelWorker) currentSession(ctx context.Context, scopeKey string) string {
	sessionID, err := w.supervisor.store.GetChannelSessionBinding(ctx, w.record.ExternalID, scopeKey)
	if err != nil {
		return ""
	}
	return sessionID
}

func (w *channelWorker) sessionBound(ctx context.Context, task *channelReplyTask) bool {
	if task.ctx.Err() != nil {
		return false
	}
	return w.currentSession(ctx, task.scopeKey) == task.sessionID
}

type pairingDecision int

const (
	pairingApproved pairingDecision = iota
	pairingAwaiting
	pairingMissing
	pairingRejected
)

func channelPairTarget(chatType, chatID, openID string) (string, string) {
	if chatType == "p2p" {
		return "user", openID
	}
	return "chat", chatID
}

func (w *channelWorker) pairingFor(ctx context.Context, kind, target string) (pairingDecision, error) {
	pairings, err := w.supervisor.store.ListChannelPairingRecords(ctx, w.record.ExternalID)
	if err != nil {
		return pairingMissing, err
	}
	for _, pairing := range pairings {
		if pairing.Kind != kind || pairing.Target != target {
			continue
		}
		if pairing.Status == "approved" {
			return pairingApproved, nil
		}
		if pairing.Status == "rejected" {
			return pairingRejected, nil
		}
		return pairingAwaiting, nil
	}
	return pairingMissing, nil
}

func (w *channelWorker) admission(ctx context.Context, msg *channelMessage) (pairingDecision, error) {
	if w.record.Mode != "pairing" {
		return pairingApproved, nil
	}
	kind, target := channelPairTarget(msg.ChatType, msg.ChatID, msg.UserID)
	decision, err := w.pairingFor(ctx, kind, target)
	if err == nil && decision != pairingRejected && groupOAuth(w.record, msg.ChatType) {
		actor, actorErr := w.pairingFor(ctx, "user", msg.UserID)
		if actorErr != nil || actor == pairingRejected {
			return actor, actorErr
		}
	}
	if err != nil || msg.ChatType != "p2p" || decision == pairingRejected || w.supervisor.ingress == nil {
		return decision, err
	}
	selfService, err := w.supervisor.ingress.AllowsSelfPairing(ctx, channelIngress(w.record, msg, ""))
	if selfService {
		return pairingApproved, err
	}
	return decision, err
}

func (w *channelWorker) autoPairGroup(msg *channelMessage) bool {
	return w.record.ChannelType == "feishu" && msg.ChatType == "group" &&
		w.supervisor.ingress != nil && !w.record.EntryClosed &&
		(w.record.ExecutionMode == nil || *w.record.ExecutionMode == "pairing")
}

func (w *channelWorker) authorize(ctx context.Context, msg *channelMessage) (bool, error) {
	decision, err := w.admission(ctx, msg)
	if err != nil {
		return false, err
	}
	if (decision == pairingMissing || decision == pairingAwaiting) && w.autoPairGroup(msg) {
		if err := w.recordPairing(ctx, msg, decision, "approved"); err != nil {
			return false, err
		}
		decision, err = w.pairingFor(ctx, "chat", msg.ChatID)
		if err != nil {
			return false, err
		}
		if decision == pairingMissing {
			return false, w.replyText(ctx, msg, "渠道配对数量已达上限，请联系管理员。")
		}
	}
	switch decision {
	case pairingApproved:
		return true, nil
	case pairingAwaiting:
		return false, w.replyText(ctx, msg, "配对申请正在等待管理员批准。")
	case pairingRejected:
		return false, w.replyText(ctx, msg, "当前聊天未获授权，请联系管理员重新批准配对。")
	}
	if err := w.recordPairing(ctx, msg, decision, "pending"); err != nil {
		return false, err
	}
	return false, w.replyText(ctx, msg, "已提交配对申请，请等待管理员在 OMA 渠道页面批准。")
}

func (w *channelWorker) cardAuthorized(ctx context.Context, value channelActionValue, operator, chatID string) (bool, error) {
	decision, err := w.admission(ctx, &channelMessage{ChatType: value.ChatType, ChatID: chatID, UserID: operator})
	return decision == pairingApproved, err
}

func (w *channelWorker) recordPairing(ctx context.Context, msg *channelMessage, decision pairingDecision, status string) error {
	if decision == pairingMissing {
		count, err := w.supervisor.store.CountChannelPairingRecords(ctx, w.record.ExternalID)
		if err != nil || count >= channelPairingLimit {
			return err
		}
	}
	externalID, err := ids.New("chpr_")
	if err != nil {
		return err
	}
	kind, target := channelPairTarget(msg.ChatType, msg.ChatID, msg.UserID)
	return w.supervisor.store.InsertChannelPairingRecord(ctx, w.record.ExternalID, db.ChannelPairingInput{
		ExternalID:  externalID,
		Kind:        kind,
		Target:      target,
		DisplayName: target,
		Status:      status,
	})
}

func channelChatType(chatType string) string {
	if chatType == "p2p" {
		return "p2p"
	}
	return "group"
}

func channelSessionTitle(text string) string {
	trimmed := []rune(text)
	if len(trimmed) == 0 {
		return "飞书会话"
	}
	if len(trimmed) > channelTitleLimit {
		trimmed = trimmed[:channelTitleLimit]
	}
	return string(trimmed)
}

func openChannelSecret(ctx context.Context, cipher *secrets.Service, record db.ChannelRecord) (string, error) {
	if cipher == nil {
		return "", errors.New("secrets service is not configured")
	}
	if record.AppSecretEnvelope == nil || *record.AppSecretEnvelope == "" {
		return "", errors.New("渠道缺少飞书应用凭据")
	}
	return openSealedSecret(ctx, cipher, record, *record.AppSecretEnvelope)
}

func newChannelWorker(supervisor *runtimeSupervisor, record db.ChannelRecord, secret string) (*channelWorker, error) {
	if record.ChannelType == "" {
		record.ChannelType = "feishu"
	}
	factory, ok := supervisor.adapters[record.ChannelType]
	if !ok {
		return nil, unsupportedChannelType(record.ChannelType)
	}
	worker := &channelWorker{checkedInputs: make(map[string]string), deliveryOwner: uuid.NewV4().String(), supervisor: supervisor, record: record, scopes: make(map[string]*scopeQueue), replies: make(map[string][]*channelReplyTask)}
	adapter, err := factory(adapterConfig(worker, secret))
	if err != nil {
		return nil, err
	}
	worker.adapter = adapter
	return worker, nil
}

func (w *channelWorker) replyText(ctx context.Context, msg *channelMessage, text string) error {
	return w.adapter.ReplyText(ctx, msg, text)
}

package channels

import (
	"context"
	"encoding/json/v2"
	"errors"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
	"github.com/superduck-ai/open-managed-agents/internal/channels/feishu"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/identities"
	"github.com/superduck-ai/open-managed-agents/internal/vaults"
)

func TestGroupOAuthUsesActorScopeAndPrivateVault(t *testing.T) {
	w, _ := testWorker(t, &fakeRuntimeStore{}, "")
	w.record.Mounts = demandMounts
	w.record.Mode = "pairing"
	w.record.ExecutionMode = new("pairing")
	w.supervisor.ingress = actorIngress{}
	w.supervisor.personalVault = func(_ context.Context, _ db.ChannelRecord, actor string) (string, error) {
		return "vault_" + actor, nil
	}
	msg := &channelMessage{ChatType: "group", ChatID: "room", UserID: "alice", MessageID: "first", RootID: "topic", PairingID: "direct_alice", Input: &db.ChannelInput{}}
	for _, threaded := range []bool{false, true} {
		w.record.ReplyInThread = threaded
		msg.UserID = "alice"
		first, err := w.messageScopeKey(t.Context(), msg)
		if err != nil || !scopeMatchesChat(first, "room") || scopeMatchesChat(first, "other") {
			t.Fatalf("错误的群作用域 %q %v", first, err)
		}
		msg.UserID = "bob"
		other, err := w.messageScopeKey(t.Context(), msg)
		if err != nil || first == other {
			t.Fatalf("群成员共用授权会话 %q %q %v", first, other, err)
		}
		if denied, err := w.executionDecision(t.Context(), msg, first, true); err != nil || denied.Mode != "hold" || denied.PersonalVaultID != "" {
			t.Fatalf("其他发送者使用了原会话的凭据 %+v %v", denied, err)
		}
		if second, err := w.executionDecision(t.Context(), msg, other, true); err != nil || second.PersonalVaultID != "vault_bob" {
			t.Fatalf("第二位发送者的个人凭据错误 %+v %v", second, err)
		}
		msg.UserID = "alice"
		msg.MessageID = "next"
		same, err := w.messageScopeKey(t.Context(), msg)
		if err != nil || first != same {
			t.Fatalf("同一发送者未复用会话 %q %q %v", first, same, err)
		}
		d, err := w.executionDecision(t.Context(), msg, first, true)
		if err != nil || d.PersonalVaultID != "vault_alice" || d.PairingExternalID != "" {
			t.Fatalf("群会话凭据或配对编号错误 %+v %v", d, err)
		}
	}
}

type actorIngress struct{ holdIngress }

func (actorIngress) Resolve(_ context.Context, in identities.Ingress) (identities.Decision, error) {
	return identities.Decision{PersonalVaultID: in.PersonalVaultID, PairingExternalID: in.ConfirmedPairingID}, nil
}

type pairingTestProvider struct {
	provider vaults.EnvOAuthProviderSnapshot
	err      error
}

func (p pairingTestProvider) ResolveEnvOAuthProvider(context.Context, string) (vaults.EnvOAuthProviderSnapshot, error) {
	return p.provider, p.err
}

func (p pairingTestProvider) ListProviders(context.Context) ([]vaults.EnvOAuthProviderSnapshot, error) {
	if p.err != nil {
		return nil, p.err
	}
	return []vaults.EnvOAuthProviderSnapshot{p.provider}, nil
}

type disabledActorIngress struct{ autoPairingIngress }

func (disabledActorIngress) PersonalActorIdentity(context.Context, identities.Ingress, bool) (db.IdentityRecord, error) {
	return db.IdentityRecord{Enabled: false}, nil
}

func TestPairingOAuthRejectsOnce(t *testing.T) {
	for _, tc := range []struct {
		provider pairingTestProvider
		notice   string
	}{
		{pairingTestProvider{err: vaults.ErrEnvOAuthProviderUnavailable}, "授权"},
		{pairingTestProvider{}, "授权"},
		{pairingTestProvider{provider: vaults.EnvOAuthProviderSnapshot{ProviderKey: "custom:example", Enabled: true, Configured: true, DefaultSecretName: "TOKEN", NetworkingType: "unrestricted"}}, "已停用"},
	} {
		store := &fakeRuntimeStore{}
		w, _ := testWorker(t, store, "")
		w.record.Mounts = `{"pairing_oauth_provider":"custom:example"}`
		w.record.Mode = "pairing"
		w.record.ExecutionMode = new("pairing")
		w.supervisor.ingress = disabledActorIngress{}
		adapter := &groupCardAdapter{}
		w.adapter = adapter
		s := &Service{supervisor: w.supervisor, oauthProviders: tc.provider}
		w.supervisor.personalVaultLookup = s.lookupPersonalVault
		w.supervisor.pairingPrompt = s.promptPairingOAuth
		msg := &channelMessage{ChatType: "group", ChatID: "group", UserID: "alice", MessageID: "one", Content: "查询"}
		if err := w.receiveChannelMessage(t.Context(), msg); err != nil {
			t.Errorf("拒绝消息失败: %v", err)
			continue
		}
		w.restoreInputs(t.Context())
		if len(adapter.texts) != 1 || !strings.Contains(adapter.texts[0], tc.notice) || adapter.opens != 0 || len(store.inputOrder) != 1 || store.inputs[store.inputOrder[0]].State != "handed_off" {
			t.Errorf("应提示一次并结束消息: %v %+v", adapter.texts, store.inputs)
		}
	}
}

func TestGroupPairingWaitsForActorOAuth(t *testing.T) {
	store := &fakeRuntimeStore{}
	w, _ := testWorker(t, store, "")
	w.record.Mounts = mixedMounts
	w.record.Mode = "pairing"
	w.record.ExecutionMode = new("pairing")
	w.supervisor.ingress = autoPairingIngress{}
	adapter := &groupCardAdapter{}
	w.adapter = adapter
	w.supervisor.oauthOrigin = "https://console.example.com"
	calls := 0
	w.supervisor.pairingPrompt = func(_ context.Context, _ *channelWorker, msg *channelMessage) (bool, error) {
		calls++
		if msg.UserID != "alice" || msg.ChatID != "group" || msg.Input == nil || parseChannelMounts(w.record.Mounts).PairingProvider != "custom:example" {
			t.Fatal("授权前丢失原群消息")
		}
		return true, w.sendPairingOAuth(t.Context(), msg, "Example", "missing", pairingOAuthReceipt{PairingID: "direct", Provider: "custom:example"}, nil)
	}
	msg := &channelMessage{ChatType: "group", ChatID: "group", UserID: "alice", MessageID: "one", RootID: "topic", Content: "查询"}
	w.record.ReplyInThread = true
	if err := w.receiveChannelMessage(t.Context(), msg); err != nil || calls != 1 {
		t.Fatalf("群消息未等待授权 %d %v", calls, err)
	}
	row := store.inputs[store.inputOrder[0]]
	var saved channelMessage
	if err := json.Unmarshal([]byte(row.Payload), &saved); err != nil || row.State != "pairing_wait" || saved.ChatID != "group" || saved.UserID != "alice" || saved.RootID != "topic" || saved.PairingCard != adapter.Receipt() || saved.Content != msg.Content {
		t.Fatalf("原群消息或私聊回执未保存 %+v %v", row, err)
	}
	if adapter.recipient.ChatType != "p2p" || adapter.recipient.ChatID != "" || adapter.recipient.UserID != "alice" || adapter.recipient.ThreadReplyTo != "" || !strings.Contains(adapter.card, "/pairing/"+row.UUID) || len(adapter.texts) != 1 || strings.Contains(adapter.texts[0], "http") {
		t.Fatalf("授权卡投递错误 %+v %v", adapter.recipient, adapter.texts)
	}
	store.pairings = append(store.pairings, db.ChannelPairingRecord{Kind: "user", Target: "alice", Status: "rejected"})
	msg.MessageID = "two"
	if err := w.receiveChannelMessage(t.Context(), msg); err != nil || len(store.inputs) != 1 {
		t.Fatalf("已拒绝的个人仍进入授权流程 %v", err)
	}
}

func TestPairingOAuthReconnectDuringCardDelivery(t *testing.T) {
	for _, timing := range []string{"before_hold", "after_hold", "still_missing"} {
		t.Run(timing, func(t *testing.T) {
			store := &fakeRuntimeStore{}
			w, _ := testWorker(t, store, "")
			w.record.Mounts = `{"pairing_oauth_provider":"custom:example"}`
			w.record.Mode, w.record.ExecutionMode = "pairing", new("pairing")
			w.supervisor.ingress = autoPairingIngress{}
			adapter := &reconnectAdapter{}
			w.adapter = adapter
			ctx := t.Context()
			var wait db.ChannelPairingResume
			resume := func() bool {
				_, resumed, err := store.ResumeChannelInputAfterPairing(ctx, w.inputScope(), wait)
				if err != nil {
					t.Fatal(err)
				}
				return resumed
			}
			w.supervisor.pairingPrompt = func(ctx context.Context, w *channelWorker, msg *channelMessage) (bool, error) {
				if msg.PairingProvider != "" {
					return false, nil
				}
				wait = db.ChannelPairingResume{ActorID: msg.UserID, MessageID: msg.MessageID, PairingID: "direct", ScopeKey: msg.Input.ScopeKey}
				receipt := pairingOAuthReceipt{PairingID: wait.PairingID, Provider: "custom:example", Reconnect: true}
				adapter.onOpen = func() {
					if timing == "before_hold" && resume() {
						t.Fatal("发卡期间不应认领尚未登记的消息")
					}
				}
				return true, w.sendPairingOAuth(ctx, msg, "Example", "missing", receipt, func() (bool, error) {
					if timing == "after_hold" && !resume() {
						t.Fatal("授权回调未能抢先恢复已登记的消息")
					}
					return timing != "still_missing", nil
				})
			}
			msg := &channelMessage{ChatType: "group", ChatID: "room", UserID: "alice", MessageID: "second", Content: "查询"}
			if err := w.receiveChannelMessage(ctx, msg); err != nil {
				t.Fatal(err)
			}
			w.restoreInputs(ctx)
			if timing == "still_missing" {
				if len(adapter.queued) != 0 || len(adapter.texts) != 1 || !resume() {
					t.Fatal("缺少凭据时应保留等待状态并提示授权")
				}
			}
			if timing != "still_missing" && len(adapter.texts) != 0 {
				t.Fatal("已连接后不应再提示群成员等待授权")
			}
			if resume() {
				t.Fatal("已完成授权的输入仍在等待")
			}
			w.restoreInputs(ctx)
			w.restoreInputs(ctx)
			if len(adapter.queued) != 1 || adapter.queued[0] != msg.MessageID || adapter.opens != 1 {
				t.Fatalf("发卡 %d 次，入队消息 %v", adapter.opens, adapter.queued)
			}
		})
	}
}

type reconnectAdapter struct {
	groupCardAdapter
	onOpen func()
	queued []string
}

func (a *reconnectAdapter) OpenReply(ctx context.Context, msg *channelMessage, initial ...contracts.Reply) (channelReplyStream, error) {
	a.onOpen()
	return a.groupCardAdapter.OpenReply(ctx, msg, initial...)
}

func (a *reconnectAdapter) QueueInput(_ context.Context, msg *channelMessage) error {
	a.queued = append(a.queued, msg.MessageID)
	return nil
}

type groupCardAdapter struct {
	independentAdapter
	recipient channelMessage
	card      string
}

func (a *groupCardAdapter) OpenReply(_ context.Context, msg *channelMessage, initial ...contracts.Reply) (channelReplyStream, error) {
	a.recipient = *msg
	a.card = feishu.Render(initial[0])
	a.opens++
	return a, nil
}

type unavailablePrivateCard struct {
	groupCardAdapter
	updates   int
	continued bool
}

func (a *unavailablePrivateCard) ResumeReply(id string) channelReplyStream {
	if id == "private" {
		return a
	}
	return a.groupCardAdapter.ResumeReply(id)
}

func (a *unavailablePrivateCard) Update(context.Context, contracts.Reply) error {
	a.updates++
	a.continued = a.recipient.ChatType == "group"
	return errors.New("私聊卡片已删除")
}

func TestGroupOAuthContinuesWithoutPrivateCard(t *testing.T) {
	w, _, _, _, task, msg := artifactDeliveryFixture(t)
	adapter := &unavailablePrivateCard{}
	w.adapter = adapter
	msg.ChatType, msg.RootID = "group", "topic"
	runner := newReplyRunner(w, task, msg)
	runner.stream = &durableReplyStream{worker: w, task: task, stream: adapter}
	runner.oauthCards = map[string]string{"request": "private"}
	runner.reply.consumeInteraction(omaEvent{ID: "request", Type: "agent.custom_tool_use", Name: "RequestOAuth", Input: []byte(`{"kind":"mcp_oauth","mcp_server_name":"catalog"}`)})
	event := omaEvent{Type: "user.custom_tool_result", CustomToolUseID: "request", Content: []byte(`"{\"authorized\":true}"`)}
	if err := runner.writeEvent(t.Context(), event, false); err != nil || adapter.opens != 1 || adapter.recipient.ChatID != msg.ChatID || adapter.recipient.RootID != msg.RootID {
		t.Fatalf("私聊卡片不可用时群聊未续答: %+v %v", adapter.recipient, err)
	}
	if !adapter.continued || adapter.updates != 1 {
		t.Fatal("群聊应先续答，再尝试更新一次私聊卡片")
	}
}

func TestGroupToolOAuthContinuesInOriginalThread(t *testing.T) {
	w, _, _, _, task, msg := artifactDeliveryFixture(t)
	adapter := &groupCardAdapter{}
	w.adapter = adapter
	w.record.Mounts = `{"pairing_oauth_provider":"custom:example"}`
	msg.ChatType = "group"
	msg.RootID = "topic"
	task.scopeKey = "thread:oc_1:topic:actor:actor"
	if allowsPersonalOAuth(w.record, "group", msg.ChatID, "other", task.scopeKey) || allowsPersonalOAuth(w.record, "group", msg.ChatID, msg.UserID, "thread:oc_1:topic") {
		t.Fatal("其他成员或旧群会话能够授权")
	}
	runner := newReplyRunner(w, task, msg)
	runner.stream = &durableReplyStream{worker: w, task: task, stream: adapter}
	view := contracts.Reply{OAuthOrigin: "https://console.example.com", StopValue: &channelActionValue{ChatType: "group"}, Interactions: []contracts.Interaction{{Kind: "oauth", Input: `{"kind":"mcp_oauth","mcp_server_name":"catalog","mcp_server_url":"https://example.com/mcp","parent_call_id":"call","reason":"reauthorization_required"}`, Value: channelActionValue{ChannelID: "channel", SessionID: task.sessionID, ChatType: "group", ToolUseID: "request"}}}}
	if err := runner.detachOAuthCard(t.Context(), &view); err != nil {
		t.Fatal(err)
	}
	if adapter.recipient.UserID != msg.UserID || adapter.recipient.ChatType != "p2p" || adapter.recipient.ChatID != "" || !strings.Contains(adapter.card, "/requests/request") || strings.Contains(adapter.card, "cancel_oauth") || view.StopValue == nil || len(view.Interactions) != 0 || strings.Contains(feishu.Render(view), "open_url") {
		t.Fatalf("工具授权泄露到群或未私发 %+v %+v", adapter, view)
	}
	assertOAuthCardCopy(t, adapter.card, "catalog 授权已失效", "你的 catalog 授权已过期或失效，请重新授权。授权成功后将自动继续处理刚才的消息，无需重新发送。", "重新授权")
	if err := runner.continueAfterOAuth(t.Context(), "request"); err != nil || adapter.recipient.ChatID != msg.ChatID || adapter.recipient.RootID != msg.RootID || adapter.opens != 2 {
		t.Fatalf("续答未回到原群话题 %+v %v", adapter.recipient, err)
	}
}

func TestPairingOAuthDeliveryKeyOnReauthorization(t *testing.T) {
	msg := &channelMessage{Input: &db.ChannelInput{UUID: "input"}}
	seen := make(map[string]bool)
	for index, step := range []struct{ provider, previousCard string }{
		{"custom:docs", ""}, {"custom:calendar", "card1"}, {"custom:docs", "card2"}, {"custom:calendar", "card3"},
	} {
		msg.PairingCard = step.previousCard
		key := pairingOAuthDeliveryKey(msg, step.provider)
		if seen[key] || key == "" {
			t.Fatalf("第 %d 步未获得独立投递键: %q", index+1, key)
		}
		seen[key] = true
		if pairingOAuthDeliveryKey(msg, step.provider) != key {
			t.Fatal("同一步重试时投递键变化")
		}
	}
}

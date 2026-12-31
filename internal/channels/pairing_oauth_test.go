package channels

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/identities"
	"github.com/superduck-ai/open-managed-agents/internal/vaults"
)

func (f *fakeRuntimeStore) ListVaultCredentialsPage(_ context.Context, params db.ListVaultCredentialsPageParams) ([]db.VaultCredential, bool, error) {
	var matches []db.VaultCredential
	for _, cred := range f.credentials {
		if cred.WorkspaceUUID == params.WorkspaceUUID && cred.VaultExternalID == params.VaultExternalID {
			matches = append(matches, cred)
		}
	}
	return matches, false, nil
}

func (f *fakeRuntimeStore) ListActiveVaultCredentialsForVaultIDs(_ context.Context, workspaceUUID string, vaultIDs []string) ([]db.VaultCredential, error) {
	var matches []db.VaultCredential
	for _, cred := range f.credentials {
		if cred.WorkspaceUUID == workspaceUUID && slices.Contains(vaultIDs, cred.VaultExternalID) && cred.ArchivedAt == nil {
			matches = append(matches, cred)
		}
	}
	return matches, nil
}

type activePairingIngress struct{ autoPairingIngress }

func (activePairingIngress) PrepareSelfPairing(context.Context, identities.Ingress) (db.ScopePairingRecord, error) {
	return db.ScopePairingRecord{ExternalID: "direct", Status: "active"}, nil
}

func TestPairingCredentialHidesRefreshURL(t *testing.T) {
	s := &Service{prepareEnvOAuth: func(context.Context, db.VaultCredential) error {
		return &url.Error{Op: "Post", URL: "https://example.com/token?private=value", Err: context.DeadlineExceeded}
	}}
	ready, err := s.pairingCredentialReady(t.Context(), &db.VaultCredential{})
	if ready || !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "example.com") || strings.Contains(err.Error(), "private") {
		t.Fatalf("应保留超时原因并移除刷新地址，得到 %v %v", ready, err)
	}
}

func TestPairingOAuthChecksCredential(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		chatType              string
		prepareErr            error
		updatedDuringDelivery bool
	}{
		{"invalid_grant", "p2p", errors.Join(vaults.ErrEnvOAuthReauthorizationRequired, errors.New("refresh rejected")), false},
		{"missing", "p2p", nil, false},
		{"temporary_failure", "group", context.DeadlineExceeded, false},
		{"reauthorized_during_delivery", "group", vaults.ErrEnvOAuthReauthorizationRequired, true},
		{"usable", "p2p", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeRuntimeStore{}
			w, _ := testWorker(t, store, "")
			w.record.Mounts = `{"pairing_oauth_provider":"custom:example"}`
			w.record.Mode, w.record.ExecutionMode = "pairing", new("pairing")
			w.supervisor.ingress = activePairingIngress{}
			w.supervisor.oauthOrigin = "https://console.example.com"
			w.supervisor.personalVaultLookup = func(_ context.Context, _ db.ChannelRecord, actor string) (string, bool, error) {
				return "vault_" + actor, true, nil
			}
			store.credentials = []db.VaultCredential{{
				UUID: "cred", ExternalID: "vcrd_example", WorkspaceUUID: w.record.WorkspaceUUID, VaultExternalID: "vault_alice", AuthType: "env_oauth", CredentialKey: "TOKEN",
				Auth: []byte(`{"type":"env_oauth","provider":"custom:example","placeholder":"placeholder","secret_name":"TOKEN"}`),
			}}
			if tc.name == "missing" {
				store.credentials = nil
			}
			adapter := &reconnectAdapter{onOpen: func() {
				if tc.updatedDuringDelivery {
					store.credentials[0].SecretVersion++
				}
			}}
			w.adapter = adapter
			var checked []int64
			s := &Service{supervisor: w.supervisor}
			providers := pairingTestProvider{provider: vaults.EnvOAuthProviderSnapshot{ProviderKey: "custom:example", Enabled: true, Configured: true, Name: "Example", DefaultSecretName: "TOKEN", NetworkingType: "unrestricted"}}
			s.WithOAuthProviders(providers, func(_ context.Context, cred db.VaultCredential) error {
				checked = append(checked, cred.SecretVersion)
				if cred.SecretVersion == 0 {
					return tc.prepareErr
				}
				return nil
			}, nil)
			msg := &channelMessage{ChatType: tc.chatType, ChatID: "room", UserID: "alice", MessageID: "one", Content: "查询"}
			if err := w.receiveChannelMessage(t.Context(), msg); err != nil {
				t.Fatal(err)
			}
			w.restoreInputs(t.Context())
			row := store.inputs[store.inputOrder[0]]
			if tc.name == "missing" {
				if len(checked) != 0 || adapter.opens != 1 || row.State != "pairing_wait" {
					t.Fatal("已配对但缺少凭据时应等待首次授权")
				}
				assertOAuthCardCopy(t, adapter.card, "连接 Example", "连接 Example，授权后继续当前操作。", "前往授权")
				return
			}
			wantChecks := []int64{0}
			if tc.updatedDuringDelivery {
				wantChecks = append(wantChecks, 1, 1)
			}
			if !slices.Equal(checked, wantChecks) {
				t.Fatalf("检查的凭据版本 %v，期望 %v", checked, wantChecks)
			}
			if errors.Is(tc.prepareErr, vaults.ErrEnvOAuthReauthorizationRequired) {
				if adapter.opens != 1 || adapter.recipient.UserID != msg.UserID || adapter.recipient.ChatType != "p2p" {
					t.Fatalf("重新授权卡片未私发给原发送者，发卡 %d 次", adapter.opens)
				}
				assertOAuthCardCopy(t, adapter.card, "Example 授权已失效", "你的 Example 授权已过期或失效，请重新授权。授权成功后将自动继续处理刚才的消息，无需重新发送。", "重新授权")
				if !tc.updatedDuringDelivery {
					if row.State != "pairing_wait" || len(adapter.queued) != 0 {
						t.Fatalf("旧凭据导致原消息提前恢复，状态 %s", row.State)
					}
					store.credentials[0].SecretVersion++
					input := db.ChannelPairingResume{ActorID: msg.UserID, PairingID: "direct", ScopeKey: row.ScopeKey, MessageID: msg.MessageID}
					for _, want := range []bool{true, false} {
						if resumed, err := w.resumePairingInput(t.Context(), input); err != nil || resumed != want {
							t.Fatalf("恢复消息 %v，期望 %v，错误 %v", resumed, want, err)
						}
					}
				}
			} else if adapter.opens != 0 {
				t.Fatal("凭据可用或暂时无法刷新时不应发送授权卡")
			}
			if errors.Is(tc.prepareErr, context.DeadlineExceeded) {
				if row.State != "handed_off" || len(adapter.queued) != 0 || len(adapter.texts) != 1 || !strings.Contains(adapter.texts[0], "稍后重发") {
					t.Fatalf("刷新超时未正确提示并结束消息 %s %v", row.State, adapter.texts)
				}
				return
			}
			if !slices.Equal(adapter.queued, []string{msg.MessageID}) {
				t.Fatalf("原消息应只入队一次，实际 %v", adapter.queued)
			}
		})
	}
}

func assertOAuthCardCopy(t *testing.T, card, title, body, button string) {
	t.Helper()
	for _, content := range []string{title, body, button} {
		if !strings.Contains(card, `"content":"`+content+`"`) {
			t.Errorf("授权卡片缺少文案 %q，实际为 %s", content, card)
		}
	}
}

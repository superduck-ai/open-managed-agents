package channels

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/vaults"
)

const demandMounts = `{"personal_oauth_providers":[{"provider":"custom:docs","trigger":"on_demand"}]}`
const mixedMounts = `{"personal_oauth_providers":[{"provider":"custom:docs","trigger":"on_demand"},{"provider":"custom:example","trigger":"pairing"}]}`
const unavailableMounts = `{"personal_oauth_providers":[{"provider":"custom:missing","trigger":"pairing"},{"provider":"custom:docs","trigger":"on_demand"}]}`

type personalOAuthDirectory []vaults.EnvOAuthProviderSnapshot

func (d personalOAuthDirectory) ResolveEnvOAuthProvider(_ context.Context, key string) (vaults.EnvOAuthProviderSnapshot, error) {
	for _, p := range d {
		if p.ProviderKey == key {
			return p, nil
		}
	}
	return vaults.EnvOAuthProviderSnapshot{}, vaults.ErrEnvOAuthProviderUnavailable
}

func (d personalOAuthDirectory) ListProviders(context.Context) ([]vaults.EnvOAuthProviderSnapshot, error) {
	return d, nil
}

func testPairingProvider(key, name string) vaults.EnvOAuthProviderSnapshot {
	return vaults.EnvOAuthProviderSnapshot{
		ProviderKey: key, Name: name, Version: 1, DefaultSecretName: strings.ToUpper(name) + "_TOKEN", NetworkingType: "unrestricted", Enabled: true, Configured: true,
		AuthorizeEndpoint: "https://example.com/authorize", TokenEndpoint: "https://example.com/token", ClientID: name, TokenEndpointAuthMethod: "client_secret_post", TokenEndpointEncoding: "json",
	}
}

func TestPersonalOAuthMutation(t *testing.T) {
	for _, tc := range []struct {
		name, previous, body, mode, execution string
		want                                  []personalOAuthProvider
	}{
		{"空标识", "", `[{"trigger":"pairing"}]`, "pairing", "pairing", nil},
		{"重复", "", `[{"provider":"custom:docs","trigger":"pairing"},{"provider":"custom:docs","trigger":"on_demand"}]`, "pairing", "pairing", nil},
		{"授权时机", "", `[{"provider":"custom:docs","trigger":"other"}]`, "pairing", "pairing", nil},
		{"首次授权变量冲突", "", `[{"provider":"custom:a","trigger":"pairing"},{"provider":"custom:same","trigger":"pairing"}]`, "pairing", "pairing", nil},
		{"新增项与保留项变量冲突", `{"pairing_oauth_provider":"custom:a"}`, `[{"provider":"custom:same","trigger":"pairing"},{"provider":"custom:a","trigger":"pairing"}]`, "pairing", "pairing", nil},
		{"修改不可用客户端的时机", unavailableMounts, `[{"provider":"custom:missing","trigger":"on_demand"}]`, "pairing", "pairing", nil},
		{"多个首次授权", "", `[{"provider":"custom:b","trigger":"pairing"},{"provider":"custom:docs","trigger":"on_demand"},{"provider":"custom:a","trigger":"pairing"}]`, "pairing", "pairing", []personalOAuthProvider{{"custom:b", "pairing"}, {"custom:docs", "on_demand"}, {"custom:a", "pairing"}}},
		{"兼容字段必须匹配首项", "", `{"personal_oauth_providers":[{"provider":"custom:a","trigger":"pairing"},{"provider":"custom:b","trigger":"pairing"}],"pairing_oauth_provider":"custom:b"}`, "pairing", "pairing", nil},
		{"客户端不可用", "", `[{"provider":"custom:missing","trigger":"on_demand"}]`, "pairing", "pairing", nil},
		{"开放模式", "", demandMounts, "open", "pairing", nil},
		{"固定身份", "", demandMounts, "pairing", "fixed", nil},
		{"冲突", "", `{"personal_oauth_providers":[],"pairing_oauth_provider":"custom:docs"}`, "pairing", "pairing", nil},
		{"清空", mixedMounts, `[]`, "pairing", "pairing", []personalOAuthProvider{}},
		{"同时清空兼容字段与列表", mixedMounts, `{"personal_oauth_providers":[],"pairing_oauth_provider":""}`, "pairing", "pairing", []personalOAuthProvider{}},
		{"省略两字段保留列表", mixedMounts, `{}`, "pairing", "pairing", []personalOAuthProvider{{"custom:docs", "on_demand"}, {"custom:example", "pairing"}}},
		{"保留不可用首次项删除按需项", unavailableMounts, `[{"provider":"custom:missing","trigger":"pairing"}]`, "pairing", "pairing", []personalOAuthProvider{{"custom:missing", "pairing"}}},
		{"保留不可用首次项新增按需项", unavailableMounts, `[{"provider":"custom:b","trigger":"on_demand"},{"provider":"custom:missing","trigger":"pairing"}]`, "pairing", "pairing", []personalOAuthProvider{{"custom:b", "on_demand"}, {"custom:missing", "pairing"}}},
		{"旧记录", `{"pairing_oauth_provider":"custom:a"}`, `{}`, "pairing", "pairing", []personalOAuthProvider{{"custom:a", "pairing"}}},
		{"旧字段更新", mixedMounts, `{"pairing_oauth_provider":"custom:b"}`, "pairing", "pairing", []personalOAuthProvider{{"custom:docs", "on_demand"}, {"custom:b", "pairing"}}},
		{"旧字段清空", mixedMounts, `{"pairing_oauth_provider":""}`, "pairing", "pairing", []personalOAuthProvider{{"custom:docs", "on_demand"}}},
		{"去除输入空白", "", `[{"provider":" custom:docs ","trigger":"on_demand"}]`, "pairing", "pairing", []personalOAuthProvider{{"custom:docs", "on_demand"}}},
		{"仅按需", "", demandMounts, "pairing", "pairing", []personalOAuthProvider{{"custom:docs", "on_demand"}}},
		{"混合", "", mixedMounts, "pairing", "pairing", []personalOAuthProvider{{"custom:docs", "on_demand"}, {"custom:example", "pairing"}}},
		{"多按需", "", `[{"provider":"custom:a","trigger":"on_demand"},{"provider":"custom:b","trigger":"on_demand"}]`, "pairing", "pairing", []personalOAuthProvider{{"custom:a", "on_demand"}, {"custom:b", "on_demand"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if body[0] == '[' {
				body = `{"personal_oauth_providers":` + body + `}`
			}
			var input channelMutation
			if err := json.Unmarshal([]byte(body), &input); err != nil {
				t.Fatal(err)
			}
			supervisor := &runtimeSupervisor{oauthDirectory: personalOAuthDirectory{
				testPairingProvider("custom:a", "a"),
				testPairingProvider("custom:same", "a"),
				testPairingProvider("custom:b", "b"),
				testPairingProvider("custom:docs", "docs"),
				testPairingProvider("custom:example", "example"),
			}}
			s := testLocalService(&fakeLocalStore{}, nil, supervisor, nil)
			record := db.ChannelRecord{Mode: tc.mode, ExecutionMode: &tc.execution, Mounts: tc.previous}
			err := s.applyChannelMounts(t.Context(), auth.Principal{}, &record, input)
			if tc.want == nil {
				if err == nil || record.Mounts != tc.previous {
					t.Fatalf("无效配置被保存 %s %v", record.Mounts, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			view := channelMountView(record)
			got := view["personal_oauth_providers"].([]personalOAuthProvider)
			if got == nil || !slices.Equal(got, tc.want) || view["pairing_oauth_provider"] != pairingOAuthKey(tc.want) {
				t.Fatalf("回显错误 %v", view)
			}
		})
	}
}

func TestRetainedDisabledPairingProvider(t *testing.T) {
	disabled := testPairingProvider("custom:disabled", "shared")
	disabled.Enabled = false
	s := &localService{runtime: &runtimeSupervisor{oauthDirectory: personalOAuthDirectory{
		disabled,
		testPairingProvider("custom:conflict", "shared"),
		testPairingProvider("custom:other", "other"),
	}}}
	first := personalOAuthProvider{"custom:disabled", "pairing"}
	demand := personalOAuthProvider{"custom:conflict", "on_demand"}
	conflict := personalOAuthProvider{"custom:conflict", "pairing"}
	other := personalOAuthProvider{"custom:other", "pairing"}
	existing := []personalOAuthProvider{first, demand}
	for _, tc := range []struct {
		name  string
		items []personalOAuthProvider
		want  error
	}{
		{"按需改为首次时与停用项冲突", []personalOAuthProvider{first, conflict}, errPairingOAuthSecretConflict},
		{"停用项不可修改时机", []personalOAuthProvider{{first.Provider, "on_demand"}}, vaults.ErrEnvOAuthProviderUnavailable},
		{"删除按需项", []personalOAuthProvider{first}, nil},
		{"调整顺序", []personalOAuthProvider{demand, first}, nil},
		{"新增不同变量的首次项", []personalOAuthProvider{other, first}, nil},
		{"替换掉停用项可复用变量名", []personalOAuthProvider{conflict}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := s.validatePersonalOAuth(t.Context(), tc.items, existing); !errors.Is(err, tc.want) {
				t.Fatalf("得到 %v，期望 %v", err, tc.want)
			}
		})
	}
}

func TestRemovedOAuthProviderInvalidatesCard(t *testing.T) {
	ch := db.ChannelRecord{ExternalID: "ch", Enabled: true, BindingStatus: "bound", Mounts: mixedMounts}
	store := &fakeLocalStore{records: []db.ChannelRecord{ch}}
	s := Service{local: testLocalService(store, nil, nil, nil)}
	scope := OAuthContext{Channel: ch}
	event := db.SessionEvent{EventType: "agent.custom_tool_use", Payload: []byte(`{"name":"RequestOAuth","input":{"kind":"env_oauth","provider":"custom:docs","secret_name":"DOCS_TOKEN","parent_call_id":"call","reason":"missing"}}`)}
	store.records[0].Mounts = `{"pairing_oauth_provider":"custom:example"}`
	if _, err := s.oauthTarget(t.Context(), scope, event, nil, false); !errors.Is(err, errOAuthProviderNotAllowed) {
		t.Fatalf("旧卡片未失效 %v", err)
	}
	access, err := s.channelOAuthAccess(t.Context(), "", "", "ch")
	if err != nil || !access.ReuseExisting || !slices.Equal(access.Providers, []string{"custom:example"}) {
		t.Fatalf("移除客户端影响凭据复用或发卡范围 %v %v", access, err)
	}
	store.records[0].Mounts = mixedMounts
	access, err = s.channelOAuthAccess(t.Context(), "", "", "ch")
	if err != nil || !slices.Equal(access.Providers, []string{"custom:docs", "custom:example"}) {
		t.Fatalf("未实时读取渠道客户端 %v %v", access, err)
	}
	store.records[0].Enabled = false
	if access, err = s.channelOAuthAccess(t.Context(), "", "", "ch"); err != nil || len(access.Providers) != 0 || access.ReuseExisting || !access.Restricted {
		t.Fatalf("停用渠道仍允许授权 %v %v", access, err)
	}
}

func TestDemandOAuthDoesNotBlockIngress(t *testing.T) {
	for _, kind := range []string{"p2p", "group"} {
		w, _ := testWorker(t, &fakeRuntimeStore{}, "")
		w.supervisor.ingress = autoPairingIngress{}
		w.record.Mounts = demandMounts
		w.record.Mode, w.record.ExecutionMode = "pairing", new("pairing")
		adapter := &reconnectAdapter{}
		w.adapter = adapter
		msg := &channelMessage{ChatID: "room", UserID: "alice", ChatType: kind, MessageID: "one", Content: "hello"}
		key, err := w.messageScopeKey(t.Context(), msg)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.receiveChannelMessage(t.Context(), msg); err != nil || !slices.Equal(adapter.queued, []string{"one"}) || adapter.opens != 0 {
			t.Fatalf("按需授权拦截了消息 %v %v", err, adapter.queued)
		}
		w.record.Mounts = mixedMounts
		if next, err := w.messageScopeKey(t.Context(), msg); err != nil || key != next {
			t.Fatalf("会话作用域改变 %q %q %v", key, next, err)
		}
	}
}

func TestPairingCardBoundToCurrentStep(t *testing.T) {
	mounts := parseChannelMounts(`{"personal_oauth_providers":[{"provider":"custom:a","trigger":"pairing"},{"provider":"custom:docs","trigger":"on_demand"},{"provider":"custom:b","trigger":"pairing"}]}`)
	for _, tc := range []struct {
		waiting, requested string
		allowed            bool
	}{
		{"custom:b", "custom:a", false},
		{"custom:b", "", false},
		{"custom:docs", "custom:docs", false},
		{"custom:removed", "custom:removed", false},
		{"custom:a", "", true},
		{"custom:b", "custom:b", true},
	} {
		receipt := pairingOAuthReceipt{Provider: tc.waiting}
		if receipt.matches(mounts, tc.requested) != tc.allowed {
			t.Errorf("等待 %q 时请求 %q，期望允许 %t", tc.waiting, tc.requested, tc.allowed)
		}
	}
}

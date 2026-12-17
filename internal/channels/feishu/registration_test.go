package feishu

import (
	"slices"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
)

func TestRegistrationAddonsSeparateCallbacks(t *testing.T) {
	options := registrationOptions(&contracts.RegistrationOptions{Name: "验收机器人"})
	if options.Source != "open-managed-agents" || options.AppPreset.Name != "验收机器人" {
		t.Fatal("飞书应用注册预置不完整")
	}
	addons := options.Addons
	if !slices.Contains(addons.Scopes.Tenant, "application:application:patch") || !slices.Contains(addons.Scopes.Tenant, "application:application:self_manage") {
		t.Fatal("应用权限预置缺失")
	}
	if slices.Contains(addons.Scopes.Tenant, "contact:user.basic_profile:readonly") || slices.Contains(addons.Scopes.Tenant, "contact:contact.base:readonly") {
		t.Fatal("渠道无需申请平台姓名查询权限")
	}
	if slices.Contains(addons.Events.Items.Tenant, "card.action.trigger") {
		t.Fatal("card.action.trigger 不应放在事件订阅里")
	}
	if !slices.Contains(addons.Callbacks.Items, "card.action.trigger") {
		t.Fatal("card.action.trigger 应注册为回调")
	}
	if !slices.Contains(addons.Events.Items.Tenant, "im.message.receive_v1") {
		t.Fatal("消息事件订阅缺失")
	}
	if !slices.Contains(addons.Events.Items.Tenant, "application.bot.menu_v6") {
		t.Fatal("机器人菜单事件订阅缺失")
	}
}

func TestActorCheckUsesLoginOnly(t *testing.T) {
	provider := (&Adapter{Config: Config{AppID: "cli_test"}}).OAuthProvider()
	if provider.Scope != "" || provider.ClientID != "cli_test" {
		t.Fatalf("操作者核验应仅使用当前应用登录，实际 scope=%q", provider.Scope)
	}
	user := registrationOptions(&contracts.RegistrationOptions{Name: "验收机器人"}).Addons.Scopes.User
	if !slices.Equal(user, []string{"offline_access"}) {
		t.Fatalf("个人连接仅需离线授权，实际 %v", user)
	}
}

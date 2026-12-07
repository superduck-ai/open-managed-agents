package codesessions

import (
	"errors"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/vaults"
)

func TestSandboxOAuthRequiresInteractiveDelivery(t *testing.T) {
	service := &Service{}
	input := OAuthRequest{Kind: "env_oauth", ParentCallID: "bash-call", Provider: "custom:catalog", SecretName: "CATALOG_TOKEN", Reason: "missing"}
	_, err := service.RequestSandboxOAuth(t.Context(), db.CodeSession{}, input)
	if !errors.Is(err, errInteractiveToolOAuthUnavailable) {
		t.Fatalf("普通会话应直接返回认证失败，实际错误：%v", err)
	}
}

func TestOAuthRequestValidation(t *testing.T) {
	for _, input := range []OAuthRequest{
		{},
		{Kind: "env_oauth", Provider: "custom:catalog", SecretName: "CATALOG_TOKEN", Reason: "missing"},
		{Kind: "env_oauth", ParentCallID: "call", Provider: "custom:catalog", Reason: "missing"},
		{Kind: "mcp_oauth", ParentCallID: "call", MCPServerName: "notion", MCPServerURL: "https://user:secret@example.com/mcp", Reason: "missing"},
		{Kind: "mcp_oauth", ParentCallID: "call", MCPServerName: "notion", MCPServerURL: "https://example.com/mcp", Reason: "forbidden"},
	} {
		if err := input.Validate(); err == nil {
			t.Fatalf("应拒绝无效授权需求：%+v", input)
		}
	}
	for _, input := range []OAuthRequest{
		{Kind: "env_oauth", ParentCallID: "bash-call", TargetHost: "catalog.example", SecretName: "CATALOG_TOKEN", Reason: "missing"},
		{Kind: "env_oauth", ParentCallID: "bash-call", Provider: "custom:catalog", SecretName: "CATALOG_TOKEN", Reason: "missing"},
		{Kind: "mcp_oauth", ParentCallID: "mcp-call", MCPServerName: "notion", MCPServerURL: "https://mcp.notion.com/mcp", Reason: "reauthorization_required"},
	} {
		if err := input.Validate(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestInlineOAuthProviderNameUsesCharacterLimit(t *testing.T) {
	request := OAuthRequest{
		Kind: "env_oauth", Provider: vaults.EnvOAuthProviderInline, SecretName: "CATALOG_TOKEN",
		ParentCallID: "bash-call", Reason: "reauthorization_required",
		ProviderName: strings.Repeat("授", vaults.EnvOAuthInlineNameMaxRunes+1),
	}
	if err := request.Validate(); err == nil {
		t.Fatal("超过字符限制的名称校验通过")
	}
	request.ProviderName = strings.Repeat("授", vaults.EnvOAuthInlineNameMaxRunes)
	if err := request.Validate(); err != nil {
		t.Fatalf("合法的中文 OAuth 名称不能重新授权：%v", err)
	}
}

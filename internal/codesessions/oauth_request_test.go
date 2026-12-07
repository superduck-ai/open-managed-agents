package codesessions

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/vaults"
)

func TestResumeToolOAuthRequiresEligibilityBeforeAndAfterWaiting(t *testing.T) {
	for _, tc := range []struct {
		name       string
		before     bool
		after      bool
		wantWaited bool
		wantDenied bool
	}{
		{name: "恢复前已停用", wantDenied: true},
		{name: "等待期间停用", before: true, wantWaited: true, wantDenied: true},
		{name: "等待期间保持可用", before: true, after: true, wantWaited: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			available, waited := tc.before, false
			service := &Service{}
			service.WithToolOAuthAvailability(func(context.Context, db.CodeSession) bool { return available })
			handler := Handler{
				service: service,
				oauthCredentials: func(context.Context, db.CodeSession, OAuthRequest, func(context.Context, db.VaultCredential) error) (json.RawMessage, error) {
					waited, available = true, tc.after
					return json.RawMessage("{\"authorized\":true}"), nil
				},
			}
			result, err := handler.resumeToolOAuth(t.Context(), db.CodeSession{}, OAuthRequest{})
			if waited != tc.wantWaited || errors.Is(err, errInteractiveToolOAuthUnavailable) != tc.wantDenied ||
				(len(result) == 0) != tc.wantDenied || (!tc.wantDenied && err != nil) {
				t.Fatalf("授权恢复结果与当前资格不符，等待：%t，结果：%s，错误：%v", waited, result, err)
			}
		})
	}
}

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

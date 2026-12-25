package environments

import (
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/vaults"
)

func TestFilterPendingEnvOAuthByConfiguredEnv(t *testing.T) {
	candidates := []vaults.PendingEnvOAuthCandidate{
		{ProviderKey: "builtin:feishu", SecretName: "LARKSUITE_CLI_USER_ACCESS_TOKEN"},
		{ProviderKey: "custom:gitlab", SecretName: "GITLAB_TOKEN"},
		{ProviderKey: "custom:notion", SecretName: "NOTION_TOKEN"},
	}
	configured := map[string]string{
		"GITLAB_TOKEN": "explicit-token",
		"NOTION_TOKEN": "",
	}
	got := filterPendingEnvOAuthByConfiguredEnv(candidates, configured)
	if len(got) != 2 || got[0].SecretName != "LARKSUITE_CLI_USER_ACCESS_TOKEN" || got[1].SecretName != "NOTION_TOKEN" {
		t.Fatalf("filtered = %+v", got)
	}
}

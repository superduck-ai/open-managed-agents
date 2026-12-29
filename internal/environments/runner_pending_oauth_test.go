package environments

import (
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/vaults"
)

func TestFilterPendingEnvOAuthByConfiguredEnv(t *testing.T) {
	candidates := []vaults.EnvOAuthProviderSnapshot{
		{ProviderKey: "builtin:feishu", DefaultSecretName: "LARKSUITE_CLI_USER_ACCESS_TOKEN"},
		{ProviderKey: "custom:gitlab", DefaultSecretName: "GITLAB_TOKEN"},
		{ProviderKey: "custom:notion", DefaultSecretName: "NOTION_TOKEN"},
	}
	configured := map[string]string{
		"GITLAB_TOKEN": "explicit-token",
		"NOTION_TOKEN": "",
	}
	got := filterPendingEnvOAuthByConfiguredEnv(candidates, configured)
	if len(got) != 2 || got[0].DefaultSecretName != "LARKSUITE_CLI_USER_ACCESS_TOKEN" || got[1].DefaultSecretName != "NOTION_TOKEN" {
		t.Fatalf("filtered = %+v", got)
	}
}

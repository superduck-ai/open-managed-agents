package db

import (
	"testing"

	"github.com/superduck-ai/yourbatis"
)

func TestConsoleSearchMapperBindings(t *testing.T) {
	params := consoleSearchQueryParams{
		WorkspaceUUID:           "workspace-uuid",
		Terms:                   []string{"alpha", "beta"},
		PerTypeLimit:            10,
		IncludeAgents:           true,
		IncludeSessions:         true,
		IncludeDeployments:      true,
		IncludeEnvironments:     true,
		IncludeMemoryStores:     true,
		IncludeCredentialVaults: true,
		IncludeMCPServers:       true,
		IncludeFiles:            true,
		IncludeSkills:           true,
	}
	wantArgs := []string{
		"params.IncludeAgents", "params.WorkspaceUUID", "term", "term", "term", "term", "params.PerTypeLimit",
		"params.IncludeSessions", "params.WorkspaceUUID", "term", "term", "term", "term", "params.PerTypeLimit",
		"params.IncludeDeployments", "params.WorkspaceUUID", "term", "term", "term", "term", "params.PerTypeLimit",
		"params.IncludeEnvironments", "params.WorkspaceUUID", "term", "term", "term", "term", "params.PerTypeLimit",
		"params.IncludeMemoryStores", "params.WorkspaceUUID", "term", "term", "term", "term", "params.PerTypeLimit",
		"params.IncludeCredentialVaults", "params.WorkspaceUUID", "term", "term", "term", "term", "params.PerTypeLimit",
		"params.IncludeMCPServers", "params.WorkspaceUUID", "term", "term", "term", "term", "params.PerTypeLimit",
		"params.IncludeFiles", "params.WorkspaceUUID", "term", "term", "term", "term", "params.PerTypeLimit",
		"params.IncludeSkills", "term", "term", "term", "term", "params.PerTypeLimit",
		"params.IncludeSkills", "params.WorkspaceUUID", "term", "term", "term", "term", "params.PerTypeLimit",
		"params.PerTypeLimit",
	}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         consoleSearchMapperSearchWorkspaceResourcesStatement,
		bound:             buildConsoleSearchMapperSearchWorkspaceResources(yourbatis.DialectPostgres, params),
		wantID:            "ConsoleSearchMapper.SearchWorkspaceResources",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: wantArgs,
		wantSQLFragments: []string{
			"FROM agents",
			"FROM sessions",
			"FROM deployments",
			"FROM environments",
			"FROM memory_stores",
			"FROM vaults",
			"FROM mcp_servers",
			"FROM files",
			"FROM builtin_skills",
			"AND listed",
			"FROM skills",
			"UNION ALL",
			"workspace_uuid =",
			"deleted_at IS NULL",
			"latest_version IS NOT NULL",
			"LIMIT",
		},
	})
}

func TestConsoleSearchHelpers(t *testing.T) {
	terms := consoleSearchTerms("  Alpha   beta ALPHA one two three four ")
	if len(terms) != maxConsoleSearchTerms {
		t.Fatalf("len(terms) = %d, want %d: %v", len(terms), maxConsoleSearchTerms, terms)
	}
	if terms[0] != "alpha" || terms[1] != "beta" {
		t.Fatalf("unexpected terms: %v", terms)
	}
	allFlags := consoleSearchTypeFlags(nil)
	if !allFlags.agents || !allFlags.sessions || !allFlags.skills || !allFlags.files {
		t.Fatalf("expected all flags enabled by default: %+v", allFlags)
	}
	onlyEnv := consoleSearchTypeFlags([]string{ConsoleSearchTypeEnvironments})
	if !onlyEnv.environments || onlyEnv.agents || onlyEnv.sessions {
		t.Fatalf("unexpected filtered flags: %+v", onlyEnv)
	}
}

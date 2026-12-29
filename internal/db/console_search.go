package db

import (
	"context"
	"strings"
)

const (
	ConsoleSearchTypeAgents           = "agents"
	ConsoleSearchTypeSessions         = "sessions"
	ConsoleSearchTypeDeployments      = "deployments"
	ConsoleSearchTypeEnvironments     = "environments"
	ConsoleSearchTypeMemoryStores     = "memory-stores"
	ConsoleSearchTypeCredentialVaults = "credential-vaults"
	ConsoleSearchTypeMCPServers       = "mcp-servers"
	ConsoleSearchTypeFiles            = "files"
	ConsoleSearchTypeSkills           = "skills"

	defaultConsoleSearchPerTypeLimit = 10
	maxConsoleSearchPerTypeLimit     = 25
	maxConsoleSearchTerms            = 5
)

type ConsoleSearchResult struct {
	Type string
	ID   string
	Name string
}

type ConsoleSearchParams struct {
	WorkspaceUUID string
	Query         string
	Types         []string
	PerTypeLimit  int
}

func (d *DB) SearchConsoleWorkspaceResources(ctx context.Context, params ConsoleSearchParams) ([]ConsoleSearchResult, error) {
	if params.WorkspaceUUID == "" {
		return []ConsoleSearchResult{}, nil
	}
	terms := consoleSearchTerms(params.Query)
	include := consoleSearchTypeFlags(params.Types)
	if len(terms) == 0 && len(params.Types) == 0 {
		return []ConsoleSearchResult{}, nil
	}
	if !include.any() {
		return []ConsoleSearchResult{}, nil
	}
	limit := params.PerTypeLimit
	if limit <= 0 {
		limit = defaultConsoleSearchPerTypeLimit
	}
	if limit > maxConsoleSearchPerTypeLimit {
		limit = maxConsoleSearchPerTypeLimit
	}
	rows, err := NewConsoleSearchMapper(d.mapperDB).SearchWorkspaceResources(ctx, consoleSearchQueryParams{
		WorkspaceUUID:           params.WorkspaceUUID,
		Terms:                   terms,
		PerTypeLimit:            limit,
		IncludeAgents:           include.agents,
		IncludeSessions:         include.sessions,
		IncludeDeployments:      include.deployments,
		IncludeEnvironments:     include.environments,
		IncludeMemoryStores:     include.memoryStores,
		IncludeCredentialVaults: include.credentialVaults,
		IncludeMCPServers:       include.mcpServers,
		IncludeFiles:            include.files,
		IncludeSkills:           include.skills,
	})
	if err != nil {
		return nil, err
	}
	results := make([]ConsoleSearchResult, 0, len(rows))
	for _, row := range rows {
		results = append(results, ConsoleSearchResult{
			Type: row.ResourceType,
			ID:   row.ExternalID,
			Name: row.DisplayName,
		})
	}
	return results, nil
}

type consoleSearchTypeSelection struct {
	agents           bool
	sessions         bool
	deployments      bool
	environments     bool
	memoryStores     bool
	credentialVaults bool
	mcpServers       bool
	files            bool
	skills           bool
}

func (s consoleSearchTypeSelection) any() bool {
	return s.agents || s.sessions || s.deployments || s.environments ||
		s.memoryStores || s.credentialVaults || s.mcpServers || s.files || s.skills
}

func consoleSearchTypeFlags(types []string) consoleSearchTypeSelection {
	if len(types) == 0 {
		return consoleSearchTypeSelection{
			agents:           true,
			sessions:         true,
			deployments:      true,
			environments:     true,
			memoryStores:     true,
			credentialVaults: true,
			mcpServers:       true,
			files:            true,
			skills:           true,
		}
	}
	var selection consoleSearchTypeSelection
	for _, kind := range types {
		switch kind {
		case ConsoleSearchTypeAgents:
			selection.agents = true
		case ConsoleSearchTypeSessions:
			selection.sessions = true
		case ConsoleSearchTypeDeployments:
			selection.deployments = true
		case ConsoleSearchTypeEnvironments:
			selection.environments = true
		case ConsoleSearchTypeMemoryStores:
			selection.memoryStores = true
		case ConsoleSearchTypeCredentialVaults:
			selection.credentialVaults = true
		case ConsoleSearchTypeMCPServers:
			selection.mcpServers = true
		case ConsoleSearchTypeFiles:
			selection.files = true
		case ConsoleSearchTypeSkills:
			selection.skills = true
		}
	}
	return selection
}

func consoleSearchTerms(query string) []string {
	fields := strings.Fields(strings.ToLower(query))
	if len(fields) == 0 {
		return nil
	}
	terms := uniqueNonEmptyStrings(fields)
	if len(terms) > maxConsoleSearchTerms {
		return terms[:maxConsoleSearchTerms]
	}
	return terms
}

func uniqueNonEmptyStrings(values []string) []string {
	unique := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		unique = append(unique, value)
	}
	return unique
}

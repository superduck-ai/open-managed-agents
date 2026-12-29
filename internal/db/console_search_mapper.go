package db

import "context"

//go:generate go tool sqlmapgen -dir $PWD -mapper ConsoleSearchMapper -sql ./console_search_mapper.xml -out ./console_search_mapper.sqlmap.gen.go -dialect postgres

type ConsoleSearchMapper interface {
	SearchWorkspaceResources(ctx context.Context, params consoleSearchQueryParams) ([]consoleSearchRow, error)
}

type consoleSearchQueryParams struct {
	WorkspaceUUID           string
	Terms                   []string
	PerTypeLimit            int
	IncludeAgents           bool
	IncludeSessions         bool
	IncludeDeployments      bool
	IncludeEnvironments     bool
	IncludeMemoryStores     bool
	IncludeCredentialVaults bool
	IncludeMCPServers       bool
	IncludeFiles            bool
	IncludeSkills           bool
}

type consoleSearchRow struct {
	ResourceType string `db:"resource_type"`
	ExternalID   string `db:"external_id"`
	DisplayName  string `db:"display_name"`
}

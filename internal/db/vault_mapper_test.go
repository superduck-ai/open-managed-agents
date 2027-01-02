package db

import (
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestVaultMapperBuilders(t *testing.T) {
	createdAt := time.Date(2026, time.August, 5, 9, 0, 0, 0, time.UTC)
	cursor := &VaultPageCursor{CreatedAt: createdAt, UUID: "22222222-2222-4222-8222-222222222222"}

	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         vaultMapperFindByExternalIDStatement,
		bound:             buildVaultMapperFindByExternalID(yourbatis.DialectPostgres, "workspace", "vault_a"),
		wantID:            "VaultMapper.FindByExternalID",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"workspaceUUID", "externalID"},
		wantSQLFragments:  []string{"workspace_uuid = $1", "external_id = $2", "NOT EXISTS ( SELECT 1 FROM channel_user_vaults cuv"},
	})

	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         vaultMapperFindPersonalChannelByExternalIDStatement,
		bound:             buildVaultMapperFindPersonalChannelByExternalID(yourbatis.DialectPostgres, "workspace", "vault_personal"),
		wantID:            "VaultMapper.FindPersonalChannelByExternalID",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"workspaceUUID", "externalID"},
		wantSQLFragments:  []string{"workspace_uuid = $1", "external_id = $2", "EXISTS ( SELECT 1 FROM channel_user_vaults cuv"},
	})

	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         vaultMapperListActiveByExternalIDsStatement,
		bound:             buildVaultMapperListActiveByExternalIDs(yourbatis.DialectPostgres, "workspace", []string{"vault_a", "vault_b"}),
		wantID:            "VaultMapper.ListActiveByExternalIDs",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"workspaceUUID", "externalID", "externalID"},
		wantSQLFragments:  []string{"workspace_uuid = $1", "external_id IN ( $2 , $3 )", "archived_at IS NULL", "ORDER BY external_id"},
	})

	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         vaultMapperFindByIdentifierStatement,
		bound:             buildVaultMapperFindByIdentifier(yourbatis.DialectPostgres, "workspace", "vault_test", "vault-uuid"),
		wantID:            "VaultMapper.FindByIdentifier",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"workspaceUUID", "identifier", "vaultUUID"},
		wantSQLFragments:  []string{"workspace_uuid = $1", "external_id = $2", "OR uuid = $3", "NOT EXISTS ( SELECT 1 FROM channel_user_vaults cuv"},
	})

	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: vaultMapperUpdateByExternalIDStatement,
		bound: buildVaultMapperUpdateByExternalID(yourbatis.DialectPostgres, updateVaultParams{
			WorkspaceUUID: "workspace", ExternalID: "vault_a", DisplayName: "Updated", Metadata: []byte(`{}`), UpdatedAt: createdAt,
		}),
		wantID:            "VaultMapper.UpdateByExternalID",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.DisplayName", "params.Metadata", "params.UpdatedAt", "params.WorkspaceUUID", "params.ExternalID"},
		wantSQLFragments:  []string{"workspace_uuid = $4", "external_id = $5", "NOT EXISTS ( SELECT 1 FROM channel_user_vaults cuv"},
	})

	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         vaultMapperArchiveByExternalIDStatement,
		bound:             buildVaultMapperArchiveByExternalID(yourbatis.DialectPostgres, "workspace", "vault_a"),
		wantID:            "VaultMapper.ArchiveByExternalID",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"workspaceUUID", "externalID"},
		wantSQLFragments:  []string{"workspace_uuid = $1", "external_id = $2", "NOT EXISTS ( SELECT 1 FROM channel_user_vaults cuv"},
	})

	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         vaultMapperFindUUIDForUpdateStatement,
		bound:             buildVaultMapperFindUUIDForUpdate(yourbatis.DialectPostgres, "workspace", "vault_a"),
		wantID:            "VaultMapper.FindUUIDForUpdate",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"workspaceUUID", "externalID"},
		wantSQLFragments:  []string{"workspace_uuid = $1", "external_id = $2", "NOT EXISTS ( SELECT 1 FROM channel_user_vaults cuv", "FOR UPDATE"},
	})

	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: vaultMapperListPageStatement,
		bound: buildVaultMapperListPage(yourbatis.DialectPostgres, listVaultsMapperParams{
			WorkspaceUUID: "workspace", Limit: 21, Cursor: cursor,
		}),
		wantID:            "VaultMapper.ListPage",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"params.WorkspaceUUID", "params.Cursor.CreatedAt", "params.Cursor.UUID", "params.WorkspaceUUID", "params.Cursor.UUID", "params.Cursor.CreatedAt", "params.Limit"},
		wantSQLFragments:  []string{"NOT EXISTS ( SELECT 1 FROM channel_user_vaults cuv", "archived_at IS NULL", "(created_at, uuid) < ($2, $3)", "EXISTS ( SELECT 1 FROM vaults AS cursor_vault", "cursor_vault.workspace_uuid = $4", "cursor_vault.uuid = $5", "cursor_vault.created_at = $6", "NOT EXISTS ( SELECT 1 FROM channel_user_vaults cursor_cuv", "LIMIT $7"},
	})
	withoutCursor := buildVaultMapperListPage(yourbatis.DialectPostgres, listVaultsMapperParams{
		WorkspaceUUID: "workspace", Limit: 21, IncludeArchived: true,
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         vaultMapperListPageStatement,
		bound:             withoutCursor,
		wantID:            "VaultMapper.ListPage",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"params.WorkspaceUUID", "params.Limit"},
		wantSQLFragments:  []string{"workspace_uuid = $1", "deleted_at IS NULL", "NOT EXISTS ( SELECT 1 FROM channel_user_vaults cuv", "LIMIT $2"},
	})
	if strings.Contains(withoutCursor.SQL, "cursor_vault") || strings.Contains(withoutCursor.SQL, "archived_at IS NULL") {
		t.Fatal("first include-archived page retained a cursor or archive predicate")
	}
}

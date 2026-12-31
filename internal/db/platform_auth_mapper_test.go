package db

import (
	"testing"

	"github.com/superduck-ai/yourbatis"
)

func TestPlatformAuthMapperBuilders(t *testing.T) {
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: platformAuthUserMapperFindContextByEmailStatement,
		bound:     buildPlatformAuthUserMapperFindContextByEmail(yourbatis.DialectPostgres, "verified@example.com"),
		wantID:    "PlatformAuthUserMapper.FindContextByEmail", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"email"},
		wantSQLFragments:  []string{"LOWER(u.email) = LOWER($1)", "ORDER BY u.registration_identity DESC"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: platformAuthUserMapperFindActiveByEmailStatement,
		bound:     buildPlatformAuthUserMapperFindActiveByEmail(yourbatis.DialectPostgres, "org", "verified@example.com"),
		wantID:    "PlatformAuthUserMapper.FindActiveByEmail", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"organizationUUID", "email"},
		wantSQLFragments:  []string{"u.organization_uuid = $1", "LOWER(u.email) = LOWER($2)", "u.deleted_at IS NULL"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: consoleUserMapperListBootstrapOrganizationsByEmailStatement,
		bound:     buildConsoleUserMapperListBootstrapOrganizationsByEmail(yourbatis.DialectPostgres, "verified@example.com"),
		wantID:    "ConsoleUserMapper.ListBootstrapOrganizationsByEmail", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"email"},
		wantSQLFragments:  []string{"u.uuid AS user_uuid", "u.external_id AS user_external_id", "u.deleted_at IS NULL"},
	})
	userUUID := "22222222-2222-4222-8222-222222222222"
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: platformAuthUserMapperResolveSessionIdentityStatement,
		bound: buildPlatformAuthUserMapperResolveSessionIdentity(
			yourbatis.DialectPostgres,
			"11111111-1111-4111-8111-111111111111",
			"user_test",
			&userUUID,
		),
		wantID:   "PlatformAuthUserMapper.ResolveSessionIdentity",
		wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{
			"organizationUUID", "userID", "userUUID", "userID",
		},
		wantSQLFragments: []string{
			"u.organization_uuid = $1", "u.external_id = $2", "OR u.uuid = $3",
			"LOWER(registration.email) = LOWER(u.email)", "registration.registration_identity",
			"ORDER BY registration.added_at ASC, registration.uuid ASC", "), u.organization_uuid) AS home_organization_uuid",
		},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: platformAuthUserMapperResolveSessionIdentityStatement,
		bound: buildPlatformAuthUserMapperResolveSessionIdentity(
			yourbatis.DialectPostgres, "11111111-1111-4111-8111-111111111111", "user_test", nil,
		),
		wantID:            "PlatformAuthUserMapper.ResolveSessionIdentity",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"organizationUUID", "userID", "userID"},
		wantSQLFragments: []string{
			"u.organization_uuid = $1", "u.external_id = $2",
		},
	})

	params := insertPlatformAuthAPIKeyParams{
		ExternalID: "api_key_test", WorkspaceUUID: "workspace-uuid", KeyHash: "hash",
		Status: "active", CreatedByUserUUID: "user-uuid", Name: "default", PartialKeyHint: "sk-ant...test",
	}
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: platformAuthAPIKeyMapperInsertStatement,
		bound:     buildPlatformAuthAPIKeyMapperInsert(yourbatis.DialectPostgres, params),
		wantID:    "PlatformAuthAPIKeyMapper.Insert",
		wantKind:  yourbatis.StatementInsert,
		wantArgumentNames: []string{
			"params.ExternalID", "params.WorkspaceUUID", "params.KeyHash", "params.Status",
			"params.CreatedByUserUUID", "params.Name", "params.PartialKeyHint",
		},
		wantSensitiveArgumentNames: []string{"params.KeyHash", "params.PartialKeyHint"},
		wantSQLFragments:           []string{"INSERT INTO api_keys", "workspace_uuid"},
	})

	accountUUID := "33333333-3333-4333-8333-333333333333"
	wsUUID := "44444444-4444-4444-8444-444444444444"
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: platformAuthUserMapperResolveRequestAuthStatement,
		bound: buildPlatformAuthUserMapperResolveRequestAuth(yourbatis.DialectPostgres, platformRequestAuthQueryParams{
			OrganizationUUID: "11111111-1111-4111-8111-111111111111",
			AccountUUID:      &accountUUID,
			Email:            "verified@example.com",
			WorkspaceRef:     "default",
		}),
		wantID:   "PlatformAuthUserMapper.ResolveRequestAuth",
		wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{
			"params.AccountUUID", "params.OrganizationUUID", "params.OrganizationUUID", "params.Email",
			"params.OrganizationUUID", "params.OrganizationUUID", "params.OrganizationUUID",
		},
		wantSQLFragments: []string{
			"FROM platform_admins a",
			"WHERE organization_uuid = $5 AND is_default",
			"UNION",
			"external_id = 'default'",
			"JOIN workspace_members wm",
		},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: platformAuthUserMapperResolveRequestAuthStatement,
		bound: buildPlatformAuthUserMapperResolveRequestAuth(yourbatis.DialectPostgres, platformRequestAuthQueryParams{
			OrganizationUUID: "11111111-1111-4111-8111-111111111111",
			Email:            "verified@example.com",
			WorkspaceRef:     wsUUID,
			WorkspaceUUID:    &wsUUID,
		}),
		wantID:   "PlatformAuthUserMapper.ResolveRequestAuth",
		wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{
			"params.OrganizationUUID", "params.OrganizationUUID", "params.Email",
			"params.OrganizationUUID", "params.WorkspaceUUID", "params.OrganizationUUID", "params.WorkspaceRef",
			"params.OrganizationUUID",
		},
		wantSQLFragments: []string{
			"SELECT FALSE AS is_platform_admin",
			"uuid = $5",
			"UNION",
			"external_id = $7",
		},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: platformAuthUserMapperResolveRequestAuthStatement,
		bound: buildPlatformAuthUserMapperResolveRequestAuth(yourbatis.DialectPostgres, platformRequestAuthQueryParams{
			OrganizationUUID: "11111111-1111-4111-8111-111111111111",
			Email:            "",
			WorkspaceRef:     "wrkspc_plain",
		}),
		wantID:   "PlatformAuthUserMapper.ResolveRequestAuth",
		wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{
			"params.OrganizationUUID", "params.OrganizationUUID", "params.WorkspaceRef", "params.OrganizationUUID",
		},
		wantSQLFragments: []string{
			"SELECT FALSE AS is_platform_admin",
			"WHERE FALSE",
			"external_id = $3",
		},
	})
}

func TestPlatformSessionIdentityRowMapsStringUUIDs(t *testing.T) {
	row := platformSessionIdentityRow{
		OrganizationUUID:    "11111111-1111-4111-8111-111111111111",
		WorkspaceUUID:       "22222222-2222-4222-8222-222222222222",
		WorkspaceExternalID: "workspace_test",
		UserUUID:            "33333333-3333-4333-8333-333333333333",
		UserExternalID:      "user_test",
	}

	session := row.session()
	if session.OrganizationUUID != row.OrganizationUUID || session.WorkspaceUUID != row.WorkspaceUUID ||
		session.UserUUID != row.UserUUID || session.APIKeyUUID != "" {
		t.Fatalf("session = %#v, want values from row %#v", session, row)
	}
}

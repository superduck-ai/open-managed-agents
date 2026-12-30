package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/superduck-ai/yourbatis"
)

func TestAdminWorkspaceMapperInsert(t *testing.T) {
	createdAt := time.Date(2026, time.August, 5, 1, 2, 3, 0, time.UTC)
	externalKeyID := "key_mapper"
	params := insertAdminWorkspaceParams{
		UUID:             "22222222-2222-4222-8222-222222222222",
		ExternalID:       "wrkspc_mapper",
		OrganizationUUID: "11111111-1111-4111-8111-111111111111",
		Name:             "Mapper workspace",
		CreatedAt:        createdAt,
		CompartmentID:    "compartment_mapper",
		DisplayColor:     "#123456",
		DataResidency:    json.RawMessage(`{"region":"us"}`),
		ExternalKeyID:    &externalKeyID,
		Tags:             json.RawMessage(`[{"key":"team","value":"platform"}]`),
	}

	t.Run("query error", func(t *testing.T) {
		wantErr := errors.New("insert workspace failed")
		executor := newMapperTestExecutor(t, mapperTestResponse{queryErr: wantErr})
		_, err := NewAdminWorkspaceMapper(executor).Insert(context.Background(), params)
		if !errors.Is(err, wantErr) {
			t.Fatalf("Insert() error = %v, want query error", err)
		}
	})

	t.Run("unique violation remains detectable", func(t *testing.T) {
		executor := newMapperTestExecutor(t, mapperTestResponse{
			queryErr: &pgconn.PgError{Code: "23505"},
		})
		_, err := NewAdminWorkspaceMapper(executor).Insert(context.Background(), params)
		if !isUniqueViolation(err) {
			t.Fatalf("Insert() error = %v, want detectable unique violation", err)
		}
	})

	t.Run("inserted", func(t *testing.T) {
		executor := newMapperTestExecutor(t, mapperTestResponse{
			columns: adminWorkspaceMapperTestColumns(),
			rows:    [][]driver.Value{adminWorkspaceMapperTestRow(params.ExternalID, createdAt)},
		})
		workspace, err := NewAdminWorkspaceMapper(executor).Insert(context.Background(), params)
		if err != nil || workspace.ExternalID != params.ExternalID || workspace.UUID == "" {
			t.Fatalf("Insert() = (%+v, %v)", workspace, err)
		}
		assertMapperTestExecution(
			t,
			executor,
			"AdminWorkspaceMapper.Insert",
			yourbatis.StatementInsert,
			[]any{
				params.UUID,
				params.ExternalID,
				params.OrganizationUUID,
				params.Name,
				params.IsDefault,
				params.CreatedAt,
				params.CreatedAt,
				params.CompartmentID,
				params.DisplayColor,
				params.DataResidency,
				params.ExternalKeyID,
				params.Tags,
			},
			"CAST($10 AS jsonb)",
			"CAST($12 AS jsonb)",
			"RETURNING",
		)
	})
}

func TestAdminWorkspaceMapperLookups(t *testing.T) {
	organizationUUID := "11111111-1111-4111-8111-111111111111"
	workspaceUUID := "22222222-2222-4222-8222-222222222222"

	t.Run("not found by UUID", func(t *testing.T) {
		executor := newMapperTestExecutor(t, mapperTestResponse{columns: adminWorkspaceMapperTestColumns()})
		workspace, err := NewAdminWorkspaceMapper(executor).FindByUUID(
			context.Background(),
			organizationUUID,
			workspaceUUID,
		)
		if !errors.Is(err, sql.ErrNoRows) || workspace.UUID != "" {
			t.Fatalf("FindByUUID() = (%+v, %v), want zero and sql.ErrNoRows", workspace, err)
		}
		assertMapperTestExecution(
			t,
			executor,
			"AdminWorkspaceMapper.FindByUUID",
			yourbatis.StatementSelect,
			[]any{organizationUUID, workspaceUUID},
			"organization_uuid = $1",
			"uuid = $2",
		)
		if strings.Contains(executor.bound.SQL, " OR ") {
			t.Fatalf("FindByUUID() SQL unexpectedly contains OR: %s", executor.bound.SQL)
		}
	})

	t.Run("found by default marker", func(t *testing.T) {
		createdAt := time.Date(2026, time.August, 5, 1, 2, 3, 0, time.UTC)
		executor := newMapperTestExecutor(t, mapperTestResponse{
			columns: adminWorkspaceMapperTestColumns(),
			rows:    [][]driver.Value{adminWorkspaceMapperTestRow("wrkspc_default", createdAt)},
		})
		workspace, err := NewAdminWorkspaceMapper(executor).FindDefault(
			context.Background(),
			organizationUUID,
		)
		if err != nil || workspace.ExternalID != "wrkspc_default" {
			t.Fatalf("FindDefault() = (%+v, %v)", workspace, err)
		}
		assertMapperTestExecution(
			t,
			executor,
			"AdminWorkspaceMapper.FindDefault",
			yourbatis.StatementSelect,
			[]any{organizationUUID},
			"organization_uuid = $1",
			"is_default",
		)
		if strings.Contains(executor.bound.SQL, " OR ") {
			t.Fatalf("FindDefault() SQL unexpectedly contains OR: %s", executor.bound.SQL)
		}
	})

	t.Run("found by external ID", func(t *testing.T) {
		createdAt := time.Date(2026, time.August, 5, 1, 2, 3, 0, time.UTC)
		executor := newMapperTestExecutor(t, mapperTestResponse{
			columns: adminWorkspaceMapperTestColumns(),
			rows:    [][]driver.Value{adminWorkspaceMapperTestRow("wrkspc_mapper", createdAt)},
		})
		workspace, err := NewAdminWorkspaceMapper(executor).FindByExternalID(
			context.Background(),
			organizationUUID,
			"wrkspc_mapper",
		)
		if err != nil || workspace.ExternalID != "wrkspc_mapper" {
			t.Fatalf("FindByExternalID() = (%+v, %v)", workspace, err)
		}
		assertMapperTestExecution(
			t,
			executor,
			"AdminWorkspaceMapper.FindByExternalID",
			yourbatis.StatementSelect,
			[]any{organizationUUID, "wrkspc_mapper"},
			"organization_uuid = $1",
			"external_id = $2",
		)
		if strings.Contains(executor.bound.SQL, "AND uuid =") || strings.Contains(executor.bound.SQL, " OR ") {
			t.Fatalf("FindByExternalID() SQL unexpectedly contains UUID or OR filter: %s", executor.bound.SQL)
		}
	})
}

func TestFindAdminWorkspaceByIdentifierFallback(t *testing.T) {
	organizationUUID := "11111111-1111-4111-8111-111111111111"
	uuidExternalID := "33333333-3333-4333-8333-333333333333"
	createdAt := time.Date(2026, time.August, 5, 1, 2, 3, 0, time.UTC)

	t.Run("uuid-shaped external_id falls back to FindByExternalID on ErrNoRows", func(t *testing.T) {
		executor := newMapperSequenceExecutor(
			t,
			mapperTestResponse{columns: adminWorkspaceMapperTestColumns()},
			mapperTestResponse{
				columns: adminWorkspaceMapperTestColumns(),
				rows:    [][]driver.Value{adminWorkspaceMapperTestRow(uuidExternalID, createdAt)},
			},
		)
		workspace, err := findAdminWorkspaceByIdentifier(context.Background(), executor, organizationUUID, uuidExternalID)
		if err != nil || workspace.ExternalID != uuidExternalID {
			t.Fatalf("findAdminWorkspaceByIdentifier() = (%+v, %v)", workspace, err)
		}
		wantStatements := []string{"AdminWorkspaceMapper.FindByUUID", "AdminWorkspaceMapper.FindByExternalID"}
		if !reflect.DeepEqual(executor.statements, wantStatements) {
			t.Fatalf("statements = %#v, want %#v", executor.statements, wantStatements)
		}
	})

	t.Run("uuid-shaped collision between FindByUUID and FindByExternalID fails closed", func(t *testing.T) {
		rowA := adminWorkspaceMapperTestRow("wrkspc_a", createdAt)
		rowA[0] = uuidExternalID
		rowB := adminWorkspaceMapperTestRow(uuidExternalID, createdAt)
		rowB[0] = "44444444-4444-4444-8444-444444444444"
		executor := newMapperSequenceExecutor(
			t,
			mapperTestResponse{columns: adminWorkspaceMapperTestColumns(), rows: [][]driver.Value{rowA}},
			mapperTestResponse{columns: adminWorkspaceMapperTestColumns(), rows: [][]driver.Value{rowB}},
		)
		_, err := findAdminWorkspaceByIdentifier(context.Background(), executor, organizationUUID, uuidExternalID)
		if !errors.Is(err, yourbatis.ErrTooManyRows) {
			t.Fatalf("findAdminWorkspaceByIdentifier() error = %v, want yourbatis.ErrTooManyRows", err)
		}
		wantStatements := []string{"AdminWorkspaceMapper.FindByUUID", "AdminWorkspaceMapper.FindByExternalID"}
		if !reflect.DeepEqual(executor.statements, wantStatements) {
			t.Fatalf("statements = %#v, want %#v", executor.statements, wantStatements)
		}
	})

	t.Run("uuid-shaped match on single row succeeds when both lookups return same UUID", func(t *testing.T) {
		rowSame := adminWorkspaceMapperTestRow(uuidExternalID, createdAt)
		rowSame[0] = uuidExternalID
		executor := newMapperSequenceExecutor(
			t,
			mapperTestResponse{columns: adminWorkspaceMapperTestColumns(), rows: [][]driver.Value{rowSame}},
			mapperTestResponse{columns: adminWorkspaceMapperTestColumns(), rows: [][]driver.Value{rowSame}},
		)
		workspace, err := findAdminWorkspaceByIdentifier(context.Background(), executor, organizationUUID, uuidExternalID)
		if err != nil || workspace.UUID != uuidExternalID {
			t.Fatalf("findAdminWorkspaceByIdentifier() = (%+v, %v)", workspace, err)
		}
	})

	t.Run("default falls back to FindByExternalID when no is_default row exists", func(t *testing.T) {
		executor := newMapperSequenceExecutor(
			t,
			mapperTestResponse{columns: adminWorkspaceMapperTestColumns()},
			mapperTestResponse{
				columns: adminWorkspaceMapperTestColumns(),
				rows:    [][]driver.Value{adminWorkspaceMapperTestRow("default", createdAt)},
			},
		)
		workspace, err := findAdminWorkspaceByIdentifier(context.Background(), executor, organizationUUID, "default")
		if err != nil || workspace.ExternalID != "default" {
			t.Fatalf("findAdminWorkspaceByIdentifier() = (%+v, %v)", workspace, err)
		}
		wantStatements := []string{"AdminWorkspaceMapper.FindDefault", "AdminWorkspaceMapper.FindByExternalID"}
		if !reflect.DeepEqual(executor.statements, wantStatements) {
			t.Fatalf("statements = %#v, want %#v", executor.statements, wantStatements)
		}
	})

	t.Run("default resolves is_default row when no distinct external_id default row exists", func(t *testing.T) {
		executor := newMapperSequenceExecutor(
			t,
			mapperTestResponse{
				columns: adminWorkspaceMapperTestColumns(),
				rows:    [][]driver.Value{adminWorkspaceMapperTestRow("wrkspc_default", createdAt)},
			},
			mapperTestResponse{columns: adminWorkspaceMapperTestColumns()},
		)
		workspace, err := findAdminWorkspaceByIdentifier(context.Background(), executor, organizationUUID, "default")
		if err != nil || workspace.ExternalID != "wrkspc_default" {
			t.Fatalf("findAdminWorkspaceByIdentifier() = (%+v, %v)", workspace, err)
		}
		wantStatements := []string{"AdminWorkspaceMapper.FindDefault", "AdminWorkspaceMapper.FindByExternalID"}
		if !reflect.DeepEqual(executor.statements, wantStatements) {
			t.Fatalf("statements = %#v, want %#v", executor.statements, wantStatements)
		}
	})

	t.Run("default collision between is_default and external_id default fails closed", func(t *testing.T) {
		rowDefault := adminWorkspaceMapperTestRow("wrkspc_default", createdAt)
		rowDefault[0] = "22222222-2222-4222-8222-222222222222"
		rowDefault[4] = true
		rowNamed := adminWorkspaceMapperTestRow("default", createdAt)
		rowNamed[0] = "55555555-5555-4555-8555-555555555555"
		executor := newMapperSequenceExecutor(
			t,
			mapperTestResponse{columns: adminWorkspaceMapperTestColumns(), rows: [][]driver.Value{rowDefault}},
			mapperTestResponse{columns: adminWorkspaceMapperTestColumns(), rows: [][]driver.Value{rowNamed}},
		)
		_, err := findAdminWorkspaceByIdentifier(context.Background(), executor, organizationUUID, "default")
		if !errors.Is(err, yourbatis.ErrTooManyRows) {
			t.Fatalf("findAdminWorkspaceByIdentifier(default) error = %v, want yourbatis.ErrTooManyRows", err)
		}
		wantStatements := []string{"AdminWorkspaceMapper.FindDefault", "AdminWorkspaceMapper.FindByExternalID"}
		if !reflect.DeepEqual(executor.statements, wantStatements) {
			t.Fatalf("statements = %#v, want %#v", executor.statements, wantStatements)
		}
	})

	t.Run("standard external_id uses single FindByExternalID lookup", func(t *testing.T) {
		executor := newMapperSequenceExecutor(
			t,
			mapperTestResponse{
				columns: adminWorkspaceMapperTestColumns(),
				rows:    [][]driver.Value{adminWorkspaceMapperTestRow("wrkspc_plain", createdAt)},
			},
		)
		workspace, err := findAdminWorkspaceByIdentifier(context.Background(), executor, organizationUUID, "wrkspc_plain")
		if err != nil || workspace.ExternalID != "wrkspc_plain" {
			t.Fatalf("findAdminWorkspaceByIdentifier() = (%+v, %v)", workspace, err)
		}
		wantStatements := []string{"AdminWorkspaceMapper.FindByExternalID"}
		if !reflect.DeepEqual(executor.statements, wantStatements) {
			t.Fatalf("statements = %#v, want %#v", executor.statements, wantStatements)
		}
	})

	t.Run("createDevWorkspaces checks FindByUUID then FindByExternalID and returns ErrDuplicate on conflict", func(t *testing.T) {
		executor := newMapperSequenceExecutor(
			t,
			mapperTestResponse{columns: adminWorkspaceMapperTestColumns()},
			mapperTestResponse{
				columns: adminWorkspaceMapperTestColumns(),
				rows:    [][]driver.Value{adminWorkspaceMapperTestRow("wrkspc_conflict", createdAt)},
			},
		)
		err := createDevWorkspaces(context.Background(), executor, DevIdentity{
			OrganizationUUID: organizationUUID,
			User:             AdminUser{ExternalID: "user_dev"},
			Workspaces: []AdminWorkspace{
				{
					UUID:             "99999999-9999-4999-8999-999999999999",
					ExternalID:       "wrkspc_conflict",
					OrganizationUUID: organizationUUID,
				},
			},
		}, "user-uuid")
		if !errors.Is(err, ErrDuplicate) {
			t.Fatalf("createDevWorkspaces() error = %v, want ErrDuplicate", err)
		}
		wantStatements := []string{"AdminWorkspaceMapper.FindByUUID", "AdminWorkspaceMapper.FindByExternalID"}
		if !reflect.DeepEqual(executor.statements, wantStatements) {
			t.Fatalf("statements = %#v, want %#v", executor.statements, wantStatements)
		}
	})
}

func TestAdminWorkspaceMapperListPageBuildsFilters(t *testing.T) {
	organizationUUID := "11111111-1111-4111-8111-111111111111"
	anchor := &pagePosition{
		CreatedAt: time.Date(2026, time.August, 5, 4, 5, 6, 0, time.UTC),
		UUID:      "22222222-2222-4222-8222-222222222222",
	}
	tests := []struct {
		name            string
		includeArchived bool
		anchor          *pagePosition
		before          bool
		wantValues      []any
		wantSQL         []string
		omitSQL         string
	}{
		{
			name:       "active without cursor",
			wantValues: []any{organizationUUID, 11},
			wantSQL:    []string{"archived_at IS NULL", "LIMIT $2"},
		},
		{
			name:            "archived included",
			includeArchived: true,
			wantValues:      []any{organizationUUID, 11},
			wantSQL:         []string{"LIMIT $2"},
			omitSQL:         "archived_at IS NULL",
		},
		{
			name:       "after anchor",
			anchor:     anchor,
			wantValues: []any{organizationUUID, anchor.CreatedAt, anchor.UUID, 11},
			wantSQL:    []string{"(created_at, uuid) < ($2, $3)", "LIMIT $4"},
		},
		{
			name:       "before anchor",
			anchor:     anchor,
			before:     true,
			wantValues: []any{organizationUUID, anchor.CreatedAt, anchor.UUID, 11},
			wantSQL:    []string{"(created_at, uuid) > ($2, $3)", "LIMIT $4"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			bound := buildAdminWorkspaceMapperListPage(
				yourbatis.DialectPostgres,
				organizationUUID,
				test.includeArchived,
				test.anchor,
				test.before,
				11,
			)
			for _, fragment := range test.wantSQL {
				if !strings.Contains(bound.SQL, fragment) {
					t.Fatalf("generated SQL = %q, want fragment %q", bound.SQL, fragment)
				}
			}
			if test.omitSQL != "" && strings.Contains(bound.SQL, test.omitSQL) {
				t.Fatalf("generated SQL = %q, omit fragment %q", bound.SQL, test.omitSQL)
			}
			if values := bound.Values(); !reflect.DeepEqual(values, test.wantValues) {
				t.Fatalf("generated arguments = %#v, want %#v", values, test.wantValues)
			}
		})
	}
}

func TestAdminWorkspaceMapperWritesAndCount(t *testing.T) {
	organizationUUID := "11111111-1111-4111-8111-111111111111"
	createdAt := time.Date(2026, time.August, 5, 1, 2, 3, 0, time.UTC)

	t.Run("update not found", func(t *testing.T) {
		executor := newMapperTestExecutor(t, mapperTestResponse{columns: adminWorkspaceMapperTestColumns()})
		_, err := NewAdminWorkspaceMapper(executor).UpdateByExternalID(
			context.Background(),
			updateAdminWorkspaceParams{
				OrganizationUUID: organizationUUID,
				ExternalID:       "wrkspc_missing",
				Name:             "Missing",
				DataResidency:    json.RawMessage(`{"region":"us"}`),
				Tags:             json.RawMessage(`[]`),
				UpdatedAt:        createdAt,
			},
		)
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("UpdateByExternalID() error = %v, want sql.ErrNoRows", err)
		}
	})

	t.Run("archive not found", func(t *testing.T) {
		executor := newMapperTestExecutor(t, mapperTestResponse{columns: adminWorkspaceMapperTestColumns()})
		_, err := NewAdminWorkspaceMapper(executor).ArchiveByExternalID(
			context.Background(),
			organizationUUID,
			"wrkspc_missing",
		)
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("ArchiveByExternalID() error = %v, want sql.ErrNoRows", err)
		}
	})

	t.Run("counted", func(t *testing.T) {
		executor := newMapperTestExecutor(t, mapperTestResponse{
			columns: []string{"count"},
			rows:    [][]driver.Value{{int64(2)}},
		})
		count, err := NewAdminWorkspaceMapper(executor).CountByExternalKeyID(
			context.Background(),
			organizationUUID,
			"key_mapper",
		)
		if err != nil || count != 2 {
			t.Fatalf("CountByExternalKeyID() = (%d, %v), want 2, nil", count, err)
		}
		assertMapperTestExecution(
			t,
			executor,
			"AdminWorkspaceMapper.CountByExternalKeyID",
			yourbatis.StatementSelect,
			[]any{organizationUUID, "key_mapper"},
		)
	})
}

func adminWorkspaceMapperTestColumns() []string {
	return []string{
		"uuid",
		"external_id",
		"organization_uuid",
		"name",
		"is_default",
		"created_at",
		"updated_at",
		"archived_at",
		"compartment_id",
		"display_color",
		"data_residency",
		"external_key_id",
		"tags",
	}
}

func adminWorkspaceMapperTestRow(externalID string, createdAt time.Time) []driver.Value {
	return []driver.Value{
		"22222222-2222-4222-8222-222222222222",
		externalID,
		"11111111-1111-4111-8111-111111111111",
		"Mapper workspace",
		false,
		createdAt,
		createdAt,
		nil,
		"compartment_mapper",
		"#123456",
		[]byte(`{"region":"us"}`),
		nil,
		[]byte(`[]`),
	}
}

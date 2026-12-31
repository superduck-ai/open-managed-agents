package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestConsoleMemberMapperBuilders(t *testing.T) {
	orgUUID := "11111111-1111-4111-8111-111111111111"
	userUUID := "22222222-2222-4222-8222-222222222222"
	identifier := consoleUserIdentifierParams{OrgUUID: orgUUID, UserID: "user_console", UserUUID: userUUID}
	role := updateConsoleUserRoleParams{OrgUUID: orgUUID, UserID: identifier.UserID, UserUUID: userUUID, Role: "user"}

	contracts := []mapperBuilderContract{
		{
			statement:         consoleUserMapperExistsActiveByUUIDStatement,
			bound:             buildConsoleUserMapperExistsActiveByUUID(yourbatis.DialectPostgres, orgUUID, userUUID),
			wantID:            "ConsoleUserMapper.ExistsActiveByUUID",
			wantKind:          yourbatis.StatementSelect,
			wantArgumentNames: []string{"orgUUID", "userUUID"},
			wantSQLFragments:  []string{"SELECT EXISTS", "organization_uuid = $1", "uuid = $2"},
		},
		{
			statement:         consoleUserMapperListOrganizationMembersStatement,
			bound:             buildConsoleUserMapperListOrganizationMembers(yourbatis.DialectPostgres, orgUUID, 100),
			wantID:            "ConsoleUserMapper.ListOrganizationMembers",
			wantKind:          yourbatis.StatementSelect,
			wantArgumentNames: []string{"orgUUID", "limit"},
			wantSQLFragments:  []string{"FROM users u", "LIMIT $2"},
		},
		{
			statement:         consoleUserMapperUpdateOrganizationRoleStatement,
			bound:             buildConsoleUserMapperUpdateOrganizationRole(yourbatis.DialectPostgres, role),
			wantID:            "ConsoleUserMapper.UpdateOrganizationRole",
			wantKind:          yourbatis.StatementUpdate,
			wantArgumentNames: []string{"params.Role", "params.OrgUUID", "params.UserID", "params.UserID", "params.UserUUID"},
			wantSQLFragments:  []string{"UPDATE users u", "OR u.uuid = $5", "RETURNING"},
		},
		{
			statement:         consoleUserMapperSoftDeleteOrganizationMemberStatement,
			bound:             buildConsoleUserMapperSoftDeleteOrganizationMember(yourbatis.DialectPostgres, identifier),
			wantID:            "ConsoleUserMapper.SoftDeleteOrganizationMember",
			wantKind:          yourbatis.StatementUpdate,
			wantArgumentNames: []string{"params.OrgUUID", "params.UserID", "params.UserID", "params.UserUUID"},
			wantSQLFragments:  []string{"UPDATE users u", "OR u.uuid = $4"},
		},
		{
			statement:         consoleUserMapperFindBootstrapContextStatement,
			bound:             buildConsoleUserMapperFindBootstrapContext(yourbatis.DialectPostgres, orgUUID),
			wantID:            "ConsoleUserMapper.FindBootstrapContext",
			wantKind:          yourbatis.StatementSelect,
			wantArgumentNames: []string{"preferredOrgUUID"},
			wantSQLFragments:  []string{"u.organization_uuid = $1", "LIMIT 1"},
		},
		{
			statement:         consoleUserMapperFindBootstrapUserByUUIDStatement,
			bound:             buildConsoleUserMapperFindBootstrapUserByUUID(yourbatis.DialectPostgres, userUUID),
			wantID:            "ConsoleUserMapper.FindBootstrapUserByUUID",
			wantKind:          yourbatis.StatementSelect,
			wantArgumentNames: []string{"userUUID"},
			wantSQLFragments:  []string{"WHERE u.uuid = $1"},
			wantSQLAbsent:     []string{"u.external_id =", "OR 'user_'"},
		},
		{
			statement:         consoleUserMapperFindBootstrapUserByExternalIDStatement,
			bound:             buildConsoleUserMapperFindBootstrapUserByExternalID(yourbatis.DialectPostgres, identifier.UserID),
			wantID:            "ConsoleUserMapper.FindBootstrapUserByExternalID",
			wantKind:          yourbatis.StatementSelect,
			wantArgumentNames: []string{"userExternalID"},
			wantSQLFragments:  []string{"WHERE u.external_id = $1"},
			wantSQLAbsent:     []string{"u.uuid =", "OR 'user_'"},
		},
		{
			statement:         consoleUserMapperFindBootstrapUserByDerivedIDStatement,
			bound:             buildConsoleUserMapperFindBootstrapUserByDerivedID(yourbatis.DialectPostgres, identifier.UserID),
			wantID:            "ConsoleUserMapper.FindBootstrapUserByDerivedID",
			wantKind:          yourbatis.StatementSelect,
			wantArgumentNames: []string{"derivedID"},
			wantSQLFragments:  []string{"'user_' || LEFT(REPLACE(CAST(u.uuid AS text), '-', ''), 24) = $1", "LIMIT 1"},
			wantSQLAbsent:     []string{"u.external_id ="},
		},
		{
			statement:         consoleUserMapperListBootstrapOrganizationsStatement,
			bound:             buildConsoleUserMapperListBootstrapOrganizations(yourbatis.DialectPostgres, identifier.UserID, userUUID, orgUUID),
			wantID:            "ConsoleUserMapper.ListBootstrapOrganizations",
			wantKind:          yourbatis.StatementSelect,
			wantArgumentNames: []string{"userExternalID", "userExternalID", "userUUID", "preferredOrgUUID"},
			wantSQLFragments:  []string{"JOIN organizations o", "OR u.uuid = $3", "CASE WHEN o.uuid = $4"},
		},
		{
			statement:         consoleWorkspaceMemberMapperSoftDeleteByOrganizationUserStatement,
			bound:             buildConsoleWorkspaceMemberMapperSoftDeleteByOrganizationUser(yourbatis.DialectPostgres, identifier),
			wantID:            "ConsoleWorkspaceMemberMapper.SoftDeleteByOrganizationUser",
			wantKind:          yourbatis.StatementUpdate,
			wantArgumentNames: []string{"params.OrgUUID", "params.UserID", "params.UserID", "params.UserUUID", "params.OrgUUID"},
			wantSQLFragments:  []string{"WITH target_user", "UPDATE workspace_members wm", "wm.organization_uuid = $5"},
		},
	}

	for _, contract := range contracts {
		t.Run(contract.wantID, func(t *testing.T) {
			assertMapperBuilderContract(t, contract)
		})
	}
}

func TestConsoleMemberMapperOptionalUUIDBindings(t *testing.T) {
	orgUUID := "11111111-1111-4111-8111-111111111111"
	identifier := consoleUserIdentifierParams{OrgUUID: orgUUID, UserID: "user_console"}

	for name, bound := range map[string]yourbatis.BoundSQL{
		"update":        buildConsoleUserMapperUpdateOrganizationRole(yourbatis.DialectPostgres, updateConsoleUserRoleParams{OrgUUID: orgUUID, UserID: identifier.UserID}),
		"delete user":   buildConsoleUserMapperSoftDeleteOrganizationMember(yourbatis.DialectPostgres, identifier),
		"delete member": buildConsoleWorkspaceMemberMapperSoftDeleteByOrganizationUser(yourbatis.DialectPostgres, identifier),
	} {
		t.Run(name, func(t *testing.T) {
			if strings.Contains(bound.SQL, "OR u.uuid =") || strings.Contains(bound.SQL, "OR uuid =") {
				t.Fatalf("generated SQL binds an empty UUID: %q", bound.SQL)
			}
		})
	}

	bound := buildConsoleUserMapperListBootstrapOrganizations(yourbatis.DialectPostgres, identifier.UserID, "", "")
	if strings.Contains(bound.SQL, "CASE WHEN o.uuid") || !reflect.DeepEqual(bound.Values(), []any{identifier.UserID, identifier.UserID}) {
		t.Fatalf("optional bootstrap bindings = (%q, %#v)", bound.SQL, bound.Values())
	}
}

func TestFindBootstrapUserByIdentifierFallback(t *testing.T) {
	createdAt := time.Date(2026, time.August, 5, 1, 2, 3, 0, time.UTC)
	columns := []string{"uuid", "external_id", "email", "full_name", "display_name", "is_verified", "age_is_verified", "created_at"}
	makeRow := func(userUUID, externalID string) []driver.Value {
		return []driver.Value{userUUID, externalID, "console@example.com", "Console User", "Console User", true, true, createdAt}
	}

	t.Run("uuid-shaped external_id falls back from ByUUID to ByExternalID", func(t *testing.T) {
		actualUUID := "22222222-2222-4222-8222-222222222222"
		uuidExternalID := "33333333-3333-4333-8333-333333333333"
		executor := newMapperSequenceExecutor(
			t,
			mapperTestResponse{columns: columns},
			mapperTestResponse{columns: columns, rows: [][]driver.Value{makeRow(actualUUID, uuidExternalID)}},
		)
		row, err := findBootstrapUserByIdentifier(context.Background(), executor, uuidExternalID)
		if err != nil || row.UUID != actualUUID || row.ExternalID != uuidExternalID {
			t.Fatalf("findBootstrapUserByIdentifier() = (%+v, %v)", row, err)
		}
		wantStatements := []string{
			"ConsoleUserMapper.FindBootstrapUserByUUID",
			"ConsoleUserMapper.FindBootstrapUserByExternalID",
		}
		if !reflect.DeepEqual(executor.statements, wantStatements) {
			t.Fatalf("statements = %#v, want %#v", executor.statements, wantStatements)
		}
	})

	t.Run("uuid-shaped collision between ByUUID and ByExternalID fails closed", func(t *testing.T) {
		collidingID := "33333333-3333-4333-8333-333333333333"
		executor := newMapperSequenceExecutor(
			t,
			mapperTestResponse{columns: columns, rows: [][]driver.Value{makeRow(collidingID, "user_a")}},
			mapperTestResponse{columns: columns, rows: [][]driver.Value{makeRow("44444444-4444-4444-8444-444444444444", collidingID)}},
		)
		_, err := findBootstrapUserByIdentifier(context.Background(), executor, collidingID)
		if !errors.Is(err, yourbatis.ErrTooManyRows) {
			t.Fatalf("findBootstrapUserByIdentifier() error = %v, want yourbatis.ErrTooManyRows", err)
		}
	})

	t.Run("uuid-shaped same row match succeeds", func(t *testing.T) {
		sameID := "33333333-3333-4333-8333-333333333333"
		executor := newMapperSequenceExecutor(
			t,
			mapperTestResponse{columns: columns, rows: [][]driver.Value{makeRow(sameID, sameID)}},
			mapperTestResponse{columns: columns, rows: [][]driver.Value{makeRow(sameID, sameID)}},
		)
		row, err := findBootstrapUserByIdentifier(context.Background(), executor, sameID)
		if err != nil || row.UUID != sameID {
			t.Fatalf("findBootstrapUserByIdentifier() = (%+v, %v)", row, err)
		}
	})

	t.Run("derived user_ id falls back from ByExternalID to ByDerivedID", func(t *testing.T) {
		actualUUID := "22222222-2222-4222-8222-222222222222"
		derivedID := "user_222222222222422282222222"
		executor := newMapperSequenceExecutor(
			t,
			mapperTestResponse{columns: columns},
			mapperTestResponse{columns: columns, rows: [][]driver.Value{makeRow(actualUUID, "user_custom")}},
		)
		row, err := findBootstrapUserByIdentifier(context.Background(), executor, derivedID)
		if err != nil || row.UUID != actualUUID {
			t.Fatalf("findBootstrapUserByIdentifier() = (%+v, %v)", row, err)
		}
		wantStatements := []string{
			"ConsoleUserMapper.FindBootstrapUserByExternalID",
			"ConsoleUserMapper.FindBootstrapUserByDerivedID",
		}
		if !reflect.DeepEqual(executor.statements, wantStatements) {
			t.Fatalf("statements = %#v, want %#v", executor.statements, wantStatements)
		}
	})

	t.Run("derived user_ id collision between ByExternalID and ByDerivedID fails closed", func(t *testing.T) {
		derivedID := "user_222222222222422282222222"
		executor := newMapperSequenceExecutor(
			t,
			mapperTestResponse{columns: columns, rows: [][]driver.Value{makeRow("11111111-1111-4111-8111-111111111111", derivedID)}},
			mapperTestResponse{columns: columns, rows: [][]driver.Value{makeRow("22222222-2222-4222-8222-222222222222", "user_other")}},
		)
		_, err := findBootstrapUserByIdentifier(context.Background(), executor, derivedID)
		if !errors.Is(err, yourbatis.ErrTooManyRows) {
			t.Fatalf("findBootstrapUserByIdentifier() error = %v, want yourbatis.ErrTooManyRows", err)
		}
	})

	t.Run("derived user_ id same row match succeeds", func(t *testing.T) {
		actualUUID := "22222222-2222-4222-8222-222222222222"
		derivedID := "user_222222222222422282222222"
		executor := newMapperSequenceExecutor(
			t,
			mapperTestResponse{columns: columns, rows: [][]driver.Value{makeRow(actualUUID, derivedID)}},
			mapperTestResponse{columns: columns, rows: [][]driver.Value{makeRow(actualUUID, derivedID)}},
		)
		row, err := findBootstrapUserByIdentifier(context.Background(), executor, derivedID)
		if err != nil || row.UUID != actualUUID {
			t.Fatalf("findBootstrapUserByIdentifier() = (%+v, %v)", row, err)
		}
	})

	t.Run("non-derived user_ prefix uses single ByExternalID lookup", func(t *testing.T) {
		executor := newMapperSequenceExecutor(t, mapperTestResponse{columns: columns})
		_, err := findBootstrapUserByIdentifier(context.Background(), executor, "user_default")
		if err == nil {
			t.Fatal("expected error for missing user")
		}
		wantStatements := []string{"ConsoleUserMapper.FindBootstrapUserByExternalID"}
		if !reflect.DeepEqual(executor.statements, wantStatements) {
			t.Fatalf("statements = %#v, want %#v", executor.statements, wantStatements)
		}
	})

	t.Run("non-user prefix external_id does not trigger ByDerivedID fallback", func(t *testing.T) {
		executor := newMapperSequenceExecutor(t, mapperTestResponse{columns: columns})
		_, err := findBootstrapUserByIdentifier(context.Background(), executor, "ext_missing")
		if err == nil {
			t.Fatal("expected error for missing user")
		}
		wantStatements := []string{"ConsoleUserMapper.FindBootstrapUserByExternalID"}
		if !reflect.DeepEqual(executor.statements, wantStatements) {
			t.Fatalf("statements = %#v, want %#v", executor.statements, wantStatements)
		}
	})
}

type recordingQuery struct {
	sql  string
	args []any
}

type recordingMapperConnector struct {
	response mapperTestResponse
	queries  *[]recordingQuery
}

func (c recordingMapperConnector) Connect(context.Context) (driver.Conn, error) {
	return &recordingMapperConn{response: c.response, queries: c.queries}, nil
}

func (recordingMapperConnector) Driver() driver.Driver {
	return mapperTestDriver{}
}

type recordingMapperConn struct {
	response mapperTestResponse
	queries  *[]recordingQuery
}

func (*recordingMapperConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("not supported")
}

func (*recordingMapperConn) Close() error { return nil }

func (*recordingMapperConn) Begin() (driver.Tx, error) {
	return nil, errors.New("not supported")
}

func (c *recordingMapperConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	values := make([]any, len(args))
	for i, arg := range args {
		values[i] = arg.Value
	}
	*c.queries = append(*c.queries, recordingQuery{sql: query, args: values})
	if c.response.queryErr != nil {
		return nil, c.response.queryErr
	}
	return &mapperTestRows{
		columns: c.response.columns,
		rows:    c.response.rows,
	}, nil
}

func newRecordingBootstrapStore(t *testing.T, response mapperTestResponse) (*DB, *[]recordingQuery) {
	t.Helper()
	var queries []recordingQuery
	sqlDB := sql.OpenDB(recordingMapperConnector{response: response, queries: &queries})
	t.Cleanup(func() {
		if err := sqlDB.Close(); err != nil {
			t.Errorf("close recording db: %v", err)
		}
	})
	return &DB{mapperDB: yourbatis.NewDB(sqlDB, yourbatis.DialectPostgres)}, &queries
}

func TestGetBootstrapUserByUUID(t *testing.T) {
	createdAt := time.Date(2026, time.August, 5, 1, 2, 3, 0, time.UTC)
	columns := []string{"uuid", "external_id", "email", "full_name", "display_name", "is_verified", "age_is_verified", "created_at"}
	userUUID := "22222222-2222-4222-8222-222222222222"

	t.Run("single FindBootstrapUserByUUID query with trimming and zero ByExternalID call", func(t *testing.T) {
		store, queries := newRecordingBootstrapStore(t, mapperTestResponse{
			columns: columns,
			rows: [][]driver.Value{{
				userUUID, "user_one", "one@example.com", "User One", "User One", true, true, createdAt,
			}},
		})
		got, err := store.GetBootstrapUserByUUID(context.Background(), "  "+userUUID+"  ")
		if err != nil {
			t.Fatalf("GetBootstrapUserByUUID() error = %v", err)
		}
		if got == nil || got.UUID != userUUID || got.ExternalID != "user_one" || got.Email != "one@example.com" || !got.IsVerified || !got.AgeIsVerified {
			t.Fatalf("GetBootstrapUserByUUID() = %+v", got)
		}
		if len(*queries) != 1 {
			t.Fatalf("query count = %d, want 1: %+v", len(*queries), *queries)
		}
		q := (*queries)[0]
		if !containsMapperSQL(q.sql, "WHERE u.uuid = $1") || containsMapperSQL(q.sql, "u.external_id =") {
			t.Fatalf("unexpected SQL: %q", q.sql)
		}
		if !reflect.DeepEqual(q.args, []any{userUUID}) {
			t.Fatalf("args = %#v, want [%q]", q.args, userUUID)
		}
	})

	t.Run("no rows maps to ErrNotFound", func(t *testing.T) {
		store, queries := newRecordingBootstrapStore(t, mapperTestResponse{columns: columns})
		if _, err := store.GetBootstrapUserByUUID(context.Background(), userUUID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetBootstrapUserByUUID(missing) error = %v, want ErrNotFound", err)
		}
		if len(*queries) != 1 {
			t.Fatalf("query count = %d, want 1", len(*queries))
		}
	})

	t.Run("empty input or nil db returns ErrNotFound without querying", func(t *testing.T) {
		store, queries := newRecordingBootstrapStore(t, mapperTestResponse{columns: columns})
		if _, err := store.GetBootstrapUserByUUID(context.Background(), "   "); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetBootstrapUserByUUID(blank) error = %v, want ErrNotFound", err)
		}
		if len(*queries) != 0 {
			t.Fatalf("query count = %d, want 0", len(*queries))
		}
		var nilStore *DB
		if _, err := nilStore.GetBootstrapUserByUUID(context.Background(), userUUID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("nil DB GetBootstrapUserByUUID() error = %v, want ErrNotFound", err)
		}
	})
}

func TestConsoleMemberMapperExecution(t *testing.T) {
	addedAt := time.Date(2026, time.August, 5, 1, 2, 3, 0, time.UTC)
	executor := newMapperTestExecutor(t, mapperTestResponse{
		columns: []string{"user_uuid", "email", "full_name", "role", "added_at"},
		rows: [][]driver.Value{{
			"22222222-2222-4222-8222-222222222222",
			"console@example.com",
			"Console User",
			"user",
			addedAt,
		}},
	})

	rows, err := NewConsoleUserMapper(executor).ListOrganizationMembers(
		context.Background(),
		"11111111-1111-4111-8111-111111111111",
		100,
	)
	if err != nil || len(rows) != 1 || rows[0].UserUUID != "22222222-2222-4222-8222-222222222222" {
		t.Fatalf("ListOrganizationMembers() = (%+v, %v)", rows, err)
	}

	rowsExecutor := newMapperTestExecutor(t, mapperTestResponse{rowsAffected: 1})
	rowsAffected, err := NewConsoleUserMapper(rowsExecutor).SoftDeleteOrganizationMember(
		context.Background(),
		consoleUserIdentifierParams{OrgUUID: "org", UserID: "user"},
	)
	if err != nil || rowsAffected != 1 {
		t.Fatalf("SoftDeleteOrganizationMember() = (%d, %v)", rowsAffected, err)
	}

	execExecutor := newMapperTestExecutor(t, mapperTestResponse{})
	if err := NewConsoleWorkspaceMemberMapper(execExecutor).SoftDeleteByOrganizationUser(
		context.Background(),
		consoleUserIdentifierParams{OrgUUID: "org", UserID: "user"},
	); err != nil {
		t.Fatalf("SoftDeleteByOrganizationUser() error = %v", err)
	}
}

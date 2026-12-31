//go:build integration

package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/yourbatis"
)

func TestAdminWorkspaceMappersPostgreSQL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	cfg, err := config.Load()
	if err != nil {
		t.Skipf("PostgreSQL integration test requires project config: %v", err)
	}
	database, err := Open(ctx, cfg, nil)
	if err != nil {
		t.Fatalf("open project database: %v", err)
	}
	defer database.Close()

	tx, err := database.mapperDB.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		t.Fatalf("begin mapper fixture transaction: %v", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			t.Errorf("roll back mapper fixture transaction: %v", rollbackErr)
		}
	}()

	execMapperFixtureSQL(t, ctx, tx, `
		CREATE TEMPORARY TABLE workspaces (
			id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			uuid uuid NOT NULL UNIQUE DEFAULT gen_random_uuid(),
			external_id text NOT NULL UNIQUE,
			organization_uuid uuid NOT NULL,
			name text NOT NULL,
            is_default boolean NOT NULL DEFAULT false,
			created_at timestamptz NOT NULL,
			updated_at timestamptz NOT NULL,
			archived_at timestamptz,
			compartment_id text NOT NULL,
			display_color text NOT NULL,
			data_residency jsonb NOT NULL,
			external_key_id text,
			tags jsonb NOT NULL
		) ON COMMIT DROP
	`)
	execMapperFixtureSQL(t, ctx, tx, `
		CREATE TEMPORARY TABLE workspace_members (
			id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
			uuid uuid NOT NULL UNIQUE DEFAULT gen_random_uuid(),
			external_id text NOT NULL UNIQUE,
			organization_uuid uuid NOT NULL,
			workspace_uuid uuid NOT NULL,
			workspace_external_id text NOT NULL,
			user_uuid uuid NOT NULL,
			user_external_id text NOT NULL,
			workspace_role text NOT NULL,
			created_at timestamptz NOT NULL,
			updated_at timestamptz NOT NULL,
			deleted_at timestamptz
		) ON COMMIT DROP
	`)

	workspaceMapper := NewAdminWorkspaceMapper(tx)
	memberMapper := NewAdminWorkspaceMemberMapper(tx)
	organizationUUID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	workspaceUUID := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	baseTime := time.Date(2026, time.August, 5, 1, 2, 3, 0, time.UTC)

	t.Run("failure does not find or mutate unknown rows", func(t *testing.T) {
		_, findErr := workspaceMapper.FindByExternalID(
			ctx,
			organizationUUID.String(),
			"wrkspc_missing",
		)
		if !errors.Is(findErr, sql.ErrNoRows) {
			t.Fatalf("FindByExternalID() error = %v, want sql.ErrNoRows", findErr)
		}
		_, archiveErr := workspaceMapper.ArchiveByExternalID(
			ctx,
			organizationUUID.String(),
			"wrkspc_missing",
		)
		if !errors.Is(archiveErr, sql.ErrNoRows) {
			t.Fatalf("ArchiveByExternalID() error = %v, want sql.ErrNoRows", archiveErr)
		}
		_, memberFindErr := memberMapper.FindByWorkspaceAndUserUUID(
			ctx,
			organizationUUID.String(),
			uuid.NewV4().String(),
			uuid.NewV4().String(),
		)
		if !errors.Is(memberFindErr, sql.ErrNoRows) {
			t.Fatalf("FindByWorkspaceAndUserUUID() error = %v, want sql.ErrNoRows", memberFindErr)
		}
		_, deleteErr := memberMapper.SoftDeleteByUserExternalID(
			ctx,
			organizationUUID.String(),
			"wrkspc_missing",
			"user_missing",
		)
		if !errors.Is(deleteErr, sql.ErrNoRows) {
			t.Fatalf("SoftDeleteByUserExternalID() error = %v, want sql.ErrNoRows", deleteErr)
		}
	})

	t.Run("success preserves workspace JSON nullable values and cursor semantics", func(t *testing.T) {
		workspaceIDs := []uuid.UUID{
			uuid.MustParse("22222222-2222-4222-8222-222222222222"),
			uuid.MustParse("22222222-2222-4222-8222-222222222223"),
			uuid.MustParse("22222222-2222-4222-8222-222222222224"),
		}
		for index, id := range workspaceIDs {
			created, createErr := workspaceMapper.Insert(ctx, insertAdminWorkspaceParams{
				UUID:             id.String(),
				ExternalID:       "wrkspc_mapper_" + string(rune('a'+index)),
				OrganizationUUID: organizationUUID.String(),
				Name:             "Mapper workspace",
				CreatedAt:        baseTime.Add(time.Duration(index) * time.Minute),
				CompartmentID:    "compartment_mapper",
				DisplayColor:     "#123456",
				DataResidency:    json.RawMessage(`{"region":"us"}`),
				Tags:             json.RawMessage(`[{"key":"team","value":"platform"}]`),
			})
			if createErr != nil || created.UUID != id.String() || created.ExternalKeyID != nil {
				t.Fatalf("Insert() = (%+v, %v)", created, createErr)
			}
			assertAdminWorkspaceJSONField(t, created.DataResidency, "region", "us")
		}

		foundByExternalID, findErr := workspaceMapper.FindByExternalID(
			ctx,
			organizationUUID.String(),
			"wrkspc_mapper_a",
		)
		if findErr != nil || foundByExternalID.UUID != workspaceUUID.String() {
			t.Fatalf("FindByExternalID() = (%+v, %v)", foundByExternalID, findErr)
		}
		foundByUUID, findErr := workspaceMapper.FindByUUID(
			ctx,
			organizationUUID.String(),
			workspaceUUID.String(),
		)
		if findErr != nil || foundByUUID.ExternalID != "wrkspc_mapper_a" {
			t.Fatalf("FindByUUID() = (%+v, %v)", foundByUUID, findErr)
		}

		listed, listErr := workspaceMapper.ListPage(ctx, organizationUUID.String(), false, nil, false, 2)
		if listErr != nil || len(listed) != 2 || listed[0].ExternalID != "wrkspc_mapper_c" {
			t.Fatalf("ListPage() = (%+v, %v)", listed, listErr)
		}
		anchor, found, anchorErr := workspaceMapper.FindPageAnchorByExternalID(
			ctx,
			organizationUUID.String(),
			"wrkspc_mapper_b",
		)
		if anchorErr != nil || !found {
			t.Fatalf("FindPageAnchorByExternalID() = (%+v, %t, %v)", anchor, found, anchorErr)
		}
		after, listErr := workspaceMapper.ListPage(ctx, organizationUUID.String(), false, &anchor, false, 2)
		if listErr != nil || len(after) != 1 || after[0].ExternalID != "wrkspc_mapper_a" {
			t.Fatalf("ListPage(after) = (%+v, %v)", after, listErr)
		}
		before, listErr := workspaceMapper.ListPage(ctx, organizationUUID.String(), false, &anchor, true, 2)
		if listErr != nil || len(before) != 1 || before[0].ExternalID != "wrkspc_mapper_c" {
			t.Fatalf("ListPage(before) = (%+v, %v)", before, listErr)
		}

		externalKeyID := "key_mapper"
		updated, updateErr := workspaceMapper.UpdateByExternalID(ctx, updateAdminWorkspaceParams{
			OrganizationUUID: organizationUUID.String(),
			ExternalID:       "wrkspc_mapper_a",
			Name:             "Updated workspace",
			DataResidency:    json.RawMessage(`{"region":"eu"}`),
			ExternalKeyID:    &externalKeyID,
			Tags:             json.RawMessage(`[{"key":"tier","value":"gold"}]`),
			UpdatedAt:        baseTime.Add(time.Hour),
		})
		if updateErr != nil || updated.ExternalKeyID == nil || *updated.ExternalKeyID != externalKeyID {
			t.Fatalf("UpdateByExternalID() = (%+v, %v)", updated, updateErr)
		}
		assertAdminWorkspaceJSONField(t, updated.DataResidency, "region", "eu")
		count, countErr := workspaceMapper.CountByExternalKeyID(
			ctx,
			organizationUUID.String(),
			externalKeyID,
		)
		if countErr != nil || count != 1 {
			t.Fatalf("CountByExternalKeyID() = (%d, %v), want 1, nil", count, countErr)
		}

		archived, archiveErr := workspaceMapper.ArchiveByExternalID(
			ctx,
			organizationUUID.String(),
			"wrkspc_mapper_a",
		)
		if archiveErr != nil || archived.ArchivedAt == nil {
			t.Fatalf("ArchiveByExternalID() = (%+v, %v)", archived, archiveErr)
		}
		active, listErr := workspaceMapper.ListPage(ctx, organizationUUID.String(), false, nil, false, 10)
		if listErr != nil || len(active) != 2 {
			t.Fatalf("ListPage(active) = (%+v, %v)", active, listErr)
		}
		all, listErr := workspaceMapper.ListPage(ctx, organizationUUID.String(), true, nil, false, 10)
		if listErr != nil || len(all) != 3 {
			t.Fatalf("ListPage(include archived) = (%+v, %v)", all, listErr)
		}
	})

	t.Run("success preserves member cursor update and soft delete semantics", func(t *testing.T) {
		userIDs := []uuid.UUID{
			uuid.MustParse("33333333-3333-4333-8333-333333333331"),
			uuid.MustParse("33333333-3333-4333-8333-333333333332"),
			uuid.MustParse("33333333-3333-4333-8333-333333333333"),
		}
		for index, userUUID := range userIDs {
			letter := string(rune('a' + index))
			created, createErr := memberMapper.Insert(ctx, insertAdminWorkspaceMemberParams{
				ExternalID:          "wsm_mapper_" + letter,
				OrganizationUUID:    organizationUUID.String(),
				WorkspaceUUID:       workspaceUUID.String(),
				WorkspaceExternalID: "wrkspc_mapper_a",
				UserUUID:            userUUID.String(),
				UserExternalID:      "user_mapper_" + letter,
				WorkspaceRole:       "workspace_user",
				CreatedAt:           baseTime.Add(time.Duration(index) * time.Minute),
			})
			if createErr != nil || created.UserUUID != userUUID.String() {
				t.Fatalf("Insert() = (%+v, %v)", created, createErr)
			}
		}

		listed, listErr := memberMapper.ListPage(
			ctx,
			organizationUUID.String(),
			workspaceUUID.String(),
			nil,
			false,
			2,
		)
		if listErr != nil || len(listed) != 2 || listed[0].UserExternalID != "user_mapper_c" {
			t.Fatalf("ListPage() = (%+v, %v)", listed, listErr)
		}
		anchor, found, anchorErr := memberMapper.FindPageAnchorByUserExternalID(
			ctx,
			workspaceUUID.String(),
			"user_mapper_b",
		)
		if anchorErr != nil || !found {
			t.Fatalf("FindPageAnchorByUserExternalID() = (%+v, %t, %v)", anchor, found, anchorErr)
		}
		after, listErr := memberMapper.ListPage(
			ctx,
			organizationUUID.String(),
			workspaceUUID.String(),
			&anchor,
			false,
			2,
		)
		if listErr != nil || len(after) != 1 || after[0].UserExternalID != "user_mapper_a" {
			t.Fatalf("ListPage(after) = (%+v, %v)", after, listErr)
		}
		before, listErr := memberMapper.ListPage(
			ctx,
			organizationUUID.String(),
			workspaceUUID.String(),
			&anchor,
			true,
			2,
		)
		if listErr != nil || len(before) != 1 || before[0].UserExternalID != "user_mapper_c" {
			t.Fatalf("ListPage(before) = (%+v, %v)", before, listErr)
		}

		updated, updateErr := memberMapper.UpdateRoleByUserExternalID(
			ctx,
			updateAdminWorkspaceMemberRoleParams{
				OrganizationUUID:    organizationUUID.String(),
				WorkspaceExternalID: "wrkspc_mapper_a",
				UserExternalID:      "user_mapper_a",
				WorkspaceRole:       "workspace_admin",
			},
		)
		if updateErr != nil || updated.WorkspaceRole != "workspace_admin" {
			t.Fatalf("UpdateRoleByUserExternalID() = (%+v, %v)", updated, updateErr)
		}
		deleted, deleteErr := memberMapper.SoftDeleteByUserExternalID(
			ctx,
			organizationUUID.String(),
			"wrkspc_mapper_a",
			"user_mapper_a",
		)
		if deleteErr != nil || deleted.UserExternalID != "user_mapper_a" {
			t.Fatalf("SoftDeleteByUserExternalID() = (%+v, %v)", deleted, deleteErr)
		}
		_, findErr := memberMapper.FindByWorkspaceAndUserUUID(
			ctx,
			organizationUUID.String(),
			deleted.WorkspaceUUID,
			deleted.UserUUID,
		)
		if !errors.Is(findErr, sql.ErrNoRows) {
			t.Fatalf("FindByWorkspaceAndUserUUID() after delete error = %v, want sql.ErrNoRows", findErr)
		}
		active, listErr := memberMapper.ListPage(
			ctx,
			organizationUUID.String(),
			workspaceUUID.String(),
			nil,
			false,
			10,
		)
		if listErr != nil || len(active) != 2 {
			t.Fatalf("ListPage() after delete = (%+v, %v)", active, listErr)
		}
	})
}

func assertAdminWorkspaceJSONField(t *testing.T, raw json.RawMessage, key, want string) {
	t.Helper()
	var value map[string]string
	if err := json.Unmarshal(raw, &value); err != nil || value[key] != want {
		t.Fatalf("JSON field %q = %q, want %q (raw: %s, error: %v)", key, value[key], want, raw, err)
	}
}

func TestGetAdminWorkspaceIdentifierCompatibilityPostgreSQL(t *testing.T) {
	databaseURL := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, databaseURL)
	if _, err := provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	store := &DB{mapperDB: yourbatis.NewDB(database, yourbatis.DialectPostgres)}
	now := time.Now().UTC().Truncate(time.Second)

	orgWithDefault := uuid.NewV4().String()
	orgWithoutDefault := uuid.NewV4().String()
	execMapperFixtureSQL(t, ctx, store.mapperDB, `INSERT INTO organizations (uuid, name) VALUES ($1, 'Org With Default'), ($2, 'Org Without Default')`, orgWithDefault, orgWithoutDefault)

	uuidExternalID := uuid.NewV4().String()
	uuidExternalWorkspaceUUID := uuid.NewV4().String()
	if _, err := store.CreateAdminWorkspace(ctx, AdminWorkspace{
		UUID: uuidExternalWorkspaceUUID, ExternalID: uuidExternalID, OrganizationUUID: orgWithDefault,
		Name: "UUID-shaped External ID", CreatedAt: now, DataResidency: json.RawMessage(`{}`), Tags: json.RawMessage(`[]`),
	}); err != nil {
		t.Fatal(err)
	}

	nonDefaultNamedDefaultUUID := uuid.NewV4().String()
	if _, err := store.CreateAdminWorkspace(ctx, AdminWorkspace{
		UUID: nonDefaultNamedDefaultUUID, ExternalID: "default", OrganizationUUID: orgWithoutDefault,
		Name: "Non-default Named Default", CreatedAt: now, DataResidency: json.RawMessage(`{}`), Tags: json.RawMessage(`[]`),
	}); err != nil {
		t.Fatal(err)
	}

	t.Run("UUID-shaped external_id resolves when external_id differs from uuid", func(t *testing.T) {
		got, err := store.GetAdminWorkspace(ctx, orgWithDefault, uuidExternalID)
		if err != nil || got.UUID != uuidExternalWorkspaceUUID || got.ExternalID != uuidExternalID {
			t.Fatalf("GetAdminWorkspace(uuid-shaped external_id) = (%+v, %v)", got, err)
		}
		gotByUUID, err := store.GetAdminWorkspace(ctx, orgWithDefault, uuidExternalWorkspaceUUID)
		if err != nil || gotByUUID.UUID != uuidExternalWorkspaceUUID {
			t.Fatalf("GetAdminWorkspace(actual uuid) = (%+v, %v)", gotByUUID, err)
		}
	})

	t.Run("default resolves non-default workspace with external_id default when no default exists", func(t *testing.T) {
		got, err := store.GetAdminWorkspace(ctx, orgWithoutDefault, "default")
		if err != nil || got.UUID != nonDefaultNamedDefaultUUID || got.IsDefault {
			t.Fatalf("GetAdminWorkspace(default fallback) = (%+v, %v)", got, err)
		}
	})

	t.Run("UUID collision between A uuid and B external_id fails closed", func(t *testing.T) {
		collidingAUUID := uuid.NewV4().String()
		collidingBUUID := uuid.NewV4().String()
		if _, err := store.CreateAdminWorkspace(ctx, AdminWorkspace{
			UUID: collidingAUUID, ExternalID: "wrkspc_collide_a", OrganizationUUID: orgWithDefault,
			Name: "Colliding A", CreatedAt: now, DataResidency: json.RawMessage(`{}`), Tags: json.RawMessage(`[]`),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreateAdminWorkspace(ctx, AdminWorkspace{
			UUID: collidingBUUID, ExternalID: collidingAUUID, OrganizationUUID: orgWithDefault,
			Name: "Colliding B", CreatedAt: now, DataResidency: json.RawMessage(`{}`), Tags: json.RawMessage(`[]`),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.GetAdminWorkspace(ctx, orgWithDefault, collidingAUUID); !errors.Is(err, yourbatis.ErrTooManyRows) {
			t.Fatalf("GetAdminWorkspace(colliding uuid) error = %v, want yourbatis.ErrTooManyRows", err)
		}
		gotBByUUID, err := store.GetAdminWorkspace(ctx, orgWithDefault, collidingBUUID)
		if err != nil || gotBByUUID.UUID != collidingBUUID || gotBByUUID.ExternalID != collidingAUUID {
			t.Fatalf("GetAdminWorkspace(non-colliding B uuid) = (%+v, %v)", gotBByUUID, err)
		}
	})

	t.Run("default resolves is_default workspace when no colliding external_id default exists", func(t *testing.T) {
		realDefaultUUID := uuid.NewV4().String()
		if _, err := store.CreateAdminWorkspace(ctx, AdminWorkspace{
			UUID: realDefaultUUID, ExternalID: "wrkspc_only_default", OrganizationUUID: orgWithDefault,
			Name: "Only Default", IsDefault: true, CreatedAt: now, DataResidency: json.RawMessage(`{}`), Tags: json.RawMessage(`[]`),
		}); err != nil {
			t.Fatal(err)
		}
		got, err := store.GetAdminWorkspace(ctx, orgWithDefault, "default")
		if err != nil || got.UUID != realDefaultUUID || !got.IsDefault {
			t.Fatalf("GetAdminWorkspace(default) = (%+v, %v)", got, err)
		}
	})

	t.Run("default fails closed when both is_default and distinct external_id default exist", func(t *testing.T) {
		realDefaultUUID := uuid.NewV4().String()
		if _, err := store.CreateAdminWorkspace(ctx, AdminWorkspace{
			UUID: realDefaultUUID, ExternalID: "wrkspc_real_default", OrganizationUUID: orgWithoutDefault,
			Name: "Real Default", IsDefault: true, CreatedAt: now, DataResidency: json.RawMessage(`{}`), Tags: json.RawMessage(`[]`),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.GetAdminWorkspace(ctx, orgWithoutDefault, "default"); !errors.Is(err, yourbatis.ErrTooManyRows) {
			t.Fatalf("GetAdminWorkspace(default collision) error = %v, want yourbatis.ErrTooManyRows", err)
		}
		gotNonDefault, err := store.GetAdminWorkspace(ctx, orgWithoutDefault, nonDefaultNamedDefaultUUID)
		if err != nil || gotNonDefault.UUID != nonDefaultNamedDefaultUUID || gotNonDefault.ExternalID != "default" {
			t.Fatalf("GetAdminWorkspace(non-default uuid) = (%+v, %v)", gotNonDefault, err)
		}
	})
}

func TestGetBootstrapUserIdentifierCollisionPostgreSQL(t *testing.T) {
	databaseURL := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, databaseURL)
	if _, err := provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	store := &DB{mapperDB: yourbatis.NewDB(database, yourbatis.DialectPostgres)}

	orgUUID := uuid.NewV4().String()
	execMapperFixtureSQL(t, ctx, store.mapperDB, `INSERT INTO organizations (uuid, name) VALUES ($1, 'Bootstrap User Collision Org')`, orgUUID)

	userAUUID := "11111111-1111-4111-8111-111111111111"
	userBUUID := "22222222-2222-4222-8222-222222222222"
	userCUUID := "33333333-3333-4333-8333-333333333333"
	userDUUID := "44444444-4444-4444-8444-444444444444"
	derivedD := "user_444444444444444484444444"
	uniqueUUIDExternalID := "55555555-5555-4555-8555-555555555555"
	userEUUID := "66666666-6666-4666-8666-666666666666"

	execMapperFixtureSQL(
		t,
		ctx,
		store.mapperDB,
		`INSERT INTO users (uuid, external_id, organization_uuid, email, name, role) VALUES
			($1, 'user_a_plain', $7, 'a@example.org', 'User A', 'user'),
			($2, $1, $7, 'b@example.org', 'User B', 'user'),
			($3, $8, $7, 'c@example.org', 'User C', 'user'),
			($4, 'user_d_plain', $7, 'd@example.org', 'User D', 'user'),
			($5, $6, $7, 'e@example.org', 'User E', 'user')`,
		userAUUID, userBUUID, userCUUID, userDUUID, userEUUID, uniqueUUIDExternalID, orgUUID, derivedD,
	)

	t.Run("UUID collision between user uuid and another user external_id fails closed", func(t *testing.T) {
		if _, err := store.GetBootstrapUser(ctx, userAUUID); !errors.Is(err, yourbatis.ErrTooManyRows) {
			t.Fatalf("GetBootstrapUser(colliding uuid) error = %v, want yourbatis.ErrTooManyRows", err)
		}
	})

	t.Run("derived user_ id collision between external_id and another user uuid fails closed", func(t *testing.T) {
		if _, err := store.GetBootstrapUser(ctx, derivedD); !errors.Is(err, yourbatis.ErrTooManyRows) {
			t.Fatalf("GetBootstrapUser(colliding derived id) error = %v, want yourbatis.ErrTooManyRows", err)
		}
	})

	t.Run("non-colliding UUID, UUID-shaped external_id, and plain external_id resolve cleanly", func(t *testing.T) {
		gotB, err := store.GetBootstrapUser(ctx, userBUUID)
		if err != nil || gotB.UUID != userBUUID {
			t.Fatalf("GetBootstrapUser(userBUUID) = (%+v, %v)", gotB, err)
		}
		gotE, err := store.GetBootstrapUser(ctx, uniqueUUIDExternalID)
		if err != nil || gotE.UUID != userEUUID {
			t.Fatalf("GetBootstrapUser(uniqueUUIDExternalID) = (%+v, %v)", gotE, err)
		}
		gotA, err := store.GetBootstrapUser(ctx, "user_a_plain")
		if err != nil || gotA.UUID != userAUUID {
			t.Fatalf("GetBootstrapUser(user_a_plain) = (%+v, %v)", gotA, err)
		}
	})

	t.Run("GetBootstrapUserByUUID resolves exact User A under collision without ambiguity", func(t *testing.T) {
		gotA, err := store.GetBootstrapUserByUUID(ctx, userAUUID)
		if err != nil || gotA == nil || gotA.UUID != userAUUID || gotA.ExternalID != "user_a_plain" || gotA.Email != "a@example.org" {
			t.Fatalf("GetBootstrapUserByUUID(userAUUID) = (%+v, %v)", gotA, err)
		}
		gotTrimmed, err := store.GetBootstrapUserByUUID(ctx, "  "+userAUUID+"  ")
		if err != nil || gotTrimmed == nil || gotTrimmed.UUID != userAUUID || gotTrimmed.ExternalID != "user_a_plain" {
			t.Fatalf("GetBootstrapUserByUUID(trimmed userAUUID) = (%+v, %v)", gotTrimmed, err)
		}
		if _, err := store.GetBootstrapUserByUUID(ctx, "77777777-7777-4777-8777-777777777777"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetBootstrapUserByUUID(missing) error = %v, want ErrNotFound", err)
		}
	})
}

//go:build integration

package db

import (
	"errors"
	"os"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/yourbatis"
)

func TestProdRestartPreservesRevocationPostgres(t *testing.T) {
	databaseURL := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, provider := newIsolatedMigrationTestDatabase(t, databaseURL)
	if _, err := provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	store := &DB{mapperDB: yourbatis.NewDB(database, yourbatis.DialectPostgres)}

	bootstrap := config.BootstrapConfig{
		WorkspaceName:       "default",
		OrganizationName:    "default",
		WorkspaceExternalID: "workspace_default",
		UserExternalID:      "user_default",
		UserEmail:           "admin@example.local",
		UserName:            "Local Admin",
		APIKeyExternalID:    "api_key_default",
		SeedAPIKeys: []config.SeedAPIKey{
			{ExternalID: "apikey_prod_seed", Key: "sk-ant-prod-initial-secret"},
		},
	}

	if err := store.Seed(ctx, bootstrap); err != nil {
		t.Fatalf("initial seed: %v", err)
	}
	activeKey, err := store.GetAPIKey(ctx, auth.HashAPIKey("sk-ant-prod-initial-secret"))
	if err != nil {
		t.Fatalf("seeded key not active: %v", err)
	}
	if err := store.UpdateAdminAPIKey(ctx, activeKey.OrganizationUUID.String(), "apikey_prod_seed", false, "", true, "inactive"); err != nil {
		t.Fatalf("disable seeded key: %v", err)
	}

	var hashBefore string
	if err := database.QueryRowContext(ctx, "SELECT key_hash FROM api_keys WHERE external_id = $1", "apikey_prod_seed").Scan(&hashBefore); err != nil {
		t.Fatal(err)
	}

	restartedWithSeed := bootstrap
	restartedWithSeed.SeedAPIKeys = []config.SeedAPIKey{
		{ExternalID: "apikey_prod_seed", Key: "sk-ant-prod-replacement-secret"},
	}
	if err := store.Seed(ctx, restartedWithSeed); err != nil {
		t.Fatalf("restart 1 seed: %v", err)
	}

	restartedEmpty := bootstrap
	restartedEmpty.SeedAPIKeys = nil
	if err := store.Seed(ctx, restartedEmpty); err != nil {
		t.Fatalf("restart 2 seed: %v", err)
	}

	var hashAfter, statusAfter string
	if err := database.QueryRowContext(ctx, "SELECT key_hash, status FROM api_keys WHERE external_id = $1", "apikey_prod_seed").Scan(&hashAfter, &statusAfter); err != nil {
		t.Fatal(err)
	}
	if statusAfter != "inactive" {
		t.Fatalf("seed restart reactivated disabled key: status = %q, want inactive", statusAfter)
	}
	if hashAfter != hashBefore {
		t.Fatalf("seed restart overwrote key_hash: got %q, want %q", hashAfter, hashBefore)
	}
	if _, err := store.GetAPIKey(ctx, auth.HashAPIKey("sk-ant-prod-initial-secret")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("disabled initial key still active: %v", err)
	}
	if _, err := store.GetAPIKey(ctx, auth.HashAPIKey("sk-ant-prod-replacement-secret")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("disabled replacement key became active: %v", err)
	}
	if _, err := store.GetAPIKey(ctx, auth.HashAPIKey(config.DefaultAPIKey)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("default dev key unexpectedly exists: %v", err)
	}
}

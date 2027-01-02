package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDatabaseConfigYAMLFixtureLoading(t *testing.T) {
	baseYAML := func(dbBlock string) string {
		return strings.Join([]string{
			"env: dev",
			"server:",
			"  addr: 127.0.0.1:38080",
			"database:",
			"  url: postgres://oma:oma@127.0.0.1:5432/oma?sslmode=disable",
			dbBlock,
			"redis:",
			"  url: redis://127.0.0.1:6379/0",
			"nats:",
			"  url: nats://127.0.0.1:4222",
			"storage:",
			"  type: s3",
			"  s3:",
			"    endpoint: http://127.0.0.1:9000",
			"    bucket: oma",
			"    region: us-east-1",
			"    access_key_id: test",
			"    secret_access_key: test",
			"code_session:",
			"  upstream_proxy_mitm_enabled: false",
			"vault:",
			"  master_key:",
			"    local:",
			"      kek: MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
			"      version: 1",
		}, "\n")
	}
	loadFixture := func(t *testing.T, dbBlock string) (Config, error) {
		t.Helper()
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.yaml")
		if err := os.WriteFile(cfgPath, []byte(baseYAML(dbBlock)), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CONFIG_FILE", cfgPath)
		return Load()
	}

	t.Run("omitted optional minima remain nil", func(t *testing.T) {
		cfg, err := loadFixture(t, "")
		if err != nil {
			t.Fatalf("Load omitted: %v", err)
		}
		if cfg.Database.MinConns != nil || cfg.Database.RiverMinConns != nil {
			t.Fatalf("omitted minima = (%v, %v), want (nil, nil)", cfg.Database.MinConns, cfg.Database.RiverMinConns)
		}
	})

	t.Run("explicit zero minima and valid timeouts are preserved", func(t *testing.T) {
		cfg, err := loadFixture(t, strings.Join([]string{
			"  max_conns: 32",
			"  min_conns: 0",
			"  river_max_conns: 12",
			"  river_min_conns: 0",
			"  listener_max_conns: 2",
			"  statement_timeout: 15s",
			"  lock_timeout: 2s",
			"  idle_in_transaction_session_timeout: 10s",
		}, "\n"))
		if err != nil {
			t.Fatalf("Load explicit zero: %v", err)
		}
		if cfg.Database.MinConns == nil || *cfg.Database.MinConns != 0 {
			t.Fatalf("MinConns = %v, want *0", cfg.Database.MinConns)
		}
		if cfg.Database.RiverMinConns == nil || *cfg.Database.RiverMinConns != 0 {
			t.Fatalf("RiverMinConns = %v, want *0", cfg.Database.RiverMinConns)
		}
		if cfg.Database.MaxConns != 32 || cfg.Database.RiverMaxConns != 12 || cfg.Database.ListenerMaxConns != 2 {
			t.Fatalf("max bounds = (%d, %d, %d)", cfg.Database.MaxConns, cfg.Database.RiverMaxConns, cfg.Database.ListenerMaxConns)
		}
		if cfg.Database.StatementTimeout != 15*time.Second || cfg.Database.LockTimeout != 2*time.Second || cfg.Database.IdleInTransactionSessionTimeout != 10*time.Second {
			t.Fatalf("timeouts = (%s, %s, %s)", cfg.Database.StatementTimeout, cfg.Database.LockTimeout, cfg.Database.IdleInTransactionSessionTimeout)
		}
	})

	for _, tc := range []struct {
		name    string
		dbBlock string
		wantErr string
	}{
		{"negative min_conns", "  min_conns: -1", "database.min_conns must be >= 0"},
		{"negative river_min_conns", "  river_min_conns: -1", "database.river_min_conns must be >= 0"},
		{"negative max_conns", "  max_conns: -2", "database.max_conns must be >= 0"},
		{"min exceeds max", "  max_conns: 4\n  min_conns: 8", "database.min_conns (8) exceeds database.max_conns (4)"},
		{"river min exceeds max", "  river_max_conns: 4\n  river_min_conns: 6", "database.river_min_conns (6) exceeds database.river_max_conns (4)"},
		{"sub-millisecond statement_timeout", "  statement_timeout: 500us", "database.statement_timeout must be at least 1ms"},
		{"sub-millisecond lock_timeout", "  lock_timeout: 250us", "database.lock_timeout must be at least 1ms"},
		{"negative idle_in_transaction_session_timeout", "  idle_in_transaction_session_timeout: -1s", "database.idle_in_transaction_session_timeout must be >= 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := loadFixture(t, tc.dbBlock); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Load(%s) error = %v, want %q", tc.name, err, tc.wantErr)
			}
		})
	}
}

package db

import (
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
)

func TestHasPoolParamFormats(t *testing.T) {
	tests := []struct {
		name, dsn, key string
		want           bool
	}{
		{"url without", "postgres://user:pass@localhost:5432/oma?sslmode=disable", "pool_max_conns", false},
		{"url with max", "postgres://user:pass@localhost:5432/oma?sslmode=disable&pool_max_conns=20", "pool_max_conns", true},
		{"url with min", "postgres://user:pass@localhost:5432/oma?sslmode=disable&pool_min_conns=0", "pool_min_conns", true},
		{"libpq without", "host=localhost port=5432 user=oma dbname=oma sslmode=disable", "pool_max_conns", false},
		{"libpq with max", "host=localhost dbname=oma pool_max_conns=20", "pool_max_conns", true},
		{"libpq quoted", "host=localhost dbname=oma pool_max_conns='20'", "pool_max_conns", true},
		{"libpq password decoy", "host=localhost dbname=oma password='foo pool_max_conns=20'", "pool_max_conns", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasPoolParam(tc.dsn, tc.key); got != tc.want {
				t.Fatalf("hasPoolParam(%q, %q) = %t, want %t", tc.dsn, tc.key, got, tc.want)
			}
		})
	}
}

func TestDBPoolMaxConnsConfig(t *testing.T) {
	tests := []struct {
		name, dsn        string
		defaults         poolDefaults
		wantMax, wantMin int32
	}{
		{"server url defaults", "postgres://u:p@localhost:5432/oma?sslmode=disable", serverDBPoolDefaults, 48, 4},
		{"cli url defaults", "postgres://u:p@localhost:5432/oma?sslmode=disable", cliDBPoolDefaults, 4, 0},
		{"server explicit max", "postgres://u:p@localhost:5432/oma?pool_max_conns=40", serverDBPoolDefaults, 40, 4},
		{"server explicit min zero", "postgres://u:p@localhost:5432/oma?pool_min_conns=0", serverDBPoolDefaults, 48, 0},
		{"url explicit max and min", "postgres://u:p@localhost:5432/oma?pool_max_conns=12&pool_min_conns=8", serverDBPoolDefaults, 12, 8},
		{"libpq server defaults", "host=localhost port=5432 user=oma dbname=oma sslmode=disable", serverDBPoolDefaults, 48, 4},
		{"libpq explicit max", "host=localhost dbname=oma pool_max_conns=20", serverDBPoolDefaults, 20, 4},
		{"libpq clamps default min", "host=localhost dbname=oma pool_max_conns=2", serverDBPoolDefaults, 2, 2},
		{"cli explicit max and min", "postgres://u:p@localhost:5432/oma?pool_max_conns=6&pool_min_conns=2", cliDBPoolDefaults, 6, 2},
		{"river pool ignores api dsn bounds", "postgres://u:p@localhost:5432/oma?pool_max_conns=80&pool_min_conns=10", serverRiverPoolDefaults, 16, 2},
		{"listener pool ignores api dsn bounds", "postgres://u:p@localhost:5432/oma?pool_max_conns=80&pool_min_conns=10", serverListenerPoolDefaults, 2, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			poolCfg, err := parsePoolConfig(tc.dsn, tc.defaults)
			if err != nil {
				t.Fatalf("parsePoolConfig(%q) error = %v", tc.dsn, err)
			}
			if poolCfg.MaxConns != tc.wantMax || poolCfg.MinConns != tc.wantMin || poolCfg.MinIdleConns != 0 {
				t.Fatalf("got (max=%d, min=%d, minIdle=%d), want (%d, %d, 0)", poolCfg.MaxConns, poolCfg.MinConns, poolCfg.MinIdleConns, tc.wantMax, tc.wantMin)
			}
		})
	}
}

func TestDBPoolConfigValidationAndMaintenance(t *testing.T) {
	for _, tc := range []struct {
		name, dsn, wantErr string
		defaults           poolDefaults
	}{
		{"min exceeds explicit max", "postgres://u:p@localhost:5432/oma?pool_max_conns=4&pool_min_conns=8", "pool_min_conns (8) exceeds pool_max_conns (4)", serverDBPoolDefaults},
		{"min exceeds cli default max", "postgres://u:p@localhost:5432/oma?pool_min_conns=6", "pool_min_conns (6) exceeds pool_max_conns (4)", cliDBPoolDefaults},
		{"negative min", "postgres://u:p@localhost:5432/oma?pool_min_conns=-1", "pool_min_conns (-1) must be >= 0", serverDBPoolDefaults},
		{"negative min idle", "postgres://u:p@localhost:5432/oma?pool_min_idle_conns=-1", "pool_min_idle_conns (-1) must be >= 0", serverDBPoolDefaults},
		{"min idle exceeds max", "postgres://u:p@localhost:5432/oma?pool_max_conns=4&pool_min_idle_conns=5", "pool_min_idle_conns (5) exceeds pool_max_conns (4)", serverDBPoolDefaults},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parsePoolConfig(tc.dsn, tc.defaults); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("parsePoolConfig(%q) error = %v, want %q", tc.dsn, err, tc.wantErr)
			}
		})
	}
	poolCfg, err := parseMaintenancePoolConfig("postgres://u:p@localhost:5432/postgres?pool_max_conns=40&pool_min_conns=4&pool_min_idle_conns=2")
	if err != nil || poolCfg.MaxConns != 1 || poolCfg.MinConns != 0 || poolCfg.MinIdleConns != 0 {
		t.Fatalf("maintenance pool = (%+v, %v), want (1, 0, 0)", poolCfg, err)
	}
}

func TestDBPoolSessionTimeoutsAndMigrationConfig(t *testing.T) {
	apiCfg, err := parsePoolConfig("postgres://u:p@localhost:5432/oma?sslmode=disable", serverDBPoolDefaults)
	if err != nil {
		t.Fatal(err)
	}
	if apiCfg.ConnConfig.RuntimeParams["statement_timeout"] != "30000" ||
		apiCfg.ConnConfig.RuntimeParams["lock_timeout"] != "5000" ||
		apiCfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] != "30000" {
		t.Fatalf("api timeouts = %#v", apiCfg.ConnConfig.RuntimeParams)
	}
	if apiCfg.HealthCheckPeriod != defaultPoolHealthCheckPeriod || apiCfg.MaxConnLifetime != defaultPoolMaxConnLifetime || apiCfg.MaxConnIdleTime != defaultPoolMaxConnIdleTime {
		t.Fatalf("api pool timings = (%s, %s, %s)", apiCfg.HealthCheckPeriod, apiCfg.MaxConnLifetime, apiCfg.MaxConnIdleTime)
	}

	riverCfg, err := parsePoolConfig("postgres://u:p@localhost:5432/oma?sslmode=disable", serverRiverPoolDefaults)
	if err != nil {
		t.Fatal(err)
	}
	if riverCfg.ConnConfig.RuntimeParams["statement_timeout"] != "60000" || riverCfg.MaxConns != 16 {
		t.Fatalf("river cfg = max=%d params=%#v", riverCfg.MaxConns, riverCfg.ConnConfig.RuntimeParams)
	}

	listenerCfg, err := parsePoolConfig("postgres://u:p@localhost:5432/oma?statement_timeout=10000", serverListenerPoolDefaults)
	if err != nil {
		t.Fatal(err)
	}
	if listenerCfg.ConnConfig.RuntimeParams["statement_timeout"] != "0" || listenerCfg.MaxConns != 2 {
		t.Fatalf("listener cfg = max=%d params=%#v", listenerCfg.MaxConns, listenerCfg.ConnConfig.RuntimeParams)
	}

	overrideCfg, err := parsePoolConfig("postgres://u:p@localhost:5432/oma?statement_timeout=9000&options=-c%20lock_timeout=2000", serverDBPoolDefaults)
	if err != nil {
		t.Fatal(err)
	}
	if overrideCfg.ConnConfig.RuntimeParams["statement_timeout"] != "9000" {
		t.Fatalf("dsn statement_timeout overridden: %#v", overrideCfg.ConnConfig.RuntimeParams)
	}
	if _, injected := overrideCfg.ConnConfig.RuntimeParams["lock_timeout"]; injected {
		t.Fatalf("options lock_timeout should not be duplicated: %#v", overrideCfg.ConnConfig.RuntimeParams)
	}
	if hasRuntimeParam(map[string]string{"options": "-c my_statement_timeout=100"}, "statement_timeout") {
		t.Fatal("hasRuntimeParam matched suffix collision")
	}
	if !hasRuntimeParam(map[string]string{"options": "--statement_timeout=100"}, "statement_timeout") {
		t.Fatal("hasRuntimeParam missed --key=val option")
	}

	migCfg := migrationPoolConfig(apiCfg)
	if migCfg.MaxConns != 1 || migCfg.MinConns != 0 ||
		migCfg.ConnConfig.RuntimeParams["statement_timeout"] != "0" ||
		migCfg.ConnConfig.RuntimeParams["lock_timeout"] != "5000" ||
		migCfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] != "0" {
		t.Fatalf("migration cfg = max=%d min=%d params=%#v", migCfg.MaxConns, migCfg.MinConns, migCfg.ConnConfig.RuntimeParams)
	}
	if apiCfg.ConnConfig.RuntimeParams["statement_timeout"] != "30000" {
		t.Fatal("migrationPoolConfig mutated base pool config")
	}

	minEight := int32(8)
	minThree := int32(3)
	custom := config.DatabaseConfig{
		MaxConns:                        64,
		MinConns:                        &minEight,
		RiverMaxConns:                   12,
		RiverMinConns:                   &minThree,
		ListenerMaxConns:                3,
		StatementTimeout:                15 * time.Second,
		LockTimeout:                     3 * time.Second,
		IdleInTransactionSessionTimeout: 20 * time.Second,
	}
	resolvedAPI := applyServerDatabaseConfig(serverDBPoolDefaults, custom)
	resolvedRiver := applyRiverDatabaseConfig(serverRiverPoolDefaults, custom)
	resolvedListener := applyListenerDatabaseConfig(serverListenerPoolDefaults, custom)
	if resolvedAPI.maxConns != 64 || resolvedAPI.minConns != 8 || resolvedAPI.statementTimeout != 15*time.Second || resolvedAPI.lockTimeout != 3*time.Second || resolvedAPI.idleInTransactionSessionTimeout != 20*time.Second {
		t.Fatalf("resolvedAPI = %+v", resolvedAPI)
	}
	if resolvedRiver.maxConns != 12 || resolvedRiver.minConns != 3 || resolvedRiver.lockTimeout != 3*time.Second {
		t.Fatalf("resolvedRiver = %+v", resolvedRiver)
	}
	if resolvedListener.maxConns != 3 || resolvedListener.statementTimeout != 0 {
		t.Fatalf("resolvedListener = %+v", resolvedListener)
	}

	zero := int32(0)
	zeroMin := config.DatabaseConfig{MinConns: &zero, RiverMinConns: &zero}
	if got := applyServerDatabaseConfig(serverDBPoolDefaults, zeroMin); got.minConns != 0 {
		t.Fatalf("explicit API min_conns=0 resolved to %d", got.minConns)
	}
	if got := applyRiverDatabaseConfig(serverRiverPoolDefaults, zeroMin); got.minConns != 0 {
		t.Fatalf("explicit River river_min_conns=0 resolved to %d", got.minConns)
	}
	subMS := serverDBPoolDefaults
	subMS.statementTimeout = 500 * time.Microsecond
	if _, err := parsePoolConfig("postgres://u:p@localhost:5432/oma?sslmode=disable", subMS); err == nil || !strings.Contains(err.Error(), "at least 1ms") {
		t.Fatalf("sub-ms statement_timeout error = %v, want at least 1ms", err)
	}
}

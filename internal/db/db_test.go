package db

import (
	"strings"
	"testing"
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
		{"server url defaults", "postgres://u:p@localhost:5432/oma?sslmode=disable", serverDBPoolDefaults, 25, 4},
		{"cli url defaults", "postgres://u:p@localhost:5432/oma?sslmode=disable", cliDBPoolDefaults, 4, 0},
		{"server explicit max", "postgres://u:p@localhost:5432/oma?pool_max_conns=40", serverDBPoolDefaults, 40, 4},
		{"server explicit min zero", "postgres://u:p@localhost:5432/oma?pool_min_conns=0", serverDBPoolDefaults, 25, 0},
		{"url explicit max and min", "postgres://u:p@localhost:5432/oma?pool_max_conns=12&pool_min_conns=8", serverDBPoolDefaults, 12, 8},
		{"libpq server defaults", "host=localhost port=5432 user=oma dbname=oma sslmode=disable", serverDBPoolDefaults, 25, 4},
		{"libpq explicit max", "host=localhost dbname=oma pool_max_conns=20", serverDBPoolDefaults, 20, 4},
		{"libpq clamps default min", "host=localhost dbname=oma pool_max_conns=2", serverDBPoolDefaults, 2, 2},
		{"cli explicit max and min", "postgres://u:p@localhost:5432/oma?pool_max_conns=6&pool_min_conns=2", cliDBPoolDefaults, 6, 2},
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

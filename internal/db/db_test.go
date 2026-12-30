package db

import (
	"strings"
	"testing"
)

func TestHasPoolParamFormats(t *testing.T) {
	tests := []struct {
		name string
		dsn  string
		key  string
		want bool
	}{
		{
			name: "url without pool_max_conns",
			dsn:  "postgres://user:pass@localhost:5432/oma?sslmode=disable",
			key:  "pool_max_conns",
			want: false,
		},
		{
			name: "url with pool_max_conns",
			dsn:  "postgres://user:pass@localhost:5432/oma?sslmode=disable&pool_max_conns=20",
			key:  "pool_max_conns",
			want: true,
		},
		{
			name: "url with pool_min_conns",
			dsn:  "postgres://user:pass@localhost:5432/oma?sslmode=disable&pool_min_conns=0",
			key:  "pool_min_conns",
			want: true,
		},
		{
			name: "libpq without pool_max_conns",
			dsn:  "host=localhost port=5432 user=oma dbname=oma sslmode=disable",
			key:  "pool_max_conns",
			want: false,
		},
		{
			name: "libpq with pool_max_conns",
			dsn:  "host=localhost dbname=oma pool_max_conns=20",
			key:  "pool_max_conns",
			want: true,
		},
		{
			name: "libpq with quoted pool_max_conns",
			dsn:  "host=localhost dbname=oma pool_max_conns='20'",
			key:  "pool_max_conns",
			want: true,
		},
		{
			name: "libpq password containing pool_max_conns text",
			dsn:  "host=localhost dbname=oma password='foo pool_max_conns=20'",
			key:  "pool_max_conns",
			want: false,
		},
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
		name         string
		dsn          string
		defaults     poolDefaults
		wantMaxConns int32
		wantMinConns int32
	}{
		{
			name:         "server url uses server defaults",
			dsn:          "postgres://user:pass@localhost:5432/oma?sslmode=disable",
			defaults:     serverDBPoolDefaults,
			wantMaxConns: 25,
			wantMinConns: 4,
		},
		{
			name:         "cli url uses cli defaults",
			dsn:          "postgres://user:pass@localhost:5432/oma?sslmode=disable",
			defaults:     cliDBPoolDefaults,
			wantMaxConns: 4,
			wantMinConns: 0,
		},
		{
			name:         "server url honors explicit pool_max_conns",
			dsn:          "postgres://user:pass@localhost:5432/oma?pool_max_conns=40",
			defaults:     serverDBPoolDefaults,
			wantMaxConns: 40,
			wantMinConns: 4,
		},
		{
			name:         "server url honors explicit pool_min_conns zero",
			dsn:          "postgres://user:pass@localhost:5432/oma?pool_min_conns=0",
			defaults:     serverDBPoolDefaults,
			wantMaxConns: 25,
			wantMinConns: 0,
		},
		{
			name:         "url honors explicit pool_max_conns and pool_min_conns override",
			dsn:          "postgres://user:pass@localhost:5432/oma?pool_max_conns=12&pool_min_conns=8",
			defaults:     serverDBPoolDefaults,
			wantMaxConns: 12,
			wantMinConns: 8,
		},
		{
			name:         "libpq defaults to server pool",
			dsn:          "host=localhost port=5432 user=oma dbname=oma sslmode=disable",
			defaults:     serverDBPoolDefaults,
			wantMaxConns: 25,
			wantMinConns: 4,
		},
		{
			name:         "libpq honors explicit pool_max_conns",
			dsn:          "host=localhost dbname=oma pool_max_conns=20",
			defaults:     serverDBPoolDefaults,
			wantMaxConns: 20,
			wantMinConns: 4,
		},
		{
			name:         "libpq clamps default min conns to smaller explicit pool_max_conns",
			dsn:          "host=localhost dbname=oma pool_max_conns=2",
			defaults:     serverDBPoolDefaults,
			wantMaxConns: 2,
			wantMinConns: 2,
		},
		{
			name:         "cli url honors explicit pool_max_conns and pool_min_conns",
			dsn:          "postgres://user:pass@localhost:5432/oma?pool_max_conns=6&pool_min_conns=2",
			defaults:     cliDBPoolDefaults,
			wantMaxConns: 6,
			wantMinConns: 2,
		},
	}

	if serverDBPoolDefaults.maxConns != 25 || serverDBPoolDefaults.minConns != 4 {
		t.Fatalf("serverDBPoolDefaults = %+v, want {maxConns:25 minConns:4}", serverDBPoolDefaults)
	}
	if cliDBPoolDefaults.maxConns != 4 || cliDBPoolDefaults.minConns != 0 {
		t.Fatalf("cliDBPoolDefaults = %+v, want {maxConns:4 minConns:0}", cliDBPoolDefaults)
	}
	if maintenanceDBPoolDefaults.maxConns != 1 || maintenanceDBPoolDefaults.minConns != 0 {
		t.Fatalf("maintenanceDBPoolDefaults = %+v, want {maxConns:1 minConns:0}", maintenanceDBPoolDefaults)
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			poolCfg, err := parsePoolConfig(tc.dsn, tc.defaults)
			if err != nil {
				t.Fatalf("parsePoolConfig(%q) error = %v", tc.dsn, err)
			}
			if poolCfg.MaxConns != tc.wantMaxConns {
				t.Fatalf("MaxConns = %d, want %d", poolCfg.MaxConns, tc.wantMaxConns)
			}
			if poolCfg.MinConns != tc.wantMinConns {
				t.Fatalf("MinConns = %d, want %d", poolCfg.MinConns, tc.wantMinConns)
			}
			if poolCfg.MinIdleConns != 0 {
				t.Fatalf("MinIdleConns = %d, want 0", poolCfg.MinIdleConns)
			}
		})
	}
}

func TestDBPoolConfigValidation(t *testing.T) {
	tests := []struct {
		name     string
		dsn      string
		defaults poolDefaults
		wantErr  string
	}{
		{
			name:     "explicit pool_min_conns exceeds explicit pool_max_conns",
			dsn:      "postgres://user:pass@localhost:5432/oma?pool_max_conns=4&pool_min_conns=8",
			defaults: serverDBPoolDefaults,
			wantErr:  "pool_min_conns (8) exceeds pool_max_conns (4)",
		},
		{
			name:     "explicit pool_min_conns exceeds cli default pool_max_conns",
			dsn:      "postgres://user:pass@localhost:5432/oma?pool_min_conns=6",
			defaults: cliDBPoolDefaults,
			wantErr:  "pool_min_conns (6) exceeds pool_max_conns (4)",
		},
		{
			name:     "negative pool_min_conns rejected",
			dsn:      "postgres://user:pass@localhost:5432/oma?pool_min_conns=-1",
			defaults: serverDBPoolDefaults,
			wantErr:  "pool_min_conns (-1) must be >= 0",
		},
		{
			name:     "negative pool_min_idle_conns rejected",
			dsn:      "postgres://user:pass@localhost:5432/oma?pool_min_idle_conns=-1",
			defaults: serverDBPoolDefaults,
			wantErr:  "pool_min_idle_conns (-1) must be >= 0",
		},
		{
			name:     "both negative minima rejected",
			dsn:      "postgres://user:pass@localhost:5432/oma?pool_min_conns=-1&pool_min_idle_conns=-1",
			defaults: serverDBPoolDefaults,
			wantErr:  "pool_min_conns (-1) must be >= 0",
		},
		{
			name:     "explicit pool_min_idle_conns exceeds pool_max_conns",
			dsn:      "postgres://user:pass@localhost:5432/oma?pool_max_conns=4&pool_min_idle_conns=5",
			defaults: serverDBPoolDefaults,
			wantErr:  "pool_min_idle_conns (5) exceeds pool_max_conns (4)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parsePoolConfig(tc.dsn, tc.defaults); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("parsePoolConfig(%q) error = %v, want substring %q", tc.dsn, err, tc.wantErr)
			}
		})
	}
}

func TestMaintenancePoolConfigIgnoresTargetPoolSizing(t *testing.T) {
	dsn := "postgres://user:pass@localhost:5432/postgres?pool_max_conns=40&pool_min_conns=4&pool_min_idle_conns=2"
	poolCfg, err := parseMaintenancePoolConfig(dsn)
	if err != nil {
		t.Fatalf("parseMaintenancePoolConfig() error = %v", err)
	}
	if poolCfg.MaxConns != 1 || poolCfg.MinConns != 0 || poolCfg.MinIdleConns != 0 {
		t.Fatalf("maintenance pool config = (max=%d, min=%d, minIdle=%d), want (1, 0, 0)", poolCfg.MaxConns, poolCfg.MinConns, poolCfg.MinIdleConns)
	}
}

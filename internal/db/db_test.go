package db

import "testing"

func TestHasPoolMaxConnsParamFormats(t *testing.T) {
	tests := []struct {
		name string
		dsn  string
		want bool
	}{
		{
			name: "url without pool_max_conns",
			dsn:  "postgres://user:pass@localhost:5432/oma?sslmode=disable",
			want: false,
		},
		{
			name: "url with pool_max_conns",
			dsn:  "postgres://user:pass@localhost:5432/oma?sslmode=disable&pool_max_conns=20",
			want: true,
		},
		{
			name: "libpq without pool_max_conns",
			dsn:  "host=localhost port=5432 user=oma dbname=oma sslmode=disable",
			want: false,
		},
		{
			name: "libpq with pool_max_conns",
			dsn:  "host=localhost dbname=oma pool_max_conns=20",
			want: true,
		},
		{
			name: "libpq with quoted pool_max_conns",
			dsn:  "host=localhost dbname=oma pool_max_conns='20'",
			want: true,
		},
		{
			name: "libpq password containing pool_max_conns text",
			dsn:  "host=localhost dbname=oma password='foo pool_max_conns=20'",
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasPoolParam(tc.dsn, "pool_max_conns"); got != tc.want {
				t.Fatalf("hasPoolParam(%q, pool_max_conns) = %t, want %t", tc.dsn, got, tc.want)
			}
		})
	}
}

func TestDBPoolMaxConnsConfig(t *testing.T) {
	tests := []struct {
		name         string
		dsn          string
		wantMaxConns int32
		wantMinConns int32
	}{
		{
			name:         "url defaults to defaultDBPoolMaxConns and defaultDBPoolMinConns",
			dsn:          "postgres://user:pass@localhost:5432/oma?sslmode=disable",
			wantMaxConns: defaultDBPoolMaxConns,
			wantMinConns: defaultDBPoolMinConns,
		},
		{
			name:         "url honors explicit pool_max_conns",
			dsn:          "postgres://user:pass@localhost:5432/oma?pool_max_conns=20",
			wantMaxConns: 20,
			wantMinConns: defaultDBPoolMinConns,
		},
		{
			name:         "url honors explicit pool_min_conns",
			dsn:          "postgres://user:pass@localhost:5432/oma?pool_min_conns=0&pool_max_conns=20",
			wantMaxConns: 20,
			wantMinConns: 0,
		},
		{
			name:         "libpq defaults to defaultDBPoolMaxConns and defaultDBPoolMinConns",
			dsn:          "host=localhost port=5432 user=oma dbname=oma sslmode=disable",
			wantMaxConns: defaultDBPoolMaxConns,
			wantMinConns: defaultDBPoolMinConns,
		},
		{
			name:         "libpq honors explicit pool_max_conns",
			dsn:          "host=localhost dbname=oma pool_max_conns=20",
			wantMaxConns: 20,
			wantMinConns: defaultDBPoolMinConns,
		},
		{
			name:         "libpq clamps default min_conns to explicit smaller pool_max_conns",
			dsn:          "host=localhost dbname=oma pool_max_conns=2",
			wantMaxConns: 2,
			wantMinConns: 2,
		},
	}

	if defaultDBPoolMaxConns != 40 {
		t.Fatalf("defaultDBPoolMaxConns = %d, want 40", defaultDBPoolMaxConns)
	}
	if defaultDBPoolMinConns != 4 {
		t.Fatalf("defaultDBPoolMinConns = %d, want 4", defaultDBPoolMinConns)
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			poolCfg, err := parsePoolConfig(tc.dsn)
			if err != nil {
				t.Fatalf("parsePoolConfig(%q) error = %v", tc.dsn, err)
			}
			if poolCfg.MaxConns != tc.wantMaxConns {
				t.Fatalf("MaxConns = %d, want %d", poolCfg.MaxConns, tc.wantMaxConns)
			}
			if poolCfg.MinConns != tc.wantMinConns {
				t.Fatalf("MinConns = %d, want %d", poolCfg.MinConns, tc.wantMinConns)
			}
		})
	}
}

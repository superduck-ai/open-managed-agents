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
			if got := hasPoolMaxConnsParam(tc.dsn); got != tc.want {
				t.Fatalf("hasPoolMaxConnsParam(%q) = %t, want %t", tc.dsn, got, tc.want)
			}
		})
	}
}

func TestDBPoolMaxConnsConfig(t *testing.T) {
	tests := []struct {
		name         string
		dsn          string
		wantMaxConns int32
	}{
		{
			name:         "url defaults to defaultDBPoolMaxConns",
			dsn:          "postgres://user:pass@localhost:5432/oma?sslmode=disable",
			wantMaxConns: defaultDBPoolMaxConns,
		},
		{
			name:         "url honors explicit pool_max_conns",
			dsn:          "postgres://user:pass@localhost:5432/oma?pool_max_conns=20",
			wantMaxConns: 20,
		},
		{
			name:         "libpq defaults to defaultDBPoolMaxConns",
			dsn:          "host=localhost port=5432 user=oma dbname=oma sslmode=disable",
			wantMaxConns: defaultDBPoolMaxConns,
		},
		{
			name:         "libpq honors explicit pool_max_conns",
			dsn:          "host=localhost dbname=oma pool_max_conns=20",
			wantMaxConns: 20,
		},
		{
			name:         "libpq honors explicit smaller pool_max_conns",
			dsn:          "host=localhost dbname=oma pool_max_conns=5",
			wantMaxConns: 5,
		},
	}

	if defaultDBPoolMaxConns != 10 {
		t.Fatalf("defaultDBPoolMaxConns = %d, want 10", defaultDBPoolMaxConns)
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
		})
	}
}

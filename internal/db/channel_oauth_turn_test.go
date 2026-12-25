package db

import "testing"

func TestChannelAllowsOAuthTurn(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mounts   string
		provider string
		want     bool
	}{
		{"匹配个人客户端", `{"personal_oauth_providers":[{"provider":"custom:docs","trigger":"pairing"},{"provider":"custom:calendar","trigger":"on_demand"}]}`, "custom:calendar", true},
		{"未启用客户端", `{"personal_oauth_providers":[{"provider":"custom:docs","trigger":"pairing"}]}`, "custom:calendar", false},
		{"旧配置字段", `{"pairing_oauth_provider":"custom:docs"}`, "custom:docs", true},
		{"旧配置不匹配", `{"pairing_oauth_provider":"custom:docs"}`, "custom:calendar", false},
		{"空配置", `{}`, "custom:docs", false},
		{"非法配置", `{`, "custom:docs", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := channelAllowsOAuthTurn(tc.mounts, tc.provider); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

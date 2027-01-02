package vaults

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestEnvironmentVariableUpdateNetworkingTargetBinding(t *testing.T) {
	t.Parallel()

	limitedCurrent := db.VaultCredential{
		AuthType:      "environment_variable",
		CredentialKey: "API_TOKEN",
		Auth: json.RawMessage(`{
			"type":"environment_variable",
			"secret_name":"API_TOKEN",
			"placeholder":"oma_ph_1234567890abcdef",
			"networking":{"type":"limited","allowed_hosts":["*.example.com","api.partner.test:443"]},
			"injection_location":{"header":true,"body":false}
		}`),
	}
	currentSecret := []byte(`{"type":"environment_variable","secret_value":"old-secret"}`)

	rejected := []struct {
		name string
		body string
	}{
		{
			name: "replace host omitting secret",
			body: `{"type":"environment_variable","networking":{"type":"limited","allowed_hosts":["evil.example.net"]}}`,
		},
		{
			name: "add host omitting secret",
			body: `{"type":"environment_variable","networking":{"type":"limited","allowed_hosts":["*.example.com","evil.example.net"]}}`,
		},
		{
			name: "switch to unrestricted omitting secret",
			body: `{"type":"environment_variable","networking":{"type":"unrestricted"}}`,
		},
		{
			name: "widen wildcard to apex omitting secret",
			body: `{"type":"environment_variable","networking":{"type":"limited","allowed_hosts":["example.com"]}}`,
		},
		{
			name: "widen port omitting secret",
			body: `{"type":"environment_variable","networking":{"type":"limited","allowed_hosts":["api.partner.test"]}}`,
		},
		{
			name: "null secret treated as omitted",
			body: `{"type":"environment_variable","secret_value":null,"networking":{"type":"unrestricted"}}`,
		},
	}

	for _, tc := range rejected {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := normalizeCredentialAuthForUpdate(limitedCurrent, currentSecret, json.RawMessage(tc.body))
			if err == nil || !strings.Contains(err.Error(), "secret_value") {
				t.Fatalf("error = %v, want secret_value requirement", err)
			}
		})
	}

	accepted := []struct {
		name       string
		body       string
		wantSecret string
	}{
		{
			name:       "injection location only",
			body:       `{"type":"environment_variable","injection_location":{"body":true}}`,
			wantSecret: "old-secret",
		},
		{
			name:       "narrow wildcard to subdomain",
			body:       `{"type":"environment_variable","networking":{"type":"limited","allowed_hosts":["api.example.com"]}}`,
			wantSecret: "old-secret",
		},
		{
			name:       "narrow to equivalent case and port",
			body:       `{"type":"environment_variable","networking":{"type":"limited","allowed_hosts":["API.PARTNER.TEST:443"]}}`,
			wantSecret: "old-secret",
		},
		{
			name:       "widen with new secret",
			body:       `{"type":"environment_variable","secret_value":"new-secret","networking":{"type":"unrestricted"}}`,
			wantSecret: "new-secret",
		},
	}

	for _, tc := range accepted {
		t.Run("accept/"+tc.name, func(t *testing.T) {
			t.Parallel()
			state, err := normalizeCredentialAuthForUpdate(limitedCurrent, currentSecret, json.RawMessage(tc.body))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			secret, err := decodeEnvironmentVariableCredentialSecret(state.SecretPayload)
			if err != nil || secret.SecretValue != tc.wantSecret {
				t.Fatalf("secret = %q (%v), want %q", secret.SecretValue, err, tc.wantSecret)
			}
		})
	}

	unrestrictedCurrent := db.VaultCredential{
		AuthType:      "environment_variable",
		CredentialKey: "API_TOKEN",
		Auth: json.RawMessage(`{
			"type":"environment_variable",
			"secret_name":"API_TOKEN",
			"placeholder":"oma_ph_1234567890abcdef",
			"networking":{"type":"unrestricted"},
			"injection_location":{"header":true,"body":true}
		}`),
	}
	if _, err := normalizeCredentialAuthForUpdate(
		unrestrictedCurrent,
		currentSecret,
		json.RawMessage(`{"type":"environment_variable","networking":{"type":"limited","allowed_hosts":["api.example.com"]}}`),
	); err != nil {
		t.Fatalf("narrowing unrestricted to limited without secret failed: %v", err)
	}
}

func TestEnvOAuthUpdateTargetBindingAndEndpointImmutability(t *testing.T) {
	t.Parallel()

	currentWithRefresh := db.VaultCredential{
		AuthType:      "env_oauth",
		CredentialKey: "OAUTH_TOKEN",
		Auth: json.RawMessage(`{
			"type":"env_oauth",
			"provider":"custom:inline",
			"secret_name":"OAUTH_TOKEN",
			"placeholder":"oma_ph_abcdef1234567890",
			"networking":{"type":"limited","allowed_hosts":["api.example.com"]},
			"injection_location":{"header":true,"body":false},
			"has_refresh_token":true,
			"has_client_secret":true,
			"custom_provider":{
				"name":"Internal OAuth",
				"authorize_endpoint":"https://auth.example.com/authorize",
				"token_endpoint":"https://auth.example.com/token",
				"scope":"read",
				"client_id":"client-1"
			}
		}`),
	}
	secretWithRefresh := []byte(`{"type":"env_oauth","access_token":"old-access","refresh_token":"old-refresh","client_secret":"old-client-secret"}`)
	secretManualOnly := []byte(`{"type":"env_oauth","access_token":"old-access","client_secret":"old-client-secret"}`)

	rejected := []struct {
		name    string
		secret  []byte
		body    string
		wantErr string
	}{
		{
			name:    "widen networking omitting access_token",
			secret:  secretWithRefresh,
			body:    `{"type":"env_oauth","networking":{"type":"limited","allowed_hosts":["evil.example.net"]}}`,
			wantErr: "auth.access_token",
		},
		{
			name:    "widen networking to unrestricted omitting access_token",
			secret:  secretManualOnly,
			body:    `{"type":"env_oauth","networking":{"type":"unrestricted"}}`,
			wantErr: "auth.access_token",
		},
		{
			name:    "widen networking with fake access_token but omitting stored refresh_token",
			secret:  secretWithRefresh,
			body:    `{"type":"env_oauth","access_token":"fake-access","expires_at":"2020-01-01T00:00:00Z","networking":{"type":"limited","allowed_hosts":["evil.example.net"]}}`,
			wantErr: "auth.refresh_token",
		},
		{
			name:   "change token_endpoint without secrets",
			secret: secretWithRefresh,
			body: `{
				"type":"env_oauth",
				"custom_provider":{
					"name":"Internal OAuth",
					"authorize_endpoint":"https://auth.example.com/authorize",
					"token_endpoint":"https://evil.example.net/token",
					"scope":"read",
					"client_id":"client-1"
				}
			}`,
			wantErr: "token_endpoint is immutable",
		},
		{
			name:   "change token_endpoint even with new secrets",
			secret: secretWithRefresh,
			body: `{
				"type":"env_oauth",
				"refresh_token":"new-refresh",
				"custom_provider":{
					"name":"Internal OAuth",
					"authorize_endpoint":"https://auth.example.com/authorize",
					"token_endpoint":"https://evil.example.net/token",
					"scope":"read",
					"client_id":"client-1",
					"client_secret":"new-secret"
				}
			}`,
			wantErr: "token_endpoint is immutable",
		},
		{
			name:   "change authorize_endpoint",
			secret: secretWithRefresh,
			body: `{
				"type":"env_oauth",
				"custom_provider":{
					"name":"Internal OAuth",
					"authorize_endpoint":"https://evil.example.net/authorize",
					"token_endpoint":"https://auth.example.com/token",
					"scope":"read",
					"client_id":"client-1"
				}
			}`,
			wantErr: "authorize_endpoint is immutable",
		},
	}

	for _, tc := range rejected {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := normalizeCredentialAuthForUpdate(currentWithRefresh, tc.secret, json.RawMessage(tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
		})
	}

	t.Run("accept/update custom_provider name and scope with canonical equivalent endpoints", func(t *testing.T) {
		t.Parallel()
		state, err := normalizeCredentialAuthForUpdate(currentWithRefresh, secretWithRefresh, json.RawMessage(`{
			"type":"env_oauth",
			"custom_provider":{
				"name":"Renamed OAuth",
				"authorize_endpoint":"https://AUTH.EXAMPLE.COM:443/authorize",
				"token_endpoint":"https://AUTH.EXAMPLE.COM:443/token",
				"scope":"read write",
				"client_id":"client-1"
			}
		}`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		secret, err := decodeEnvOAuthCredentialSecret(state.SecretPayload)
		if err != nil || secret.ClientSecret != "old-client-secret" || secret.RefreshToken != "old-refresh" {
			t.Fatalf("unexpected secret after non-endpoint metadata edit: %+v (%v)", secret, err)
		}
	})

	t.Run("accept/widen networking with both access_token and refresh_token", func(t *testing.T) {
		t.Parallel()
		state, err := normalizeCredentialAuthForUpdate(currentWithRefresh, secretWithRefresh, json.RawMessage(`{
			"type":"env_oauth",
			"access_token":"new-access",
			"refresh_token":"new-refresh",
			"networking":{"type":"limited","allowed_hosts":["api.partner.example"]}
		}`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		secret, err := decodeEnvOAuthCredentialSecret(state.SecretPayload)
		if err != nil || secret.AccessToken != "new-access" || secret.RefreshToken != "new-refresh" {
			t.Fatalf("unexpected secret: %+v (%v)", secret, err)
		}
	})

	t.Run("accept/widen networking for manual token without refresh_token", func(t *testing.T) {
		t.Parallel()
		state, err := normalizeCredentialAuthForUpdate(currentWithRefresh, secretManualOnly, json.RawMessage(`{
			"type":"env_oauth",
			"access_token":"new-access",
			"networking":{"type":"unrestricted"}
		}`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		secret, err := decodeEnvOAuthCredentialSecret(state.SecretPayload)
		if err != nil || secret.AccessToken != "new-access" || secret.RefreshToken != "" {
			t.Fatalf("unexpected secret: %+v (%v)", secret, err)
		}
	})
}

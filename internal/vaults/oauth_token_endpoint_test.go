package vaults

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestExchangeOAuthTokenEndpoint(t *testing.T) {
	t.Run("failure missing client secret for basic", func(t *testing.T) {
		_, err := ExchangeOAuthTokenEndpoint(t.Context(), http.DefaultClient, OAuthTokenEndpointExchange{
			TokenEndpoint:           "https://auth.example.com/token",
			ClientID:                "client",
			TokenEndpointAuthMethod: "client_secret_basic",
			Form:                    url.Values{"grant_type": {"refresh_token"}},
		})
		if err == nil || err.Error() != `client_secret_basic selected without client secret` {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("success posts form and decodes token", func(t *testing.T) {
		// Capture request facts on the handler goroutine; assert on the test
		// goroutine after Exchange returns (t.Fatal* in httptest is unsafe).
		var saw struct {
			contentType string
			form        url.Values
			parseErr    error
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			saw.contentType = r.Header.Get("Content-Type")
			saw.parseErr = r.ParseForm()
			if saw.parseErr == nil {
				saw.form = r.Form
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "access",
				"refresh_token": "refresh",
				"expires_in":    "3600",
				"scope":         "mcp",
			})
		}))
		defer server.Close()

		got, err := ExchangeOAuthTokenEndpoint(t.Context(), server.Client(), OAuthTokenEndpointExchange{
			TokenEndpoint:           server.URL,
			ClientID:                "client",
			ClientSecret:            "secret",
			TokenEndpointAuthMethod: "client_secret_post",
			Form: url.Values{
				"grant_type": {"authorization_code"},
				"code":       {"abc"},
			},
		})
		if err != nil {
			t.Fatalf("exchange: %v", err)
		}
		if saw.contentType != "application/x-www-form-urlencoded" {
			t.Fatalf("content-type = %q", saw.contentType)
		}
		if saw.parseErr != nil {
			t.Fatalf("parse form: %v", saw.parseErr)
		}
		if saw.form.Get("grant_type") != "authorization_code" || saw.form.Get("code") != "abc" {
			t.Fatalf("form = %v", saw.form)
		}
		if saw.form.Get("client_secret") != "secret" {
			t.Fatalf("client_secret = %q", saw.form.Get("client_secret"))
		}
		if got.AccessToken != "access" || got.RefreshToken != "refresh" || got.Scope != "mcp" || got.ExpiresIn != 3600 {
			t.Fatalf("result = %#v", got)
		}
	})
}

func TestExchangeOAuthTokenEndpointJSONEncoding(t *testing.T) {
	t.Parallel()
	var saw struct {
		contentType string
		body        map[string]string
		decodeErr   error
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		saw.contentType = r.Header.Get("Content-Type")
		saw.decodeErr = json.NewDecoder(r.Body).Decode(&saw.body)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":         0,
			"access_token": "access",
			"expires_in":   7200,
		})
	}))
	defer server.Close()

	got, err := ExchangeOAuthTokenEndpoint(t.Context(), server.Client(), OAuthTokenEndpointExchange{
		TokenEndpoint:           server.URL,
		ClientID:                "client",
		ClientSecret:            "secret",
		TokenEndpointAuthMethod: "client_secret_post",
		TokenEndpointEncoding:   "json",
		Form: url.Values{
			"grant_type":    {"authorization_code"},
			"code":          {"abc"},
			"redirect_uri":  {"https://app.example.com/oauth/vault/env-success"},
			"code_verifier": {"verifier"},
		},
	})
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	if saw.contentType != "application/json" {
		t.Fatalf("content-type = %q", saw.contentType)
	}
	if saw.decodeErr != nil {
		t.Fatalf("decode body: %v", saw.decodeErr)
	}
	if saw.body["grant_type"] != "authorization_code" || saw.body["code"] != "abc" || saw.body["client_secret"] != "secret" {
		t.Fatalf("body = %v", saw.body)
	}
	if got.AccessToken != "access" || got.ExpiresIn != 7200 {
		t.Fatalf("result = %#v", got)
	}
}

func TestExchangeOAuthTokenEndpointRejectsUnknownEncoding(t *testing.T) {
	t.Parallel()
	_, err := ExchangeOAuthTokenEndpoint(t.Context(), http.DefaultClient, OAuthTokenEndpointExchange{
		TokenEndpoint:         "https://auth.example.com/token",
		TokenEndpointEncoding: "msgpack",
		Form:                  url.Values{"grant_type": {"refresh_token"}},
	})
	if err == nil || err.Error() != `unsupported token endpoint encoding "msgpack"` {
		t.Fatalf("error = %v", err)
	}
}

type failingRoundTripper struct{ err error }

func (f failingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, f.err
}

func TestExchangeOAuthTokenEndpointStripsURLFromTransportError(t *testing.T) {
	t.Parallel()
	cause := errors.New("dial timeout")
	client := &http.Client{Transport: failingRoundTripper{err: cause}}
	_, err := ExchangeOAuthTokenEndpoint(t.Context(), client, OAuthTokenEndpointExchange{
		TokenEndpoint:           "https://auth.example.com/token?api_secret=super-secret-value",
		ClientID:                "client",
		TokenEndpointAuthMethod: "none",
		Form:                    url.Values{"grant_type": {"refresh_token"}},
	})
	if !errors.Is(err, cause) {
		t.Fatalf("err = %v, want cause %v", err, cause)
	}
	if strings.Contains(err.Error(), "super-secret-value") || strings.Contains(err.Error(), "api_secret") {
		t.Fatalf("transport error leaked query string: %v", err)
	}
}

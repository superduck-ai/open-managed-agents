package vaults

import (
	"context"
	"encoding/base64"
	"net/http"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const gitSmartHTTPBasicUsername = "oauth2"

// gitSmartHTTPRepositoryPath preserves escaped paths to prevent encoded endpoints from falling back to Vault.
func gitSmartHTTPRepositoryPath(req *http.Request) string {
	if req == nil || req.URL == nil {
		return ""
	}
	path := strings.TrimRight(req.URL.EscapedPath(), "/")
	if req.Method == http.MethodPost {
		for _, suffix := range []string{"/git-upload-pack", "/git-receive-pack"} {
			if repo, ok := strings.CutSuffix(path, suffix); ok {
				return repo
			}
		}
	}
	if req.Method == http.MethodGet {
		service := req.URL.Query().Get("service")
		if service == "git-upload-pack" || service == "git-receive-pack" {
			if repo, ok := strings.CutSuffix(path, "/info/refs"); ok {
				return repo
			}
		}
	}
	return ""
}

func setGitSmartHTTPAuthorization(header http.Header, secret string) {
	userinfo := gitSmartHTTPBasicUsername + ":" + secret
	header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(userinfo)))
}

type gitAuthorizationCandidate struct {
	env   *environmentCredential
	oauth *envOAuthCredential
}

func authorizeGitSmartHTTP(
	ctx context.Context,
	opener envSecretOpener,
	oauthTokens *envOAuthTokenResolver,
	req *http.Request,
	host string,
	port string,
	credentials []db.VaultCredential,
	opened map[string]string,
) error {
	if gitSmartHTTPRepositoryPath(req) == "" {
		return nil
	}
	candidate, err := firstGitAuthorizationCredential(credentials, host, port)
	if err != nil {
		return substitutionRejected(err)
	}
	if candidate == nil {
		return nil
	}
	if candidate.env != nil {
		secret, err := opener.openBoundSecret(ctx, opened, *candidate.env)
		if err != nil {
			return err
		}
		setGitSmartHTTPAuthorization(req.Header, secret)
		return nil
	}
	token, allowed, err := resolveEnvOAuthGitToken(ctx, oauthTokens, *candidate.oauth, host, port)
	if err != nil {
		return substitutionRejected(err)
	}
	if allowed {
		setGitSmartHTTPAuthorization(req.Header, token)
	}
	return nil
}

func resolveEnvOAuthGitToken(
	ctx context.Context,
	oauthTokens *envOAuthTokenResolver,
	item envOAuthCredential,
	host string,
	port string,
) (string, bool, error) {
	if oauthTokens == nil {
		return "", false, errEnvOAuthRefreshUnavailable
	}
	token, err := oauthTokens.resolve(ctx, &item.row)
	if err != nil {
		return "", false, err
	}
	if item.row.ArchivedAt != nil || item.row.DeletedAt != nil || credentialAuthType(item.row.AuthType) != credentialAuthTypeEnvOAuth {
		return "", false, nil
	}
	latest, err := decodeEnvOAuthCredentialAuth(item.row.Auth)
	if err != nil {
		return "", false, err
	}
	if PlatformReservedSecretName(latest.SecretName) || !latest.InjectionLocation.Header || latest.Networking.Type != "limited" {
		return "", false, nil
	}
	covers, err := credentialNetworkingCoversHost(latest.Networking, host, port)
	if err != nil {
		return "", false, err
	}
	if !covers || token == "" {
		return "", false, nil
	}
	return token, true, nil
}

func firstGitAuthorizationCredential(credentials []db.VaultCredential, host, port string) (*gitAuthorizationCandidate, error) {
	for i := range credentials {
		switch credentialAuthType(credentials[i].AuthType) {
		case credentialAuthTypeEnvironmentVariable:
			value, err := decodeEnvironmentCredentialAuth(credentials[i].Auth)
			if err != nil {
				return nil, err
			}
			if PlatformReservedSecretName(value.SecretName) || !value.InjectionLocation.Header {
				continue
			}
			covers, err := credentialNetworkingCoversHost(value.Networking, host, port)
			if err != nil {
				return nil, err
			}
			if covers {
				return &gitAuthorizationCandidate{env: &environmentCredential{row: credentials[i], value: value}}, nil
			}
		case credentialAuthTypeEnvOAuth:
			value, err := decodeEnvOAuthCredentialAuth(credentials[i].Auth)
			if err != nil {
				return nil, err
			}
			if PlatformReservedSecretName(value.SecretName) || !value.InjectionLocation.Header || value.Networking.Type != "limited" {
				continue
			}
			covers, err := credentialNetworkingCoversHost(value.Networking, host, port)
			if err != nil {
				return nil, err
			}
			if covers {
				return &gitAuthorizationCandidate{oauth: &envOAuthCredential{row: credentials[i], value: value}}, nil
			}
		}
	}
	return nil, nil
}

package vaults

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const PendingEnvOAuthPlaceholderPrefix = "oma_ph_od_"

type MatchedPendingEnvOAuth struct {
	Provider    EnvOAuthProviderSnapshot
	Placeholder string
}

func PendingEnvOAuthPlaceholder(sessionUUID, providerKey, secretName string) string {
	sum := sha256.Sum256([]byte("oma:pending_env_oauth\x00" + sessionUUID + "\x00" + providerKey + "\x00" + secretName))
	return PendingEnvOAuthPlaceholderPrefix + hex.EncodeToString(sum[:16])
}

func RequestContainsPendingEnvOAuthPlaceholder(req *http.Request) bool {
	if req == nil {
		return false
	}
	for _, values := range req.Header {
		for _, value := range values {
			if strings.Contains(value, PendingEnvOAuthPlaceholderPrefix) {
				return true
			}
		}
	}
	return false
}

func MergePendingEnvOAuthPlaceholders(placeholders map[string]string, sessionUUID string, candidates []EnvOAuthProviderSnapshot) map[string]string {
	if sessionUUID == "" || len(candidates) == 0 {
		return placeholders
	}
	counts := make(map[string]int, len(candidates))
	valid := make([]EnvOAuthProviderSnapshot, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.ProviderKey == "" || candidate.DefaultSecretName == "" || PlatformReservedSecretName(candidate.DefaultSecretName) {
			continue
		}
		counts[candidate.DefaultSecretName]++
		valid = append(valid, candidate)
	}
	for _, candidate := range valid {
		if counts[candidate.DefaultSecretName] != 1 {
			continue
		}
		if placeholders == nil {
			placeholders = make(map[string]string, len(valid))
		} else if _, exists := placeholders[candidate.DefaultSecretName]; exists {
			continue
		}
		placeholders[candidate.DefaultSecretName] = PendingEnvOAuthPlaceholder(sessionUUID, candidate.ProviderKey, candidate.DefaultSecretName)
	}
	return placeholders
}

func MatchPendingEnvOAuthCandidates(req *http.Request, sessionUUID, host, port string, candidates []EnvOAuthProviderSnapshot) []MatchedPendingEnvOAuth {
	if req == nil || sessionUUID == "" || len(candidates) == 0 {
		return nil
	}
	location := credentialInjectionLocation{Header: true, Body: false}
	var matched []MatchedPendingEnvOAuth
	for _, candidate := range candidates {
		if candidate.ProviderKey == "" || candidate.DefaultSecretName == "" {
			continue
		}
		placeholder := PendingEnvOAuthPlaceholder(sessionUUID, candidate.ProviderKey, candidate.DefaultSecretName)
		if !requestNeedsPlaceholder(req, nil, placeholder, location) {
			continue
		}
		allowedHosts := candidate.DefaultAllowedHosts
		networking := credentialAuthNetworking{
			Type:         candidate.NetworkingType,
			AllowedHosts: &allowedHosts,
		}
		if networking.Type == "" {
			networking.Type = "limited"
		}
		covers, err := credentialNetworkingCoversHost(networking, host, port)
		if err != nil || !covers {
			continue
		}
		matched = append(matched, MatchedPendingEnvOAuth{
			Provider:    candidate,
			Placeholder: placeholder,
		})
	}
	return matched
}

func EnvOAuthCredentialCoversHost(credential db.VaultCredential, host, port string) (bool, error) {
	auth, err := decodeEnvOAuthCredentialAuth(credential.Auth)
	if err != nil {
		return false, err
	}
	return credentialNetworkingCoversHost(auth.Networking, host, port)
}

func ReplaceRequestHeaderPlaceholders(req *http.Request, pairs []string) {
	if req == nil || len(pairs) < 2 {
		return
	}
	replacer := strings.NewReplacer(pairs...)
	for key, values := range req.Header {
		for i, value := range values {
			req.Header[key][i] = replacer.Replace(value)
		}
	}
}

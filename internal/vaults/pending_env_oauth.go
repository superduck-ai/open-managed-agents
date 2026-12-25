package vaults

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const PendingEnvOAuthPlaceholderPrefix = "oma_ph_od_"

type PendingEnvOAuthCandidate struct {
	ProviderKey    string
	ProviderName   string
	SecretName     string
	NetworkingType string
	AllowedHosts   []string
}

type MatchedPendingEnvOAuth struct {
	Candidate   PendingEnvOAuthCandidate
	Placeholder string
}

type HeaderPlaceholderReplacement struct {
	Placeholder string
	SecretValue string
}

func PendingEnvOAuthPlaceholder(sessionUUID, providerKey, secretName string) string {
	sum := sha256.Sum256([]byte("oma:pending_env_oauth\x00" + sessionUUID + "\x00" + providerKey + "\x00" + secretName))
	return PendingEnvOAuthPlaceholderPrefix + hex.EncodeToString(sum[:16])
}

func IsPendingEnvOAuthPlaceholder(value string) bool {
	return strings.HasPrefix(value, PendingEnvOAuthPlaceholderPrefix)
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

func MergePendingEnvOAuthPlaceholders(placeholders map[string]string, sessionUUID string, candidates []PendingEnvOAuthCandidate) map[string]string {
	if sessionUUID == "" || len(candidates) == 0 {
		return placeholders
	}
	counts := make(map[string]int, len(candidates))
	for _, candidate := range candidates {
		if candidate.ProviderKey == "" || candidate.SecretName == "" || PlatformReservedSecretName(candidate.SecretName) {
			continue
		}
		counts[candidate.SecretName]++
	}
	for _, candidate := range candidates {
		if candidate.ProviderKey == "" || candidate.SecretName == "" || PlatformReservedSecretName(candidate.SecretName) {
			continue
		}
		if counts[candidate.SecretName] != 1 {
			continue
		}
		if placeholders != nil {
			if _, exists := placeholders[candidate.SecretName]; exists {
				continue
			}
		} else {
			placeholders = make(map[string]string, len(candidates))
		}
		placeholders[candidate.SecretName] = PendingEnvOAuthPlaceholder(sessionUUID, candidate.ProviderKey, candidate.SecretName)
	}
	return placeholders
}

func MatchPendingEnvOAuthCandidates(req *http.Request, sessionUUID, host, port string, candidates []PendingEnvOAuthCandidate) []MatchedPendingEnvOAuth {
	if req == nil || sessionUUID == "" || len(candidates) == 0 {
		return nil
	}
	location := credentialInjectionLocation{Header: true, Body: false}
	var matched []MatchedPendingEnvOAuth
	for _, candidate := range candidates {
		if candidate.ProviderKey == "" || candidate.SecretName == "" {
			continue
		}
		placeholder := PendingEnvOAuthPlaceholder(sessionUUID, candidate.ProviderKey, candidate.SecretName)
		if !requestNeedsPlaceholder(req, nil, placeholder, location) {
			continue
		}
		allowedHosts := candidate.AllowedHosts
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
			Candidate:   candidate,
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

func ReplaceRequestHeaderPlaceholders(req *http.Request, replacements []HeaderPlaceholderReplacement) {
	if req == nil || len(replacements) == 0 {
		return
	}
	substitutions := make([]egressSubstitution, 0, len(replacements))
	for _, item := range replacements {
		if item.Placeholder == "" {
			continue
		}
		substitutions = append(substitutions, egressSubstitution{
			placeholder: item.Placeholder,
			secretValue: item.SecretValue,
			header:      true,
			body:        false,
		})
	}
	applyEgressSubstitutions(req, nil, substitutions)
}

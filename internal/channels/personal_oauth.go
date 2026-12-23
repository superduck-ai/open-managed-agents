package channels

import (
	"context"
	"slices"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type personalOAuthProvider struct {
	Provider string `json:"provider"`
	Trigger  string `json:"trigger"`
}

func (m channelMounts) hasPersonalOAuth() bool {
	return len(m.PersonalOAuthProviders) > 0
}

func pairingOAuthKey(providers []personalOAuthProvider) string {
	for _, item := range providers {
		if item.Trigger == "pairing" {
			return item.Provider
		}
	}
	return ""
}

func (s *localService) applyPersonalOAuth(ctx context.Context, record *db.ChannelRecord, mounts *channelMounts, input channelMutation) error {
	providers := input.PersonalOAuthProviders
	for i := range providers {
		providers[i].Provider = strings.TrimSpace(providers[i].Provider)
	}
	var legacy string
	if input.PairingProvider != nil {
		legacy = strings.TrimSpace(*input.PairingProvider)
		if providers == nil && legacy != mounts.PairingProvider {
			providers = slices.DeleteFunc(slices.Clone(mounts.PersonalOAuthProviders), func(item personalOAuthProvider) bool { return item.Trigger == "pairing" })
			if legacy != "" {
				providers = append(providers, personalOAuthProvider{Provider: legacy, Trigger: "pairing"})
			}
		}
	}
	if providers == nil {
		providers = mounts.PersonalOAuthProviders
	}
	if len(providers) > 0 && (record.Mode != "pairing" || record.ExecutionMode == nil || *record.ExecutionMode != "pairing") {
		return errPersonalOAuthMode
	}
	if err := s.validatePersonalOAuth(ctx, providers, mounts.PersonalOAuthProviders); err != nil {
		return err
	}
	pairing := pairingOAuthKey(providers)
	if input.PairingProvider != nil && legacy != pairing {
		return errPairingOAuthConflict
	}
	mounts.PersonalOAuthProviders = providers
	mounts.PairingProvider = pairing
	return nil
}

func (s *localService) validatePersonalOAuth(ctx context.Context, providers, existing []personalOAuthProvider) error {
	seen := make(map[string]bool, len(providers))
	pairingSecrets := make(map[string]bool)
	changed := !slices.Equal(providers, existing)
	for _, item := range providers {
		if item.Provider == "" || seen[item.Provider] {
			return errPersonalOAuthProvider
		}
		seen[item.Provider] = true
		if item.Trigger != "pairing" && item.Trigger != "on_demand" {
			return errPersonalOAuthTrigger
		}
		if !changed || item.Trigger == "on_demand" && slices.Contains(existing, item) {
			continue
		}
		secret, err := s.runtime.pairingProvider(ctx, item.Provider)
		if err != nil {
			return err
		}
		if item.Trigger == "pairing" {
			if pairingSecrets[secret] {
				return errPairingOAuthSecretConflict
			}
			pairingSecrets[secret] = true
		}
	}
	return nil
}

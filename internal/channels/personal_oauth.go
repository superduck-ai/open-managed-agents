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
	seen := make(map[string]bool, len(providers))
	pairing := ""
	for _, item := range providers {
		if item.Provider == "" || seen[item.Provider] {
			return errPersonalOAuthProvider
		}
		seen[item.Provider] = true
		switch item.Trigger {
		case "pairing":
			if pairing != "" {
				return errPersonalOAuthTrigger
			}
			pairing = item.Provider
		case "on_demand":
		default:
			return errPersonalOAuthTrigger
		}
		if !slices.Contains(mounts.PersonalOAuthProviders, item) {
			if _, err := s.runtime.pairingProvider(ctx, item.Provider); err != nil {
				return err
			}
		}
	}
	if input.PairingProvider != nil && legacy != pairing {
		return errPairingOAuthConflict
	}
	mounts.PersonalOAuthProviders = providers
	mounts.PairingProvider = pairing
	return nil
}

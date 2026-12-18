package devinit

import (
	"cmp"
	"context"
	"fmt"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/secretservice"
)

func runLLMProviderControl(ctx context.Context, env controlEnvironment, opts ControlOptions) ([]ControlTargetResult, string, error) {
	if !env.bound {
		return nil, "", fmt.Errorf("llm-provider control requires a bound environment")
	}
	if opts.Slug == "" {
		return nil, "", fmt.Errorf("llm-provider %s requires --slug", opts.Action)
	}
	if env.state.Organization.UUID == "" {
		return nil, "", fmt.Errorf("environment state missing organization uuid")
	}
	opCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cfg, database, err := openControlDB(opCtx, env)
	if err != nil {
		return nil, "", err
	}
	defer database.Close()
	orgUUID := env.state.Organization.UUID
	existingList, err := database.ListLLMProviders(opCtx, orgUUID)
	if err != nil {
		return nil, "", err
	}
	var existing *db.LLMProvider
	for i := range existingList {
		if existingList[i].Slug == opts.Slug {
			existing = &existingList[i]
			break
		}
	}
	switch opts.Action {
	case "upsert":
		if opts.BaseURL == "" || opts.Model == "" {
			return nil, "", fmt.Errorf("llm-provider upsert requires --base-url and --model")
		}
		vaultSecrets, err := secretservice.New(cfg.Vault.MasterKey)
		if err != nil {
			return nil, "", err
		}
		spec := ProviderSpec{
			Name:       "mock-" + opts.Slug,
			Slug:       opts.Slug,
			APIBackend: cmp.Or(opts.Backend, llmproviders.Messages),
			BaseURL:    opts.BaseURL,
			APIKey:     cmp.Or(opts.APIKey, "mock-test-key"),
			Models:     db.LLMModels{{ID: opts.Model}},
		}
		if existing != nil {
			if _, err := updateProvider(opCtx, database, vaultSecrets, *existing, spec, Options{Update: true}); err != nil {
				return nil, "", err
			}
		} else {
			if _, err := createProvider(opCtx, database, vaultSecrets, orgUUID, spec); err != nil {
				return nil, "", err
			}
		}
		return []ControlTargetResult{{Kind: "llm_provider", ID: opts.Slug, State: "upserted"}}, "", nil
	case "delete":
		if existing == nil {
			return []ControlTargetResult{{Kind: "llm_provider", ID: opts.Slug, State: "absent"}}, "", nil
		}
		if err := database.DeleteLLMProvider(opCtx, orgUUID, existing.ExternalID); err != nil {
			return nil, "", err
		}
		return []ControlTargetResult{{Kind: "llm_provider", ID: opts.Slug, State: "deleted"}}, "", nil
	default:
		return nil, "", fmt.Errorf("unsupported llm-provider action %q", opts.Action)
	}
}

package config

import "testing"

func TestLoadYAMLResolvesBootstrapIdentityFields(t *testing.T) {
	cfg, err := loadConfigTestYAML(t, `
bootstrap:
  organization_name: OMA Local
  workspace_name: main
  user_email: test@oma.ai
  user_name: Local Test
`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Bootstrap.OrganizationName != "OMA Local" || cfg.Bootstrap.UserEmail != "test@oma.ai" || cfg.Bootstrap.UserName != "Local Test" {
		t.Fatalf("Bootstrap = %+v", cfg.Bootstrap)
	}
	if len(cfg.Bootstrap.SeedAPIKeys) != 1 || cfg.Bootstrap.SeedAPIKeys[0].Key != DefaultAPIKey {
		t.Fatalf("SeedAPIKeys = %+v", cfg.Bootstrap.SeedAPIKeys)
	}
}

func TestLoadYAMLRejectsInvalidBootstrapIdentity(t *testing.T) {
	cases := map[string]string{
		"missing user email":     "\nbootstrap:\n  user_email: \"\"\n",
		"invalid user email":     "\nbootstrap:\n  user_email: not-an-email\n",
		"empty organization":     "\nbootstrap:\n  organization_name: \"\"\n",
		"empty workspace ext id": "\nbootstrap:\n  workspace_external_id: \"\"\n",
		"empty user name":        "\nbootstrap:\n  user_name: \"\"\n",
	}
	for name, addition := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := loadConfigTestYAML(t, addition); err == nil {
				t.Fatalf("Load() error = nil for %s, want failure", name)
			}
		})
	}
}

func TestProdSeedKeysOmittedEmptyAndDevDefault(t *testing.T) {
	t.Run("prod omitted seed_api_keys does not resurrect dev default", func(t *testing.T) {
		cfg, err := loadConfigTestYAML(t, "env: prod\n")
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if len(cfg.Bootstrap.SeedAPIKeys) != 0 {
			t.Fatalf("prod omitted SeedAPIKeys = %+v, want empty", cfg.Bootstrap.SeedAPIKeys)
		}
	})

	t.Run("prod explicit empty seed_api_keys stays empty", func(t *testing.T) {
		cfg, err := loadConfigTestYAML(t, "env: prod\nbootstrap:\n  seed_api_keys: []\n")
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if len(cfg.Bootstrap.SeedAPIKeys) != 0 {
			t.Fatalf("prod empty SeedAPIKeys = %+v, want empty", cfg.Bootstrap.SeedAPIKeys)
		}
	})

	t.Run("prod rejects explicit dev default key", func(t *testing.T) {
		_, err := loadConfigTestYAML(t, "env: prod\nbootstrap:\n  seed_api_keys:\n    - external_id: api_key_default\n      key: "+DefaultAPIKey+"\n")
		if err == nil {
			t.Fatal("prod accepted DefaultAPIKey, want validation error")
		}
	})

	t.Run("prod accepts explicit non-default key", func(t *testing.T) {
		cfg, err := loadConfigTestYAML(t, "env: prod\nbootstrap:\n  seed_api_keys:\n    - external_id: apikey_prod_seed\n      key: sk-ant-prod-explicit-secret\n")
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if len(cfg.Bootstrap.SeedAPIKeys) != 1 || cfg.Bootstrap.SeedAPIKeys[0].Key != "sk-ant-prod-explicit-secret" {
			t.Fatalf("SeedAPIKeys = %+v", cfg.Bootstrap.SeedAPIKeys)
		}
	})

	t.Run("dev omitted seed_api_keys keeps local default", func(t *testing.T) {
		cfg, err := loadConfigTestYAML(t, "")
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if len(cfg.Bootstrap.SeedAPIKeys) != 1 || cfg.Bootstrap.SeedAPIKeys[0].Key != DefaultAPIKey {
			t.Fatalf("dev SeedAPIKeys = %+v, want default key", cfg.Bootstrap.SeedAPIKeys)
		}
	})
}

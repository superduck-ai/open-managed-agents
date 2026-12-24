package config

import (
	"errors"
	"fmt"
	"net/url"
	"time"
)

type SandboxCostConfig struct {
	APIURL       string        `yaml:"api_url"`
	APIKey       string        `yaml:"api_key"`
	LateDays     int           `yaml:"late_days"`
	SyncInterval time.Duration `yaml:"sync_interval"`
}

func (cfg SandboxCostConfig) Enabled() bool {
	return cfg.APIURL != ""
}

func (cfg SandboxCostConfig) CorrectionWindow() time.Duration {
	return time.Duration(cfg.LateDays+1) * 24 * time.Hour
}

func (cfg SandboxCostConfig) SyncCron() string {
	return fmt.Sprintf("*/%d * * * *", int(cfg.SyncInterval/time.Minute))
}

func ValidateSandboxCost(cfg SandboxCostConfig) error {
	if !cfg.Enabled() {
		return nil
	}
	if cfg.APIKey == "" {
		return errors.New("sandbox_cost.api_key is required when sandbox_cost.api_url is set")
	}
	if !validSandboxCostURL(cfg.APIURL) {
		return errors.New("sandbox_cost.api_url must be an absolute http or https URL without credentials, query or fragment")
	}
	if cfg.LateDays < 0 {
		return errors.New("sandbox_cost.late_days must not be negative")
	}
	minutes := int(cfg.SyncInterval / time.Minute)
	if cfg.SyncInterval%time.Minute != 0 || minutes < 1 || minutes > 30 || 60%minutes != 0 {
		return errors.New("sandbox_cost.sync_interval must be whole minutes from 1 to 30 that divide 60")
	}
	return nil
}

func validSandboxCostURL(value string) bool {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return false
	}
	return parsed.User == nil && parsed.RawQuery == "" && parsed.Fragment == ""
}

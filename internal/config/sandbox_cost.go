package config

import (
	"errors"
	"fmt"
	"time"
)

const (
	SandboxCostSourceNone      = "none"
	SandboxCostSourceE2BRouter = "e2b_router"
)

type SandboxCostConfig struct {
	Source             string                     `yaml:"source"`
	E2BRouter          SandboxCostE2BRouterConfig `yaml:"e2b_router"`
	SyncInterval       time.Duration              `yaml:"sync_interval"`
	RequestTimeout     time.Duration              `yaml:"request_timeout"`
	SyncRequestTimeout time.Duration              `yaml:"sync_request_timeout"`
	CacheTTL           time.Duration              `yaml:"cache_ttl"`
}

type SandboxCostE2BRouterConfig struct {
	APIURL   string `yaml:"api_url"`
	APIKey   string `yaml:"api_key"`
	LateDays int    `yaml:"late_days"`
}

func (cfg SandboxCostConfig) Enabled() bool {
	return cfg.Source == SandboxCostSourceE2BRouter
}

func (cfg SandboxCostConfig) SyncCron() string {
	return fmt.Sprintf("*/%d * * * *", int(cfg.SyncInterval/time.Minute))
}

func ValidateSandboxCost(cfg SandboxCostConfig) error {
	switch cfg.Source {
	case "", SandboxCostSourceNone:
		return nil
	case SandboxCostSourceE2BRouter:
	default:
		return fmt.Errorf("sandbox_cost.source %q is not supported; use %q or %q", cfg.Source, SandboxCostSourceE2BRouter, SandboxCostSourceNone)
	}
	router := cfg.E2BRouter
	if router.APIURL == "" || router.APIKey == "" {
		return errors.New("sandbox_cost.source e2b_router requires sandbox_cost.e2b_router.api_url and api_key")
	}
	if router.LateDays < 0 {
		return errors.New("sandbox_cost.e2b_router.late_days must not be negative")
	}
	if cfg.RequestTimeout <= 0 || cfg.SyncRequestTimeout <= 0 || cfg.CacheTTL <= 0 {
		return errors.New("sandbox_cost requires positive request_timeout, sync_request_timeout and cache_ttl")
	}
	minutes := int(cfg.SyncInterval / time.Minute)
	if cfg.SyncInterval%time.Minute != 0 || minutes < 1 || minutes > 60 || 60%minutes != 0 {
		return errors.New("sandbox_cost.sync_interval must be whole minutes that divide 60")
	}
	return nil
}

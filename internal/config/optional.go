package config

import (
	"cmp"
	"errors"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"go.yaml.in/yaml/v3"
)

type OptionalConfig struct {
	Pricing      OptionalPricingConfig      `yaml:"pricing"`
	LLMProviders OptionalLLMProvidersConfig `yaml:"llm_providers"`
}

type OptionalPricingConfig struct {
	ResponseCosts map[string]billing.ResponseCostRule `yaml:"response_costs"`
}

type OptionalLLMProvidersConfig struct {
	ModelListCapabilities []ModelListCapabilityRule `yaml:"model_list_capabilities"`
	fieldsByBaseURL       map[string]ModelListFields
}

type ModelListCapabilityRule struct {
	BaseURL string          `yaml:"base_url"`
	Fields  ModelListFields `yaml:"fields"`
}

type ModelListFields struct {
	ContextWindow   string `yaml:"context_window"`
	MaxOutputTokens string `yaml:"max_output_tokens"`
	InputModalities string `yaml:"input_modalities"`
}

func (c Config) ReadOptionalConfig() (OptionalConfig, error) {
	path := cmp.Or(c.OptionalConfigFile, c.defaultOptionalConfigFile)
	if path == "" {
		return OptionalConfig{}, nil
	}
	var sections struct {
		Pricing      yaml.Node `yaml:"pricing"`
		LLMProviders yaml.Node `yaml:"llm_providers"`
	}
	if err := readYAMLConfig(path, &sections); err != nil {
		if c.OptionalConfigFile == "" && errors.Is(err, os.ErrNotExist) {
			return OptionalConfig{}, nil
		}
		return OptionalConfig{}, err
	}
	var cfg OptionalConfig
	pricingErr := loadOptionalSection(sections.Pricing, &cfg.Pricing, (*OptionalPricingConfig).validate)
	discoveryErr := loadOptionalSection(sections.LLMProviders, &cfg.LLMProviders, (*OptionalLLMProvidersConfig).indexModelListFields)
	if err := errors.Join(pricingErr, discoveryErr); err != nil {
		return cfg, fmt.Errorf("可选配置 %q：%w", path, err)
	}
	return cfg, nil
}

func loadOptionalSection[T any](node yaml.Node, target *T, validate func(*T) error) error {
	if node.IsZero() {
		return nil
	}
	if err := validateYAMLNode(&node, reflect.TypeFor[T](), nil); err != nil {
		return err
	}
	var section T
	if err := node.Decode(&section); err != nil {
		return err
	}
	if err := validate(&section); err != nil {
		return err
	}
	*target = section
	return nil
}

func (c *OptionalPricingConfig) validate() error {
	for slug, rule := range c.ResponseCosts {
		if slug == "" || strings.Contains(slug, "/") {
			return errors.New("响应费用必须使用供应商 slug")
		}
		if err := rule.Validate(); err != nil {
			return fmt.Errorf("响应费用 %s: %w", slug, err)
		}
	}
	return nil
}

func (c *OptionalLLMProvidersConfig) indexModelListFields() error {
	c.fieldsByBaseURL = make(map[string]ModelListFields, len(c.ModelListCapabilities))
	for _, rule := range c.ModelListCapabilities {
		base, err := ParseLLMProviderBaseURL(rule.BaseURL)
		if err != nil || base.ForceQuery {
			return errors.New("模型列表能力映射需要有效的 HTTP(S) base_url")
		}
		key := modelListBaseURLKey(base)
		if _, exists := c.fieldsByBaseURL[key]; exists {
			return fmt.Errorf("模型列表能力映射的 base_url 重复：%s", key)
		}
		if rule.Fields == (ModelListFields{}) {
			return fmt.Errorf("模型列表能力映射 %s 至少需要一个字段", key)
		}
		for _, path := range []string{rule.Fields.ContextWindow, rule.Fields.MaxOutputTokens, rule.Fields.InputModalities} {
			if path == "" {
				continue
			}
			for segment := range strings.SplitSeq(path, ".") {
				if segment == "" || strings.TrimSpace(segment) != segment {
					return fmt.Errorf("模型列表能力映射 %s 的字段路径 %q 无效", key, path)
				}
			}
		}
		c.fieldsByBaseURL[key] = rule.Fields
	}
	return nil
}

func (c OptionalLLMProvidersConfig) FieldsForBaseURL(base *url.URL) ModelListFields {
	return c.fieldsByBaseURL[modelListBaseURLKey(base)]
}

func modelListBaseURLKey(base *url.URL) string {
	return base.Scheme + "://" + strings.ToLower(base.Host) + strings.TrimRight(base.Path, "/")
}

var (
	ErrInvalidLLMBaseURL = errors.New("base_url must be an absolute HTTP or HTTPS URL")
	ErrUnsafeLLMBaseURL  = errors.New("base_url must not contain credentials, query, or fragment")
)

func ParseLLMProviderBaseURL(rawURL string) (*url.URL, error) {
	parsed, err := ParseLLMProviderURL(rawURL)
	if err != nil {
		return nil, err
	}
	for _, suffix := range []string{"/v1/messages", "/v1/chat/completions", "/v1/responses", "/v1"} {
		if prefix, found := strings.CutSuffix(parsed.Path, suffix); found {
			parsed.Path = prefix
			parsed.RawPath = ""
			break
		}
	}
	return parsed, nil
}

func ParseLLMProviderURL(rawURL string) (*url.URL, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return nil, ErrInvalidLLMBaseURL
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, ErrUnsafeLLMBaseURL
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return parsed, nil
}

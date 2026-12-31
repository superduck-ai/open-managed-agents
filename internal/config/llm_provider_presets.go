package config

import (
	"cmp"
	_ "embed"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

//go:embed model-provider-presets.json
var defaultLLMProviderPresets []byte

var llmPresetIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

type LLMProviderPreset struct {
	Order      int              `json:"order,omitzero"`
	ID         string           `json:"id"`
	Name       string           `json:"name"`
	APIBackend string           `json:"api_backend"`
	BaseURL    string           `json:"base_url"`
	Models     []LLMPresetModel `json:"models"`
}

type LLMPresetModel struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

type llmProviderPresetDocument struct {
	Order      int                      `json:"order,omitzero"`
	ID         string                   `json:"id"`
	Name       string                   `json:"name"`
	APIBackend string                   `json:"api_backend"`
	BaseURL    string                   `json:"base_url"`
	Models     []llmPresetModelDocument `json:"models"`
}

type llmPresetModelDocument struct {
	ID              string   `json:"id"`
	Name            string   `json:"name,omitempty"`
	ContextWindow   *int     `json:"context_window,omitzero"`
	MaxOutputTokens *int     `json:"max_output_tokens,omitzero"`
	InputModalities []string `json:"input_modalities,omitempty"`
}

type llmProviderPresetsFile struct {
	Version   int                         `json:"version"`
	Providers []llmProviderPresetDocument `json:"providers"`
}

func decodeLLMProviderPresets(data []byte) ([]LLMProviderPreset, error) {
	var file llmProviderPresetsFile
	if err := json.Unmarshal(data, &file, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("decode llm_provider_presets_file: %w", err)
	}
	if file.Version != 1 || file.Providers == nil {
		return nil, errors.New("llm_provider_presets_file requires version 1 and a providers array")
	}
	providers := make([]LLMProviderPreset, 0, len(file.Providers))
	seen := make(map[string]bool)
	for index, document := range file.Providers {
		preset, err := presetFromDocument(document)
		if err == nil {
			err = normalizeLLMProviderPreset(&preset)
		}
		if err != nil {
			return nil, fmt.Errorf("llm_provider_presets_file.providers[%d]: %w", index, err)
		}
		if seen[preset.ID] {
			return nil, fmt.Errorf("llm_provider_presets_file.providers[%d]: duplicate provider id", index)
		}
		seen[preset.ID] = true
		providers = append(providers, preset)
	}
	slices.SortStableFunc(providers, func(left, right LLMProviderPreset) int { return cmp.Compare(left.Order, right.Order) })
	return providers, nil
}

func presetFromDocument(document llmProviderPresetDocument) (LLMProviderPreset, error) {
	preset := LLMProviderPreset{Order: document.Order, ID: document.ID, Name: document.Name, APIBackend: document.APIBackend, BaseURL: document.BaseURL}
	if document.Models == nil {
		return preset, nil
	}
	preset.Models = make([]LLMPresetModel, 0, len(document.Models))
	for index, model := range document.Models {
		if err := validateLegacyPresetCapabilities(model); err != nil {
			return LLMProviderPreset{}, fmt.Errorf("models[%d]: %w", index, err)
		}
		preset.Models = append(preset.Models, LLMPresetModel{ID: model.ID, Name: model.Name})
	}
	return preset, nil
}

func normalizeLLMProviderPreset(preset *LLMProviderPreset) error {
	if preset.Order < 0 || preset.Order > 9007199254740991 {
		return errors.New("order must be a nonnegative safe integer")
	}
	preset.ID = strings.TrimSpace(preset.ID)
	preset.Name = strings.TrimSpace(preset.Name)
	preset.BaseURL = strings.TrimRight(strings.TrimSpace(preset.BaseURL), "/")
	if !llmPresetIDPattern.MatchString(preset.ID) || preset.ID == "organization" {
		return errors.New("id must be a non-reserved provider identifier")
	}
	if preset.Name == "" || utf8.RuneCountInString(preset.Name) > 100 {
		return errors.New("name must contain 1 to 100 characters")
	}
	if preset.APIBackend != "messages" && preset.APIBackend != "chat_completions" && preset.APIBackend != "responses" {
		return errors.New("api_backend must be messages, chat_completions or responses")
	}
	u, err := url.Parse(preset.BaseURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("base_url must be an HTTP(S) URL without credentials, query or fragment")
	}
	if len(preset.Models) > 100 {
		return errors.New("models must contain at most 100 entries")
	}
	if preset.Models == nil {
		preset.Models = []LLMPresetModel{}
	}
	seen := make(map[string]bool)
	for index := range preset.Models {
		m := &preset.Models[index]
		m.ID, m.Name = strings.TrimSpace(m.ID), strings.TrimSpace(m.Name)
		if err := validateLLMPresetModel(*m); err != nil {
			return fmt.Errorf("models[%d]: %w", index, err)
		}
		if seen[m.ID] {
			return fmt.Errorf("models[%d]: duplicate model id", index)
		}
		seen[m.ID] = true
	}
	return nil
}

func validateLLMPresetModel(model LLMPresetModel) error {
	if model.ID == "" || utf8.RuneCountInString(model.ID) > 255 || utf8.RuneCountInString(model.Name) > 100 {
		return errors.New("model id must contain 1 to 255 characters and name at most 100 characters")
	}
	return nil
}

func validateLegacyPresetCapabilities(model llmPresetModelDocument) error {
	for _, value := range []*int{model.ContextWindow, model.MaxOutputTokens} {
		if value != nil && (*value <= 0 || *value > 9007199254740991) {
			return errors.New("model token limits must be positive safe integers")
		}
	}
	if model.InputModalities == nil {
		return nil
	}
	if len(model.InputModalities) == 0 || len(model.InputModalities) > 2 {
		return errors.New("input_modalities must be a nonempty set of text/image")
	}
	for index, modality := range model.InputModalities {
		if (modality != "text" && modality != "image") || slices.Contains(model.InputModalities[:index], modality) {
			return errors.New("input_modalities must be a nonempty set of text/image")
		}
	}
	return nil
}

type LLMProviderPresetCatalog struct {
	Providers []LLMProviderPreset `json:"providers"`
}

func ReadLLMProviderPresetCatalog(path string) (LLMProviderPresetCatalog, error) {
	data := defaultLLMProviderPresets
	if path != "" {
		var err error
		data, err = os.ReadFile(path)
		if err != nil {
			return LLMProviderPresetCatalog{}, err
		}
	}
	providers, err := decodeLLMProviderPresets(data)
	if err != nil {
		return LLMProviderPresetCatalog{}, err
	}
	return LLMProviderPresetCatalog{Providers: providers}, nil
}

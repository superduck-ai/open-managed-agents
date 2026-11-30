package modelcaps

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

const maxSafeInteger = 9007199254740991

type Capabilities struct {
	ContextWindow   *int     `json:"context_window,omitzero"`
	MaxOutputTokens *int     `json:"max_output_tokens,omitzero"`
	InputModalities []string `json:"input_modalities,omitempty"`
}

type Model struct {
	ID string `json:"id"`
	Capabilities
}

type catalogFile struct {
	Version int     `json:"version"`
	Models  []Model `json:"models"`
}

func decodeCatalog(data []byte) ([]Model, error) {
	var file catalogFile
	if err := json.Unmarshal(data, &file, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("decode model capabilities: %w", err)
	}
	if file.Version != 1 || file.Models == nil {
		return nil, errors.New("model capabilities require version 1 and a models array")
	}
	if err := rejectNullCapabilities(data); err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(file.Models))
	for index, model := range file.Models {
		if err := validateModel(model); err != nil {
			return nil, fmt.Errorf("model capabilities models[%d]: %w", index, err)
		}
		if seen[model.ID] {
			return nil, fmt.Errorf("model capabilities models[%d]: duplicate model id %q", index, model.ID)
		}
		seen[model.ID] = true
	}
	return file.Models, nil
}

func rejectNullCapabilities(data []byte) error {
	var raw struct {
		Models []map[string]jsontext.Value `json:"models"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("decode model capabilities: %w", err)
	}
	for index, fields := range raw.Models {
		for _, name := range []string{"context_window", "max_output_tokens", "input_modalities"} {
			if value, ok := fields[name]; ok && value.Kind() == 'n' {
				return fmt.Errorf("model capabilities models[%d]: %s must not be null", index, name)
			}
		}
	}
	return nil
}

func validateModel(model Model) error {
	if model.ID == "" || strings.TrimSpace(model.ID) != model.ID || utf8.RuneCountInString(model.ID) > 255 {
		return errors.New("id must contain 1 to 255 characters without surrounding whitespace")
	}
	for _, value := range []*int{model.ContextWindow, model.MaxOutputTokens} {
		if value != nil && (*value <= 0 || *value > maxSafeInteger) {
			return errors.New("token limits must be positive safe integers")
		}
	}
	if model.MaxOutputTokens != nil && model.ContextWindow == nil {
		return errors.New("max_output_tokens requires context_window")
	}
	if model.MaxOutputTokens != nil && *model.MaxOutputTokens >= *model.ContextWindow {
		return errors.New("max_output_tokens must be less than context_window")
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

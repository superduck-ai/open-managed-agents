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

var effortLevels = []string{"low", "medium", "high", "xhigh", "max"}

func AllEffortLevels() []string {
	return slices.Clone(effortLevels)
}

func ValidEffortLevel(level string) bool {
	return slices.Contains(effortLevels, level)
}

type BackendEfforts struct {
	Messages        []string `json:"messages,omitempty"`
	ChatCompletions []string `json:"chat_completions,omitempty"`
	Responses       []string `json:"responses,omitempty"`
}

type Capabilities struct {
	ContextWindow   *int            `json:"context_window,omitzero"`
	MaxOutputTokens *int            `json:"max_output_tokens,omitzero"`
	InputModalities []string        `json:"input_modalities,omitempty"`
	Efforts         *BackendEfforts `json:"efforts,omitempty"`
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
		for _, name := range []string{"context_window", "max_output_tokens", "input_modalities", "efforts"} {
			value, ok := fields[name]
			if !ok {
				continue
			}
			if value.Kind() == 'n' {
				return fmt.Errorf("model capabilities models[%d]: %s must not be null", index, name)
			}
			if name == "efforts" {
				if err := rejectNullEffortLevels(index, value); err != nil {
					return err
				}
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
	if err := validateEfforts(model.Efforts); err != nil {
		return err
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

func rejectNullEffortLevels(index int, value jsontext.Value) error {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(value, &fields); err != nil {
		return fmt.Errorf("model capabilities models[%d]: efforts must list backends", index)
	}
	for _, name := range []string{"messages", "chat_completions", "responses"} {
		level, ok := fields[name]
		if ok && level.Kind() == 'n' {
			return fmt.Errorf("model capabilities models[%d]: efforts.%s must not be null", index, name)
		}
	}
	return nil
}

func validateEfforts(efforts *BackendEfforts) error {
	if efforts == nil {
		return nil
	}
	listed := 0
	for _, levels := range [][]string{efforts.Messages, efforts.ChatCompletions, efforts.Responses} {
		if levels == nil {
			continue
		}
		listed++
		if err := validateEffortLevels(levels); err != nil {
			return err
		}
	}
	if listed == 0 {
		return errors.New("efforts must list at least one backend")
	}
	return nil
}

func validateEffortLevels(efforts []string) error {
	if len(efforts) == 0 || len(efforts) > len(effortLevels) {
		return errors.New("efforts must be a nonempty subset of low, medium, high, xhigh, max")
	}
	for index, level := range efforts {
		if !slices.Contains(effortLevels, level) || slices.Contains(efforts[:index], level) {
			return errors.New("efforts must be a nonempty subset of low, medium, high, xhigh, max")
		}
	}
	return nil
}

func (c Capabilities) EffortsFor(backend string) []string {
	if c.Efforts == nil {
		return nil
	}
	switch backend {
	case "messages":
		return c.Efforts.Messages
	case "chat_completions":
		return c.Efforts.ChatCompletions
	case "responses":
		return c.Efforts.Responses
	default:
		return nil
	}
}

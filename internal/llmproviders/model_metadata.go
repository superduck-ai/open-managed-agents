package llmproviders

import (
	"slices"
	"unicode/utf8"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
)

func ApplyNewModelDefaults(models, existing db.LLMModels, view *modelcaps.Store) db.LLMModels {
	known := make(map[string]bool, len(existing))
	for _, model := range existing {
		known[model.ID] = true
	}
	for i := range models {
		model := &models[i]
		if known[model.ID] {
			continue
		}
		defaults, ok := view.Lookup(model.ID)
		if !ok {
			continue
		}
		if model.ContextWindow == nil && model.MaxOutputTokens == nil {
			model.ContextWindow, model.MaxOutputTokens = defaults.ContextWindow, defaults.MaxOutputTokens
		} else if model.ContextWindow == nil && defaults.ContextWindow != nil &&
			*model.MaxOutputTokens < *defaults.ContextWindow {
			model.ContextWindow = defaults.ContextWindow
		} else if model.MaxOutputTokens == nil && defaults.MaxOutputTokens != nil &&
			model.ContextWindow != nil && *defaults.MaxOutputTokens < *model.ContextWindow {
			model.MaxOutputTokens = defaults.MaxOutputTokens
		}
		if model.InputModalities == nil {
			model.InputModalities = defaults.InputModalities
		}
	}
	return models
}

func ValidateModelMetadata(model db.LLMModel) error {
	if utf8.RuneCountInString(model.Name) > 100 {
		return ErrModelNameInvalid
	}
	for _, value := range []*int{model.ContextWindow, model.MaxOutputTokens} {
		if value != nil && !validModelTokenLimit(*value) {
			return ErrModelCapacityInvalid
		}
	}
	if image := model.ImageInput; image != nil {
		for _, value := range []int{image.MaxImages, image.MaxRequestImageBytes, image.MaxImageBytes, image.MaxLongEdge, image.MaxPixels, image.TokensPerMegapixel} {
			if value < 0 || int64(value) > MaxMessagesRequestBodyBytes {
				return ErrModelImageInputInvalid
			}
		}
	}
	if model.InputModalities == nil {
		return nil
	}
	if len(model.InputModalities) == 0 || len(model.InputModalities) > 2 {
		return ErrModelModalitiesInvalid
	}
	for i, value := range model.InputModalities {
		if value != "text" && value != "image" || slices.Contains(model.InputModalities[:i], value) {
			return ErrModelModalitiesInvalid
		}
	}
	return nil
}

func validModelTokenLimit(value int) bool {
	return value > 0 && value <= 9007199254740991
}

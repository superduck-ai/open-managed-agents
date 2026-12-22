package llmproviders

import (
	"cmp"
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
		if !known[models[i].ID] {
			fillModelDefaults(&models[i], db.LLMModel{}, view)
		}
	}
	return models
}

func ApplyDiscoveredDefaults(models, saved db.LLMModels, remaining int, view *modelcaps.Store) {
	known := make(map[string]db.LLMModel, len(saved))
	for _, model := range saved {
		known[model.ID] = model
	}
	for i := range models {
		existing, ok := known[models[i].ID]
		if !ok {
			if remaining <= 0 {
				continue
			}
			remaining--
		}
		fillModelDefaults(&models[i], existing, view)
	}
}

func fillModelDefaults(model *db.LLMModel, saved db.LLMModel, view *modelcaps.Store) {
	missing := modelcaps.Missing{
		Window: model.ContextWindow == nil && saved.ContextWindow == nil,
		Output: model.MaxOutputTokens == nil && saved.MaxOutputTokens == nil,
		Inputs: model.InputModalities == nil && saved.InputModalities == nil,
	}
	if missing == (modelcaps.Missing{}) {
		return
	}
	defaults := view.ForModel(model.ID, missing)
	window, output := cmp.Or(saved.ContextWindow, model.ContextWindow), cmp.Or(saved.MaxOutputTokens, model.MaxOutputTokens)
	if missing.Window && missing.Output {
		model.ContextWindow, model.MaxOutputTokens = defaults.ContextWindow, defaults.MaxOutputTokens
	} else if missing.Window && defaults.ContextWindow != nil && *output < *defaults.ContextWindow {
		model.ContextWindow = defaults.ContextWindow
	} else if missing.Output && defaults.MaxOutputTokens != nil && *defaults.MaxOutputTokens < *window {
		model.MaxOutputTokens = defaults.MaxOutputTokens
	}
	if missing.Inputs {
		model.InputModalities = defaults.InputModalities
	}
}

func fillModelCapacity(window, output, candidateWindow, candidateOutput *int) (*int, *int) {
	if window == nil && output == nil {
		return candidateWindow, candidateOutput
	}
	if window == nil && output != nil && candidateWindow != nil && *output < *candidateWindow {
		window = candidateWindow
	}
	if output == nil && window != nil && candidateOutput != nil && *candidateOutput < *window {
		output = candidateOutput
	}
	return window, output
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

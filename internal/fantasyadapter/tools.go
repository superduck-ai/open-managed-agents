package fantasyadapter

import (
	"encoding/json"
	"fmt"

	"charm.land/fantasy"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

func ProjectToolStep(step *harness.ToolStep) ([]fantasy.Tool, error) {
	if step == nil {
		return nil, nil
	}
	return ProjectTools(step.Schemas())
}

func ProjectTools(schemas []harness.ToolSchema) ([]fantasy.Tool, error) {
	if len(schemas) == 0 {
		return nil, nil
	}
	tools := make([]fantasy.Tool, 0, len(schemas))
	for _, schema := range schemas {
		definition := fantasy.FunctionTool{
			Name:        schema.Name,
			Description: schema.Description,
		}
		if len(schema.InputSchema) > 0 {
			if err := json.Unmarshal(schema.InputSchema, &definition.InputSchema); err != nil {
				return nil, fmt.Errorf("decode input schema for tool %q: %w", schema.Name, err)
			}
		}
		tools = append(tools, definition)
	}
	return tools, nil
}

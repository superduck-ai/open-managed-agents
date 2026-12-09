package tokenmeter

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

type RequestEnvelope struct {
	Provider        string
	Model           string
	APIBackend      string
	Effort          string
	MaxOutputTokens int64
	Tools           []harness.ToolSchema
}

func (e RequestEnvelope) IsEmpty() bool {
	return e.Provider == "" &&
		e.Model == "" &&
		e.APIBackend == "" &&
		e.Effort == "" &&
		e.MaxOutputTokens == 0 &&
		len(e.Tools) == 0
}

type canonicalToolSchema struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

type canonicalEnvelopePayload struct {
	Provider        string                `json:"provider,omitempty"`
	Model           string                `json:"model,omitempty"`
	APIBackend      string                `json:"api_backend,omitempty"`
	Effort          string                `json:"effort,omitempty"`
	MaxOutputTokens int64                 `json:"max_output_tokens,omitempty"`
	Tools           []canonicalToolSchema `json:"tools,omitempty"`
}

func CanonicalizeEnvelope(env RequestEnvelope) RequestEnvelope {
	out := RequestEnvelope{
		Provider:        env.Provider,
		Model:           env.Model,
		APIBackend:      env.APIBackend,
		Effort:          env.Effort,
		MaxOutputTokens: env.MaxOutputTokens,
	}
	if len(env.Tools) > 0 {
		out.Tools = make([]harness.ToolSchema, len(env.Tools))
		for i, tool := range env.Tools {
			out.Tools[i] = harness.ToolSchema{
				Name:        tool.Name,
				Description: tool.Description,
				InputSchema: canonicalJSONBytes(tool.InputSchema),
			}
		}
	}
	return out
}

type analyzedEnvelope struct {
	digest      string
	toolsTokens int64
}

func analyzeEnvelope(env RequestEnvelope) analyzedEnvelope {
	var canonicalTools []canonicalToolSchema
	var toolsTokens int64
	if len(env.Tools) > 0 {
		canonicalTools = normalizeToolSchemas(env.Tools)
		if encodedTools, err := json.Marshal(canonicalTools); err == nil && len(encodedTools) > 0 {
			toolsTokens = (int64(len(encodedTools))+CharsPerToken-1)/CharsPerToken + BlockOverhead
		}
	}
	payload := canonicalEnvelopePayload{
		Provider:        env.Provider,
		Model:           env.Model,
		APIBackend:      env.APIBackend,
		Effort:          env.Effort,
		MaxOutputTokens: env.MaxOutputTokens,
		Tools:           canonicalTools,
	}
	encoded, _ := json.Marshal(payload)
	sum := sha256.Sum256(encoded)
	return analyzedEnvelope{
		digest:      hex.EncodeToString(sum[:]),
		toolsTokens: toolsTokens,
	}
}

func EnvelopeDigest(env RequestEnvelope) string {
	return analyzeEnvelope(env).digest
}

func EnvelopeEquals(left, right RequestEnvelope) bool {
	return EnvelopeDigest(left) == EnvelopeDigest(right)
}

func normalizeToolSchemas(tools []harness.ToolSchema) []canonicalToolSchema {
	if len(tools) == 0 {
		return nil
	}
	out := make([]canonicalToolSchema, len(tools))
	for i, tool := range tools {
		out[i] = canonicalToolSchema{
			Name:        tool.Name,
			Description: tool.Description,
			InputSchema: canonicalJSONBytes(tool.InputSchema),
		}
	}
	return out
}

func canonicalJSONBytes(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return slices.Clone(raw)
	}
	encoded, err := json.Marshal(decoded)
	if err != nil {
		return slices.Clone(raw)
	}
	return encoded
}

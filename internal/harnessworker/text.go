package harnessworker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/fantasyadapter"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func (w *Worker) executeTextTurn(ctx context.Context, claim db.HarnessTurnClaim, token string, delivery deliveryEnvelope) error {
	inputs, toolCount, err := w.modelInputs(ctx, claim, delivery)
	if err != nil {
		return err
	}
	if len(inputs) == 0 {
		return errors.New("harness model inputs are missing")
	}
	if len(inputs[0].Message.Metadata) != 0 {
		root := cloudharness.ThreadID(claim.Lease.Ref.SessionUUID)
		if err := w.database.HarnessState(claim.Lease).SetMetadata(ctx, root, inputs[0].Message.Metadata); err != nil {
			return err
		}
	}
	session, err := w.resolveClaimSession(ctx, claim)
	if err != nil {
		return err
	}
	pipeline, err := w.stepPipeline()
	if err != nil {
		return err
	}
	var toolStep *cloudharness.ToolStep
	var available []fantasy.Tool
	var mcpInstructions []sessioncontract.HarnessMCPServerInstruction
	mcpResolved := false
	if toolCount < db.HarnessMaxToolCalls {
		toolStep, mcpInstructions, err = w.buildToolStep(ctx, pipeline, session, claim, token)
		if err != nil {
			return err
		}
		available, err = fantasyadapter.ProjectToolStep(toolStep)
		if err != nil {
			return err
		}
		mcpResolved = true
	}
	conversation := w.database.HarnessConversation(claim.Lease)
	threadID := inputs[0].Message.GroupID
	loaded, err := w.loadThreadHistory(ctx, conversation, claim, threadID)
	if err != nil {
		return err
	}
	history := loaded.Messages
	summaryUpTo := loaded.SummaryUpTo
	for _, input := range inputs {
		present, err := loaded.HasMessageID(ctx, conversation, threadID, input.DedupID)
		if err != nil {
			return err
		}
		if !present {
			message, ok := input.Message.Content.(cloudharness.Message)
			if !ok {
				return fmt.Errorf("invalid harness model input %T", input.Message.Content)
			}
			history = append(history, message)
		}
	}
	catalog, err := llmproviders.LoadCatalog(ctx, w.database, claim.Lease.Ref.OrganizationUUID)
	if err != nil {
		return fmt.Errorf("load harness model catalog: %w", err)
	}
	model, err := resolveModelConfig(claim, session.AgentSnapshot, catalog)
	if err != nil {
		return err
	}
	stepCtx := withStepScope(ctx, stepScope{
		session:         session,
		claim:           claim,
		token:           token,
		model:           model,
		summaryUpTo:     summaryUpTo,
		mcpResolved:     mcpResolved,
		mcpInstructions: mcpInstructions,
	})
	preStep, err := pipeline.PrepareStep(stepCtx, cloudharness.PrepareStepInput{
		ThreadID:                 threadID,
		Provider:                 model.providerSlug(),
		ModelID:                  model.id,
		ContextWindow:            model.contextWindow,
		ReservedCompletionTokens: model.maxOutputTokens,
		PromptInput: cloudharness.PromptAssembleInput{
			ThreadID: threadID,
			ModelID:  model.id,
			Tools:    toolStep,
		},
		Inputs:  inputs,
		History: history,
	})
	if err != nil {
		return err
	}
	history = preStep.History
	var pendingInjected []codesessions.HarnessInjectedMessage
	for _, item := range preStep.InjectedMessages {
		present, err := loaded.HasMessageID(ctx, conversation, threadID, item.ID)
		if err != nil {
			return err
		}
		if !present {
			history = append(history, item.Message)
			pendingInjected = append(pendingInjected, codesessions.HarnessInjectedMessage{
				ID:     item.ID,
				Text:   item.Message.Text,
				Source: item.Message.Source,
			})
		}
	}
	resolvedHistory, err := pipeline.ProjectHistory(stepCtx, cloudharness.HistoryProjectionInput{
		ThreadID: threadID,
		ModelID:  model.id,
	}, history)
	if err != nil {
		return err
	}
	_, committed, err := w.runModelStreamWithPrompt(stepCtx, claim, model, preStep.Prompt, available, resolvedHistory, preStep.Inputs, pendingInjected)
	if err != nil {
		return err
	}
	if committed && claim.Watermark.Exists && w.historyCache != nil {
		w.historyCache.SyncCommitted(ctx, conversation, claim.Lease.Ref.SessionUUID, threadID, claim.Watermark.MessageCount)
	}
	return nil
}

func (w *Worker) modelInputs(ctx context.Context, claim db.HarnessTurnClaim, delivery deliveryEnvelope) ([]cloudharness.StepInput, int, error) {
	threadID := claim.Lease.Ref.EffectiveThreadUUID()
	if claim.Task.Kind == db.HarnessCompactionContinueTask {
		var prompt string
		var err error
		if claim.Subagent != nil {
			prompt, err = w.database.HarnessDelegationPrompt(ctx, claim.Lease, claim.CodeSession.SessionExternalID)
		} else {
			prompt, err = w.database.HarnessOriginalUserPrompt(ctx, claim.Lease)
		}
		if err != nil {
			return nil, 0, err
		}
		toolCount, err := w.database.HarnessExecutionToolCount(ctx, claim.Lease)
		if err != nil {
			return nil, 0, err
		}
		return []cloudharness.StepInput{{
			Message: cloudharness.InputMessage{
				GroupID: cloudharness.ThreadID(threadID),
				Content: cloudharness.UserMessage{Text: cloudharness.CompactionContinuationPrompt(prompt)},
			},
			DedupID: claim.Task.UUID + ":continue",
		}}, toolCount, nil
	}
	if claim.Task.Kind == db.HarnessModelTask {
		continuation, err := w.loadContinuation(ctx, claim.Task)
		if err != nil {
			return nil, 0, err
		}
		return continuation.stepInputs(threadID), continuation.ToolCount, nil
	}
	input, err := w.loadTurnStepInput(ctx, claim, delivery)
	return []cloudharness.StepInput{input}, 0, err
}

const (
	defaultMaxOutputTokens           = 16 * 1024
	defaultContextWindow             = 262_144
	anthropicInterleavedThinkingBeta = "interleaved-thinking-2025-05-14"
)

type modelConfig struct {
	id              string
	apiBackend      string
	prompt          string
	effort          string
	maxOutputTokens int64
	contextWindow   int64
	selected        *llmproviders.CatalogModel
}

func (c modelConfig) providerSlug() string {
	if c.selected == nil {
		return ""
	}
	return c.selected.Provider.Slug
}

func resolveModelConfig(claim db.HarnessTurnClaim, rootSnapshot json.RawMessage, catalog llmproviders.Catalog) (modelConfig, error) {
	modelID, prompt, err := codesessions.HarnessModelConfiguration(claim, rootSnapshot)
	if err != nil {
		return modelConfig{}, err
	}
	effort, err := codesessions.HarnessModelEffort(claim, rootSnapshot)
	if err != nil {
		return modelConfig{}, fmt.Errorf("resolve harness model effort: %w", err)
	}
	selected, err := catalog.Lookup(modelID)
	if err != nil {
		return modelConfig{}, fmt.Errorf("resolve harness session model: %w", err)
	}
	apiBackend := selected.Provider.APIBackend
	if apiBackend == "" {
		apiBackend = llmproviders.Messages
	}
	selectedCopy := selected
	config := modelConfig{
		id:              selected.QualifiedModelID(),
		apiBackend:      apiBackend,
		prompt:          prompt,
		effort:          effort,
		maxOutputTokens: defaultMaxOutputTokens,
		contextWindow:   defaultContextWindow,
		selected:        &selectedCopy,
	}
	if limit := selected.Definition().MaxOutputTokens; limit != nil {
		config.maxOutputTokens = int64(*limit)
	}
	if window := selected.Definition().ContextWindow; window != nil {
		config.contextWindow = int64(*window)
	}
	return config, nil
}

const directPlaceholderEndpoint = "http://oma.direct.internal"
const directPlaceholderAPIKey = "oma-direct"

func (w *Worker) languageModel(ctx context.Context, purpose string, config modelConfig, client *http.Client) (fantasy.LanguageModel, error) {
	headers := map[string]string{}
	if purpose != "" {
		headers["X-OMA-Model-Purpose"] = purpose
	}
	if purpose == "" && config.apiBackend != llmproviders.ChatCompletions && config.effort != "" {
		headers["anthropic-beta"] = anthropicInterleavedThinkingBeta
	}
	provider, err := w.modelProvider(config.apiBackend, headers, client)
	if err != nil {
		return nil, errors.New("configure harness model provider")
	}
	model, err := provider.LanguageModel(ctx, config.id)
	if err != nil {
		return nil, errors.New("configure harness session model")
	}
	return model, nil
}

func (w *Worker) modelProvider(apiBackend string, headers map[string]string, client *http.Client) (fantasy.Provider, error) {
	endpointBase := cmp.Or(w.apiURL, directPlaceholderEndpoint)
	if apiBackend == llmproviders.ChatCompletions {
		baseURL, err := chatCompletionsBaseURL(endpointBase)
		if err != nil {
			return nil, err
		}
		return openaicompat.New(
			openaicompat.WithBaseURL(baseURL),
			openaicompat.WithAPIKey(directPlaceholderAPIKey),
			openaicompat.WithHTTPClient(client),
			openaicompat.WithHeaders(headers),
		)
	}
	return anthropic.New(
		anthropic.WithBaseURL(endpointBase),
		anthropic.WithAPIKey(directPlaceholderAPIKey),
		anthropic.WithHTTPClient(client),
		anthropic.WithHeaders(headers),
	)
}

func chatCompletionsBaseURL(apiURL string) (string, error) {
	trimmed := strings.TrimRight(apiURL, "/")
	if strings.HasSuffix(trimmed, "/v1") {
		return trimmed, nil
	}
	return url.JoinPath(trimmed, "v1")
}

func (w *Worker) model(ctx context.Context, config modelConfig, tools []fantasy.Tool, client *http.Client) (*fantasyadapter.FantasyModel, string, error) {
	prompt, err := w.assemblePrompt(ctx, "", config, false)
	if err != nil {
		return nil, "", err
	}
	adapter, err := w.modelWithPrompt(ctx, config, prompt, tools, client)
	if err != nil {
		return nil, "", err
	}
	return adapter, prompt.RuntimeReminder, nil
}

func (w *Worker) modelWithPrompt(ctx context.Context, config modelConfig, prompt cloudharness.AssembledPrompt, tools []fantasy.Tool, client *http.Client) (*fantasyadapter.FantasyModel, error) {
	model, err := w.languageModel(ctx, "", config, client)
	if err != nil {
		return nil, err
	}
	adapter := fantasyadapter.NewModel(model, tools).
		WithSystemPrompt(prompt.System).
		WithRuntimeReminder(prompt.RuntimeReminder).
		WithMaxOutputTokens(&config.maxOutputTokens)
	if options := modelProviderOptions(config); options != nil {
		adapter = adapter.WithProviderOptions(options)
	}
	return adapter, nil
}

func modelProviderOptions(config modelConfig) fantasy.ProviderOptions {
	if config.effort == "" {
		return nil
	}
	if config.apiBackend == llmproviders.ChatCompletions {
		effort := openai.ReasoningEffort(config.effort)
		return openaicompat.NewProviderOptions(&openaicompat.ProviderOptions{
			ReasoningEffort: &effort,
		})
	}
	effort := anthropic.Effort(config.effort)
	return anthropic.NewProviderOptions(&anthropic.ProviderOptions{
		Effort: &effort,
	})
}

package harnessworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/fantasyadapter"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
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
	session, err := w.loadHarnessSession(ctx, claim.Lease.Ref)
	if err != nil {
		return err
	}
	var available []fantasy.Tool
	if toolCount < db.HarnessMaxToolCalls {
		available, err = w.modelTools(ctx, session, claim, token)
		if err != nil {
			return err
		}
	}
	conversation := w.database.HarnessConversation(claim.Lease)
	threadID := inputs[0].Message.GroupID
	history, summaryUpTo, _, err := conversation.LoadHistoryWithAncestors(ctx, threadID)
	if err != nil {
		return err
	}
	for _, input := range inputs {
		present, err := conversation.HasMessageID(ctx, threadID, input.DedupID)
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
	injected, err := w.prepareSkillInjections(ctx, session, claim, token, history, summaryUpTo, inputs)
	if err != nil {
		return err
	}
	var pendingInjected []codesessions.HarnessInjectedMessage
	for _, item := range injected {
		present, err := conversation.HasMessageID(ctx, threadID, item.ID)
		if err != nil {
			return err
		}
		if !present {
			history = append(history, cloudharness.UserMessage{Text: item.Text, Source: item.Source})
			pendingInjected = append(pendingInjected, item)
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
	history, err = w.resolveHistoryMedia(ctx, claim.Lease.Ref.WorkspaceUUID, history)
	if err != nil {
		return err
	}
	return w.runModelStream(ctx, claim, token, model, available, history, inputs, pendingInjected)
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
	config := modelConfig{
		id:              selected.QualifiedModelID(),
		apiBackend:      apiBackend,
		prompt:          prompt,
		effort:          effort,
		maxOutputTokens: defaultMaxOutputTokens,
		contextWindow:   defaultContextWindow,
	}
	if limit := selected.Definition().MaxOutputTokens; limit != nil {
		config.maxOutputTokens = int64(*limit)
	}
	if window := selected.Definition().ContextWindow; window != nil {
		config.contextWindow = int64(*window)
	}
	return config, nil
}

func (w *Worker) languageModel(ctx context.Context, turnID, token, purpose string, config modelConfig, client *http.Client) (fantasy.LanguageModel, error) {
	headers := map[string]string{sessioncontract.HarnessTurnHeader: turnID}
	if purpose != "" {
		headers["X-OMA-Model-Purpose"] = purpose
	}
	if purpose == "" && config.apiBackend != llmproviders.ChatCompletions && config.effort != "" {
		headers["anthropic-beta"] = anthropicInterleavedThinkingBeta
	}
	provider, err := w.modelProvider(config.apiBackend, token, headers, client)
	if err != nil {
		return nil, errors.New("configure harness model provider")
	}
	model, err := provider.LanguageModel(ctx, config.id)
	if err != nil {
		return nil, errors.New("configure harness session model")
	}
	return model, nil
}

func (w *Worker) modelProvider(apiBackend, token string, headers map[string]string, client *http.Client) (fantasy.Provider, error) {
	if apiBackend == llmproviders.ChatCompletions {
		baseURL, err := chatCompletionsBaseURL(w.apiURL)
		if err != nil {
			return nil, err
		}
		return openaicompat.New(
			openaicompat.WithBaseURL(baseURL),
			openaicompat.WithAPIKey(token),
			openaicompat.WithHTTPClient(client),
			openaicompat.WithHeaders(headers),
		)
	}
	return anthropic.New(
		anthropic.WithBaseURL(w.apiURL),
		anthropic.WithAPIKey(token),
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

func (w *Worker) model(ctx context.Context, turnID, token string, config modelConfig, tools []fantasy.Tool, client *http.Client) (*fantasyadapter.FantasyModel, string, error) {
	model, err := w.languageModel(ctx, turnID, token, "", config, client)
	if err != nil {
		return nil, "", err
	}
	reminder, err := codesessions.HarnessTimeReminder(time.Now())
	if err != nil {
		return nil, "", err
	}
	adapter := fantasyadapter.NewModel(model, tools).
		WithSystemPrompt(config.prompt).
		WithRuntimeReminder(reminder).
		WithMaxOutputTokens(&config.maxOutputTokens)
	if options := modelProviderOptions(config); options != nil {
		adapter = adapter.WithProviderOptions(options)
	}
	return adapter, reminder, nil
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

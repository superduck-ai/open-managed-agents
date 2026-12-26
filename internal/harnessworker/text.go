package harnessworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnesstranscript"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
)

func (w *Worker) executeTextTurn(ctx context.Context, claim db.HarnessTurnClaim, _ string, delivery deliveryEnvelope) error {
	inputs, err := w.modelInputs(ctx, claim, delivery)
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
	toolStep, mcpInstructions, err := w.buildToolStep(ctx, session, claim)
	if err != nil {
		return err
	}
	available := toolStep.Schemas()
	conversation := w.database.HarnessConversation(claim.Lease)
	threadID := inputs[0].Message.GroupID
	loaded, err := w.loadThreadHistory(ctx, conversation, claim, threadID)
	if err != nil {
		return err
	}
	history := loaded.Messages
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
	catalog, model, err := w.loadModelCatalogAndConfig(ctx, claim, session.AgentSnapshot)
	if err != nil {
		return fmt.Errorf("load harness model catalog: %w", err)
	}
	ctx = llmproviders.WithCatalog(ctx, claim.Lease.Ref.OrganizationUUID, catalog)
	stateStore := w.database.HarnessState(claim.Lease)
	step, err := w.newStepExecution(ctx, stepParams{
		session:         session,
		claim:           claim,
		model:           model,
		loadedIDs:       loaded.MessageIDs,
		loadedSeqs:      loaded.MessageSeqs,
		priorCompacted:  loaded.SummaryUpTo != nil,
		summaryStore:    conversation,
		offloadStore:    conversation,
		toolPruneStore:  conversation,
		mcpResolved:     true,
		mcpInstructions: mcpInstructions,
		stepStateStore:  stateStore,
	})
	if err != nil {
		return err
	}
	_, committed, err := w.runModelStep(withClaimTraceContext(ctx, claim.TraceAnchor), modelStepRequest{
		step:     step,
		session:  session,
		claim:    claim,
		config:   model,
		toolStep: toolStep,
		tools:    available,
		history:  history,
		inputs:   inputs,
		hasMessageID: func(checkCtx context.Context, id string) (bool, error) {
			return loaded.HasMessageID(checkCtx, conversation, threadID, id)
		},
	})
	if err != nil {
		return err
	}
	if committed && claim.Watermark.Exists && w.historyCache != nil {
		stats := w.database.PoolStat()
		w.historyCache.warmCommitted(ctx, conversation, claim.Lease.Ref.SessionUUID, threadID, claim.Watermark.TailSeq, stats.MaxConns()-stats.AcquiredConns()-stats.ConstructingConns())
	}
	return nil
}

func (w *Worker) promptInputs(ctx context.Context, claim db.HarnessTurnClaim) ([]cloudharness.StepInput, error) {
	ref := claim.Lease.Ref
	threadID := ref.EffectiveThreadUUID()
	prompt := claim.DelegationPrompt
	if threadID != ref.SessionUUID {
		if claim.Subagent == nil || claim.Subagent.UUID != threadID || claim.Subagent.SessionUUID != ref.SessionUUID || prompt == "" || claim.ParentTurnUUID == "" || claim.InputEventUUID == "" || claim.InputEventUUID != ref.UUID {
			return nil, db.ErrInvalidState
		}
	} else {
		if claim.Subagent != nil {
			return nil, db.ErrInvalidState
		}
		original, err := w.database.HarnessOriginalUserPrompt(ctx, claim.Lease)
		if err != nil {
			return nil, err
		}
		prompt = original
	}
	id, message := claim.InputEventUUID, cloudharness.NewUserMessage(prompt, nil)
	if claim.Subagent != nil {
		message = cloudharness.DelegationMessage(ref.SessionUUID, prompt)
	}
	if claim.Task.Kind == db.HarnessCompactionContinueTask {
		if claim.Task.UUID == "" {
			return nil, db.ErrInvalidState
		}
		id, message = cloudharness.CompactionContinuation(claim.Task.UUID, prompt)
	}
	return []cloudharness.StepInput{{Message: cloudharness.InputMessage{GroupID: cloudharness.ThreadID(threadID), Content: message}, DedupID: id}}, nil
}

func (w *Worker) modelInputs(ctx context.Context, claim db.HarnessTurnClaim, delivery deliveryEnvelope) ([]cloudharness.StepInput, error) {
	threadID := claim.Lease.Ref.EffectiveThreadUUID()
	if claim.Task.Kind == db.HarnessCompactionContinueTask || (claim.Task.Kind == "" && (claim.Subagent != nil || threadID != claim.Lease.Ref.SessionUUID)) {
		return w.promptInputs(ctx, claim)
	}
	if claim.Task.Kind == db.HarnessTurnContinueTask {
		if len(claim.ContinueMessages) == 0 {
			return nil, errors.New("harness turn continuation messages are missing")
		}
		inputs := make([]cloudharness.StepInput, 0, len(claim.ContinueMessages))
		for index, item := range claim.ContinueMessages {
			dedupID := item.ID
			if dedupID == "" {
				dedupID = fmt.Sprintf("%s:turn-continue:%d", claim.Task.UUID, index)
			}
			inputs = append(inputs, cloudharness.StepInput{
				Message: cloudharness.InputMessage{
					GroupID:   cloudharness.ThreadID(threadID),
					Content:   cloudharness.UserMessage{Text: item.Text, Source: item.Source},
					Synthetic: true,
				},
				DedupID: dedupID,
			})
		}
		return inputs, nil
	}
	if claim.Task.Kind == db.HarnessModelTask {
		continuation, err := w.loadContinuation(ctx, claim.Task)
		if err != nil {
			return nil, err
		}
		return continuation.stepInputs(threadID), nil
	}
	input, err := w.loadTurnStepInput(ctx, claim, delivery)
	return []cloudharness.StepInput{input}, err
}

const (
	defaultMaxOutputTokens = 256_000
	defaultContextWindow   = 1_000_000
)

type modelConfig struct {
	transcriptView  bool
	id              string
	apiBackend      string
	prompt          string
	promptLayers    codesessions.HarnessSystemPromptLayers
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

func (c modelConfig) requestModelConfig() cloudharness.RequestModelConfig {
	return cloudharness.RequestModelConfig{
		Provider:        c.providerSlug(),
		Model:           c.id,
		APIBackend:      c.apiBackend,
		Effort:          c.effort,
		MaxOutputTokens: c.maxOutputTokens,
		ContextWindow:   c.contextWindow,
	}
}

func resolveModelConfig(claim db.HarnessTurnClaim, rootSnapshot json.RawMessage, catalog llmproviders.Catalog) (modelConfig, error) {
	return resolveModelConfigWithCapabilities(claim, rootSnapshot, catalog, nil)
}

func resolveModelConfigWithCapabilities(claim db.HarnessTurnClaim, rootSnapshot json.RawMessage, catalog llmproviders.Catalog, capabilities *modelcaps.Store) (modelConfig, error) {
	modelID, promptLayers, err := codesessions.HarnessModelPromptConfiguration(claim, rootSnapshot)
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
	def := llmproviders.WithCatalogCapabilities(selected.Definition(), capabilities)
	config := modelConfig{
		transcriptView:  harnesstranscript.SupportsView(rootSnapshot),
		id:              selected.QualifiedModelID(),
		apiBackend:      apiBackend,
		prompt:          promptLayers.Render(),
		promptLayers:    promptLayers,
		effort:          effort,
		maxOutputTokens: defaultMaxOutputTokens,
		contextWindow:   defaultContextWindow,
		selected:        &selectedCopy,
	}
	if limit := def.MaxOutputTokens; limit != nil {
		config.maxOutputTokens = int64(*limit)
	}
	if window := def.ContextWindow; window != nil {
		config.contextWindow = int64(*window)
	}
	return config, nil
}

const directPlaceholderEndpoint = "http://oma.direct.internal"
const directPlaceholderAPIKey = "oma-direct"

type workerBoundModel struct {
	caller  llm.Caller
	request llm.CallRequest
}

func (m *workerBoundModel) CompletePrompt(ctx context.Context, req cloudharness.ModelRequest) (cloudharness.ModelCompleted, error) {
	bound := m.request
	if req.Prompt.System != "" {
		bound.Prompt.System = req.Prompt.System
	}
	if req.Prompt.RuntimeReminder != "" {
		bound.Prompt.RuntimeReminder = req.Prompt.RuntimeReminder
	}
	bound.History = req.History
	return m.caller.Complete(ctx, bound)
}

func (m *workerBoundModel) Complete(ctx context.Context, history []cloudharness.Message) (cloudharness.ModelCompleted, error) {
	bound := m.request
	bound.History = history
	return m.caller.Complete(ctx, bound)
}

func (w *Worker) buildCallRequest(
	config modelConfig,
	prompt cloudharness.AssembledPrompt,
	tools []cloudharness.ToolSchema,
	client *http.Client,
	purpose string,
	allowMaxTokens bool,
) llm.CallRequest {
	maxTokens := config.maxOutputTokens
	return llm.CallRequest{
		BaseURL:           directPlaceholderEndpoint,
		APIKey:            directPlaceholderAPIKey,
		APIBackend:        config.apiBackend,
		Provider:          config.providerSlug(),
		ModelID:           config.id,
		Effort:            config.effort,
		Purpose:           purpose,
		DisableReasoning:  purpose == "compaction" && !slices.Contains(w.inheritSummaryEffort, config.id),
		Prompt:            prompt,
		Tools:             tools,
		MaxOutputTokens:   &maxTokens,
		HTTPClient:        client,
		AllowMaxTokens:    allowMaxTokens,
		FirstTokenTimeout: w.firstTokenTimeout, RequestTimeout: w.requestTimeout,
		StreamIdleTimeout: w.effectiveStreamIdleTimeout(),
	}
}

func (w *Worker) model(ctx context.Context, config modelConfig, tools []cloudharness.ToolSchema, client *http.Client) (*workerBoundModel, string, error) {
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

func (w *Worker) modelWithPrompt(_ context.Context, config modelConfig, prompt cloudharness.AssembledPrompt, tools []cloudharness.ToolSchema, client *http.Client) (*workerBoundModel, error) {
	return &workerBoundModel{
		caller:  w.effectiveLLMCaller(),
		request: w.buildCallRequest(config, prompt, tools, client, "", true),
	}, nil
}

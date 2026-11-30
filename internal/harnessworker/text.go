package harnessworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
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
		available, err = w.modelTools(session, claim)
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
	return w.runModelStream(ctx, claim, token, model, available, history, inputs, pendingInjected)
}

func (w *Worker) modelInputs(ctx context.Context, claim db.HarnessTurnClaim, delivery deliveryEnvelope) ([]cloudharness.StepInput, int, error) {
	threadID := delivery.Turn.SessionUUID
	if claim.Subagent != nil {
		threadID = claim.Subagent.UUID
		if claim.Task.Kind == db.HarnessSubagentTask {
			prompt, err := w.database.HarnessDelegationPrompt(ctx, claim.Lease, claim.CodeSession.SessionExternalID)
			return []cloudharness.StepInput{{
				Message: cloudharness.InputMessage{GroupID: cloudharness.ThreadID(threadID), Content: cloudharness.UserMessage{Text: prompt}},
				DedupID: claim.Lease.DelegationToolUUID,
			}}, 0, err
		}
	}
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
	input, err := delivery.stepInput(claim.LegacyInput, claim.InputEventUUID)
	return []cloudharness.StepInput{input}, 0, err
}

const (
	defaultMaxOutputTokens = 16 * 1024
	defaultContextWindow   = 262_144
)

type modelConfig struct {
	id              string
	prompt          string
	maxOutputTokens int64
	contextWindow   int64
}

func resolveModelConfig(claim db.HarnessTurnClaim, rootSnapshot json.RawMessage, catalog llmproviders.Catalog) (modelConfig, error) {
	modelID, prompt, err := codesessions.HarnessModelConfiguration(claim, rootSnapshot)
	if err != nil {
		return modelConfig{}, err
	}
	selected, err := catalog.Lookup(modelID)
	if err != nil {
		return modelConfig{}, fmt.Errorf("resolve harness session model: %w", err)
	}
	config := modelConfig{
		id:              selected.QualifiedModelID(),
		prompt:          prompt,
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

func (w *Worker) languageModel(ctx context.Context, turnID, token, purpose, modelID string, client *http.Client) (fantasy.LanguageModel, error) {
	headers := map[string]string{sessioncontract.HarnessTurnHeader: turnID}
	if purpose != "" {
		headers["X-OMA-Model-Purpose"] = purpose
	}
	provider, err := anthropic.New(
		anthropic.WithBaseURL(w.apiURL), anthropic.WithAPIKey(token),
		anthropic.WithHTTPClient(client),
		anthropic.WithHeaders(headers),
	)
	if err != nil {
		return nil, errors.New("configure harness model provider")
	}
	model, err := provider.LanguageModel(ctx, modelID)
	if err != nil {
		return nil, errors.New("configure harness session model")
	}
	return model, nil
}

func (w *Worker) model(ctx context.Context, turnID, token string, config modelConfig, tools []fantasy.Tool, client *http.Client) (*fantasyadapter.FantasyModel, string, error) {
	model, err := w.languageModel(ctx, turnID, token, "", config.id, client)
	if err != nil {
		return nil, "", err
	}
	reminder, err := codesessions.HarnessTimeReminder(time.Now())
	if err != nil {
		return nil, "", err
	}
	return fantasyadapter.NewModel(model, tools).
		WithSystemPrompt(config.prompt).
		WithRuntimeReminder(reminder).
		WithMaxOutputTokens(&config.maxOutputTokens), reminder, nil
}

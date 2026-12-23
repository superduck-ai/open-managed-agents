package harnessworker

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

const toolBatchWaitDuration = time.Second

type toolBatchContinuation struct {
	Results   []cloudharness.SettledToolResult
	ToolCount int
}

func (w *Worker) loadContinuation(ctx context.Context, task db.HarnessTask) (toolBatchContinuation, error) {
	batch, totalCount, err := w.database.LoadHarnessToolContinuation(ctx, task.Ref, task.ToolUUID)
	if err != nil {
		return toolBatchContinuation{}, err
	}
	cont, err := continuationFromTools(task.ToolUUID, batch)
	if err != nil {
		return toolBatchContinuation{}, err
	}
	cont.ToolCount = totalCount
	return cont, nil
}

func continuationFromTools(toolUUID string, tools []db.HarnessTool) (toolBatchContinuation, error) {
	index := slices.IndexFunc(tools, func(tool db.HarnessTool) bool { return tool.UUID == toolUUID })
	if index < 0 {
		return toolBatchContinuation{}, errors.New("harness tool result is missing")
	}
	anchor := tools[index]
	var batch []db.HarnessTool
	for _, tool := range tools {
		if anchor.MessageID != "" {
			if tool.MessageID == anchor.MessageID {
				batch = append(batch, tool)
			}
		} else if tool.UUID == anchor.UUID {
			batch = append(batch, tool)
		}
	}
	results, err := db.HarnessBatchResults(batch, toolUUID)
	if err != nil {
		return toolBatchContinuation{}, err
	}
	return toolBatchContinuation{Results: results, ToolCount: len(tools)}, nil
}

func (c toolBatchContinuation) stepInputs(threadID string) []cloudharness.StepInput {
	inputs := make([]cloudharness.StepInput, 0, len(c.Results))
	for _, item := range c.Results {
		inputs = append(inputs, cloudharness.StepInput{
			Message: cloudharness.InputMessage{GroupID: cloudharness.ThreadID(threadID), Content: item.Result},
			DedupID: item.ID,
		})
	}
	return inputs
}

func (w *Worker) resolveClaimSession(ctx context.Context, claim db.HarnessTurnClaim) (db.Session, error) {
	if claim.Session.UUID != "" && claim.Session.UUID == claim.Lease.Ref.SessionUUID && claim.Session.OrganizationUUID == claim.Lease.Ref.OrganizationUUID {
		return claim.Session, nil
	}
	return w.loadHarnessSession(ctx, claim.Lease.Ref)
}

func (w *Worker) loadThreadHistory(
	ctx context.Context,
	conversation *db.HarnessConversationStore,
	claim db.HarnessTurnClaim,
	threadID cloudharness.ThreadID,
) (LoadedThreadHistory, error) {
	var hint db.HarnessThreadWatermark
	if string(threadID) == claim.Lease.Ref.EffectiveThreadUUID() {
		hint = claim.Watermark
	}
	if w.historyCache != nil {
		return w.historyCache.Load(ctx, conversation, claim.Lease.Ref.SessionUUID, threadID, hint)
	}
	wm := hint
	if !wm.Exists {
		loadedWM, err := conversation.LoadWatermark(ctx, threadID)
		if err != nil {
			return LoadedThreadHistory{}, err
		}
		wm = loadedWM
	}
	if !wm.Exists {
		return LoadedThreadHistory{}, nil
	}
	surface, err := conversation.LoadHistorySurface(ctx, threadID, wm)
	if errors.Is(err, db.ErrInvalidState) {
		return LoadedThreadHistory{}, persistence.ErrIncompleteHistory
	}
	if err != nil {
		return LoadedThreadHistory{}, err
	}
	var summaryUpTo *int64
	if surface.CheckpointSeq > 0 {
		cut := surface.CompactedThroughSeq
		summaryUpTo = &cut
	}
	return LoadedThreadHistory{
		Messages:            surface.Messages,
		MessageSeqs:         surface.EntrySeqs,
		MessageTimesMs:      surface.EntryTimesMs,
		SummaryUpTo:         summaryUpTo,
		CheckpointSeq:       surface.CheckpointSeq,
		CompactedThroughSeq: surface.CompactedThroughSeq,
		TailSeq:             wm.TailSeq,
		ImageOffloads:       surface.ImageOffloads,
		ToolPrunes:          surface.ToolPrunes,
	}, nil
}

func (w *Worker) loadHarnessSession(ctx context.Context, ref db.HarnessTurnRef) (db.Session, error) {
	session, found, err := w.database.GetSessionByUUID(ctx, ref.WorkspaceUUID, ref.SessionUUID)
	if err != nil {
		return db.Session{}, err
	}
	if !found || session.OrganizationUUID != ref.OrganizationUUID {
		return db.Session{}, db.ErrNotFound
	}
	return session, nil
}

func (w *Worker) buildToolStep(ctx context.Context, session db.Session, claim db.HarnessTurnClaim) (*cloudharness.ToolStep, []sessioncontract.HarnessMCPServerInstruction, error) {
	coreTools, err := w.baseToolRegistry()
	if err != nil {
		return nil, nil, err
	}
	return composeToolStep(ctx, coreTools, session, claim, func(fetchCtx context.Context) (sessioncontract.HarnessMCPToolsResponse, error) {
		return w.fetchMCPTools(fetchCtx, claim)
	})
}

func composeToolStep(
	ctx context.Context,
	coreTools *cloudharness.ToolRegistry,
	session db.Session,
	claim db.HarnessTurnClaim,
	fetchMCP func(context.Context) (sessioncontract.HarnessMCPToolsResponse, error),
) (*cloudharness.ToolStep, []sessioncontract.HarnessMCPServerInstruction, error) {
	var coreDefs []cloudharness.ToolDefinition
	var order []string
	if coreTools != nil {
		coreDefs = coreTools.Definitions()
		order = coreTools.ToolOrder()
	}
	execDefs, err := codesessions.HarnessExecutionToolDefinitions(session, claim)
	if err != nil {
		return nil, nil, err
	}
	stepDefs := slices.Clone(execDefs)
	snapshot := session.AgentSnapshot
	if claim.Subagent != nil {
		snapshot = claim.Subagent.AgentSnapshot
	}
	hasMCP, err := codesessions.AgentSnapshotHasMCPServers(snapshot)
	if err != nil {
		return nil, nil, err
	}
	var mcpInstructions []sessioncontract.HarnessMCPServerInstruction
	if hasMCP && fetchMCP != nil {
		mcpCatalog, fetchErr := fetchMCP(ctx)
		if fetchErr != nil {
			return nil, nil, fetchErr
		}
		mcpInstructions = mcpCatalog.ServerInstructions
		for _, tool := range mcpCatalog.Tools {
			stepDefs = append(stepDefs, cloudharness.ToolDefinition{
				Name:        tool.Name,
				Description: tool.Description,
				InputSchema: tool.InputSchema,
				Pool:        cloudharness.ToolPoolMCP,
			})
		}
	}
	merged, err := cloudharness.MergeToolDefinitions(coreDefs, stepDefs)
	if err != nil {
		return nil, nil, err
	}
	step, err := cloudharness.NewToolStep(merged, order)
	if err != nil {
		return nil, nil, err
	}
	return step, mcpInstructions, nil
}

func (w *Worker) fetchMCPTools(ctx context.Context, claim db.HarnessTurnClaim) (sessioncontract.HarnessMCPToolsResponse, error) {
	if w.directRuntime == nil {
		return sessioncontract.HarnessMCPToolsResponse{}, errors.New("harness direct runtime is not configured")
	}
	return w.directRuntime.ResolveHarnessMCPTools(ctx, claim)
}

func (w *Worker) executeTool(ctx context.Context, claim db.HarnessTurnClaim, tool db.HarnessTool) (string, error) {
	if w.directRuntime == nil {
		return "", errors.New("harness direct runtime is not configured")
	}
	if tool.IsAsyncExecute() {
		return w.waitForToolBatch(ctx, claim, tool)
	}
	err := w.directRuntime.CompleteHarnessTool(ctx, claim)
	if errors.Is(err, db.ErrWorkerEpochMismatch) || errors.Is(err, db.ErrNotFound) {
		return "", nil
	}
	return "", err
}

func (w *Worker) waitForToolBatch(ctx context.Context, claim db.HarnessTurnClaim, tool db.HarnessTool) (string, error) {
	ready, err := w.directRuntime.WaitHarnessToolBatch(ctx, claim.Lease, claim.Task.UUID, tool.MessageID, toolBatchWaitDuration)
	if err != nil {
		if errors.Is(err, db.ErrWorkerEpochMismatch) || errors.Is(err, db.ErrNotFound) {
			return "", nil
		}
		return "", err
	}
	if ready {
		return "", nil
	}
	state, err := w.database.ParkHarnessToolResult(ctx, claim.Lease, claim.Task.ToolUUID)
	if errors.Is(err, db.ErrWorkerEpochMismatch) {
		return "", nil
	}
	return state, err
}

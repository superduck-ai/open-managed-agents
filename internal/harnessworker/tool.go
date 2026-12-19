package harnessworker

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/tools"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

const toolBatchWaitDuration = time.Second

type toolBatchResult struct {
	ToolUUID string
	Result   cloudharness.ToolResult
}

type toolBatchContinuation struct {
	Results   []toolBatchResult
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
	slices.SortFunc(batch, func(a, b db.HarnessTool) int { return a.CallIndex - b.CallIndex })
	results := make([]toolBatchResult, 0, len(batch))
	for _, tool := range batch {
		if tool.Result == nil {
			return toolBatchContinuation{}, errors.New("harness tool result is missing")
		}
		var media []cloudharness.ToolMedia
		if len(tool.Media) > 0 {
			media = make([]cloudharness.ToolMedia, len(tool.Media))
			for i, item := range tool.Media {
				media[i] = cloudharness.ToolMedia{
					MediaType:        item.MediaType,
					Data:             item.Data,
					AttachmentSHA256: item.AttachmentSHA256,
					SizeBytes:        item.SizeBytes,
					Width:            item.Width,
					Height:           item.Height,
				}
			}
		}
		results = append(results, toolBatchResult{
			ToolUUID: tool.UUID,
			Result:   cloudharness.ToolResult{CallID: cloudharness.ToolCallID(tool.CallID), Text: *tool.Result, Media: media, Failed: tool.Failed},
		})
	}
	return toolBatchContinuation{Results: results, ToolCount: len(tools)}, nil
}

func (c toolBatchContinuation) stepInputs(threadID string) []cloudharness.StepInput {
	inputs := make([]cloudharness.StepInput, 0, len(c.Results))
	for _, item := range c.Results {
		inputs = append(inputs, cloudharness.StepInput{
			Message: cloudharness.InputMessage{GroupID: cloudharness.ThreadID(threadID), Content: item.Result},
			DedupID: item.ToolUUID + ":result",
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
	var afterSeq *int64
	if wm.CompactedThroughSeq > 0 {
		cut := wm.CompactedThroughSeq
		afterSeq = &cut
	}
	var upToSeq *int64
	if wm.TailSeq > 0 {
		upTo := wm.TailSeq
		upToSeq = &upTo
	}
	rows, err := conversation.LoadSequencedEntriesRange(ctx, threadID, afterSeq, upToSeq)
	if err != nil {
		return LoadedThreadHistory{}, err
	}
	if wm.TailSeq > wm.CompactedThroughSeq && !isContiguousDBEntries(rows, wm.CompactedThroughSeq+1, wm.TailSeq) {
		return LoadedThreadHistory{}, persistence.ErrIncompleteHistory
	}
	rawEntries := make([]cloudharness.SequencedEntry, len(rows))
	for i, row := range rows {
		rawEntries[i] = row.Entry
	}
	surface, err := cloudharness.FoldSurfaceWithSummaryFormatter(rawEntries, db.HarnessSummaryMessage)
	if err != nil {
		return LoadedThreadHistory{}, err
	}
	if wm.TailSeq == 0 {
		if surface.TailSeq != 0 || surface.CheckpointSeq != 0 || surface.CompactedThroughSeq != 0 {
			return LoadedThreadHistory{}, persistence.ErrIncompleteHistory
		}
	} else if surface.TailSeq != wm.TailSeq || surface.CheckpointSeq != wm.CheckpointSeq || surface.CompactedThroughSeq != wm.CompactedThroughSeq {
		return LoadedThreadHistory{}, persistence.ErrIncompleteHistory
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

func isContiguousDBEntries(rows []db.HarnessSequencedEntry, wantFirst, wantLast int64) bool {
	if wantLast < wantFirst {
		return len(rows) == 0
	}
	if int64(len(rows)) != wantLast-wantFirst+1 {
		return false
	}
	expected := wantFirst
	for _, row := range rows {
		if row.Seq != expected {
			return false
		}
		expected++
	}
	return true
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

func (w *Worker) buildToolStep(ctx context.Context, pipeline *cloudharness.StepPipeline, session db.Session, claim db.HarnessTurnClaim) (*cloudharness.ToolStep, []sessioncontract.HarnessMCPServerInstruction, error) {
	return composeToolStep(ctx, pipeline, session, claim, func(fetchCtx context.Context) (sessioncontract.HarnessMCPToolsResponse, error) {
		return w.fetchMCPTools(fetchCtx, claim)
	})
}

func composeToolStep(
	ctx context.Context,
	pipeline *cloudharness.StepPipeline,
	session db.Session,
	claim db.HarnessTurnClaim,
	fetchMCP func(context.Context) (sessioncontract.HarnessMCPToolsResponse, error),
) (*cloudharness.ToolStep, []sessioncontract.HarnessMCPServerInstruction, error) {
	base := tools.NewRegistry()
	if pipeline != nil {
		coreTools := pipeline.Tools()
		if err := base.SetToolOrder(coreTools.ToolOrder()); err != nil {
			return nil, nil, err
		}
		if err := base.Include(tools.CoreRegistrySource(coreTools)); err != nil {
			return nil, nil, err
		}
	}
	stepReg := base.Derive()
	if err := stepReg.Include(tools.FuncSource(func(context.Context) ([]cloudharness.ToolDefinition, error) {
		return codesessions.HarnessExecutionToolDefinitions(session, claim)
	})); err != nil {
		return nil, nil, err
	}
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
		if err := stepReg.Include(tools.FuncSource(func(fetchCtx context.Context) ([]cloudharness.ToolDefinition, error) {
			mcpCatalog, fetchErr := fetchMCP(fetchCtx)
			if fetchErr != nil {
				return nil, fetchErr
			}
			mcpInstructions = mcpCatalog.ServerInstructions
			defs := make([]cloudharness.ToolDefinition, 0, len(mcpCatalog.Tools))
			for _, tool := range mcpCatalog.Tools {
				defs = append(defs, cloudharness.ToolDefinition{
					Name:        tool.Name,
					Description: tool.Description,
					InputSchema: tool.InputSchema,
					Pool:        cloudharness.ToolPoolMCP,
				})
			}
			return defs, nil
		})); err != nil {
			return nil, nil, err
		}
	}
	step, err := stepReg.Snapshot(ctx)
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

func (w *Worker) executeTool(ctx context.Context, claim db.HarnessTurnClaim, tool db.HarnessTool) error {
	if w.directRuntime == nil {
		return errors.New("harness direct runtime is not configured")
	}
	if tool.IsAsyncExecute() {
		return w.waitForToolBatch(ctx, claim, tool)
	}
	err := w.directRuntime.CompleteHarnessTool(ctx, claim)
	if errors.Is(err, db.ErrWorkerEpochMismatch) || errors.Is(err, db.ErrNotFound) {
		return nil
	}
	return err
}

func (w *Worker) waitForToolBatch(ctx context.Context, claim db.HarnessTurnClaim, tool db.HarnessTool) error {
	ready, err := w.directRuntime.WaitHarnessToolBatch(ctx, claim.Lease, claim.Task.UUID, tool.MessageID, toolBatchWaitDuration)
	if err != nil {
		if errors.Is(err, db.ErrWorkerEpochMismatch) || errors.Is(err, db.ErrNotFound) {
			return nil
		}
		return err
	}
	if ready {
		return nil
	}
	err = w.database.ParkHarnessTool(ctx, claim.Lease, claim.Task.ToolUUID)
	if errors.Is(err, db.ErrWorkerEpochMismatch) {
		return nil
	}
	return err
}

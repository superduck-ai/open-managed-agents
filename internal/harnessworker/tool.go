package harnessworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/tools"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

type sandboxToolReply struct {
	State string `json:"state"`
}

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
	summary, err := conversation.LoadLatestCompactionSummaryUpTo(ctx, threadID, nil)
	if err != nil {
		return LoadedThreadHistory{}, err
	}
	var startFrom *int64
	if summary != nil {
		startFrom = &summary.UpToOrder
	}
	rows, err := conversation.LoadSequencedHistoryRange(ctx, threadID, startFrom, nil)
	if err != nil {
		return LoadedThreadHistory{}, err
	}
	extra := 0
	if summary != nil {
		extra = 1
	}
	messages := make([]cloudharness.Message, 0, extra+len(rows))
	seqs := make([]int64, 0, extra+len(rows))
	var summaryUpTo *int64
	if summary != nil {
		upTo := summary.UpToOrder
		summaryUpTo = &upTo
		messages = append(messages, db.HarnessSummaryMessage(summary.Summary))
		seqs = append(seqs, upTo)
	}
	for _, row := range rows {
		messages = append(messages, row.Message)
		seqs = append(seqs, row.Seq)
	}
	return LoadedThreadHistory{Messages: messages, MessageSeqs: seqs, SummaryUpTo: summaryUpTo}, nil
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

func (w *Worker) buildToolStep(ctx context.Context, pipeline *cloudharness.StepPipeline, session db.Session, claim db.HarnessTurnClaim, token string) (*cloudharness.ToolStep, []sessioncontract.HarnessMCPServerInstruction, error) {
	return composeToolStep(ctx, pipeline, session, claim, func(fetchCtx context.Context) (sessioncontract.HarnessMCPToolsResponse, error) {
		return w.fetchMCPTools(fetchCtx, claim, token)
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

func (w *Worker) fetchMCPTools(ctx context.Context, claim db.HarnessTurnClaim, token string) (sessioncontract.HarnessMCPToolsResponse, error) {
	endpoint, err := url.JoinPath(w.apiURL, "v2", "ccr-sessions", claim.CodeSession.ExternalID, "harness", "turns", claim.Lease.Ref.UUID, "mcp-tools")
	if err != nil {
		return sessioncontract.HarnessMCPToolsResponse{}, err
	}
	response, err := sendSandboxToolRequest(ctx, w.httpClient(), http.MethodGet, endpoint, token)
	if err != nil {
		return sessioncontract.HarnessMCPToolsResponse{}, err
	}
	defer closeHTTPResponseBody(response.Body)
	if response.StatusCode != http.StatusOK {
		return sessioncontract.HarnessMCPToolsResponse{}, fmt.Errorf("harness mcp tools endpoint returned HTTP %d", response.StatusCode)
	}
	var payload sessioncontract.HarnessMCPToolsResponse
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&payload); err != nil {
		return sessioncontract.HarnessMCPToolsResponse{}, err
	}
	return payload, nil
}

func (w *Worker) executeTool(ctx context.Context, claim db.HarnessTurnClaim, tool db.HarnessTool, token string) error {
	endpoint, err := url.JoinPath(w.apiURL, "v2", "ccr-sessions", claim.CodeSession.ExternalID, "harness", "turns", claim.Task.Ref.UUID, "tools", claim.Task.UUID)
	if err != nil {
		return err
	}
	client := w.httpClient()
	if tool.IsAsyncExecute() {
		return w.waitForToolBatch(ctx, client, claim, endpoint, token)
	}
	response, err := sendSandboxToolRequest(ctx, client, http.MethodPost, endpoint+"/result", token)
	if err != nil {
		return err
	}
	defer closeHTTPResponseBody(response.Body)
	if response.StatusCode != http.StatusNoContent {
		return fmt.Errorf("sandbox tool result gateway returned HTTP %d", response.StatusCode)
	}
	return nil
}

func (w *Worker) waitForToolBatch(ctx context.Context, client *http.Client, claim db.HarnessTurnClaim, endpoint, token string) error {
	reply, settled, err := requestToolBatchWait(ctx, client, endpoint+"/batch?wait_ms=1000", token)
	if err != nil {
		return err
	}
	if settled || reply.State == "ready" {
		return nil
	}
	err = w.database.ParkHarnessTool(ctx, claim.Lease, claim.Task.ToolUUID)
	if errors.Is(err, db.ErrWorkerEpochMismatch) {
		return nil
	}
	return err
}

func sendSandboxToolRequest(ctx context.Context, client *http.Client, method, endpoint, token string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, method, endpoint, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	return client.Do(request)
}

func requestToolBatchWait(ctx context.Context, client *http.Client, endpoint, token string) (sandboxToolReply, bool, error) {
	response, err := sendSandboxToolRequest(ctx, client, http.MethodGet, endpoint, token)
	if err != nil {
		return sandboxToolReply{}, false, err
	}
	defer closeHTTPResponseBody(response.Body)
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusNotFound {
		return sandboxToolReply{}, true, nil
	}
	if response.StatusCode != http.StatusOK {
		return sandboxToolReply{}, false, fmt.Errorf("harness tool batch wait returned HTTP %d", response.StatusCode)
	}
	var result sandboxToolReply
	err = json.NewDecoder(io.LimitReader(response.Body, 16<<20)).Decode(&result)
	if err == nil && result.State == "" {
		err = errors.New("harness tool batch wait returned no state")
	}
	return result, false, err
}

func closeHTTPResponseBody(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 64<<10))
	_ = body.Close()
}

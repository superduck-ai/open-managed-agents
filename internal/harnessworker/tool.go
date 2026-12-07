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

	"charm.land/fantasy"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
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
	tools, err := w.database.ListHarnessTools(ctx, task.Ref)
	if err != nil {
		return toolBatchContinuation{}, err
	}
	return continuationFromTools(task.ToolUUID, tools)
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
				media[i] = cloudharness.ToolMedia{MediaType: item.MediaType, Data: item.Data}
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

func (w *Worker) modelTools(ctx context.Context, session db.Session, claim db.HarnessTurnClaim, token string) ([]fantasy.Tool, error) {
	allowed, err := codesessions.HarnessExecutionTools(session, claim)
	if err != nil {
		return nil, err
	}
	tools := make([]fantasy.Tool, 0, len(allowed))
	for _, tool := range allowed {
		definition := fantasy.FunctionTool{Name: tool.Name, Description: tool.Description}
		if err := json.Unmarshal(tool.InputSchema, &definition.InputSchema); err != nil {
			return nil, err
		}
		tools = append(tools, definition)
	}
	snapshot := session.AgentSnapshot
	if claim.Subagent != nil {
		snapshot = claim.Subagent.AgentSnapshot
	}
	hasMCP, err := codesessions.AgentSnapshotHasMCPServers(snapshot)
	if err != nil {
		return nil, err
	}
	if !hasMCP {
		return tools, nil
	}
	mcpTools, err := w.fetchMCPTools(ctx, claim, token)
	if err != nil {
		return nil, err
	}
	for _, tool := range mcpTools {
		definition := fantasy.FunctionTool{Name: tool.Name, Description: tool.Description}
		if err := json.Unmarshal(tool.InputSchema, &definition.InputSchema); err != nil {
			return nil, err
		}
		tools = append(tools, definition)
	}
	return tools, nil
}

func (w *Worker) fetchMCPTools(ctx context.Context, claim db.HarnessTurnClaim, token string) ([]sessioncontract.HarnessMCPToolDefinition, error) {
	endpoint, err := url.JoinPath(w.apiURL, "v2", "ccr-sessions", claim.CodeSession.ExternalID, "harness", "turns", claim.Lease.Ref.UUID, "mcp-tools")
	if err != nil {
		return nil, err
	}
	client := llmproviders.NewHTTPClient(0)
	response, err := sendSandboxToolRequest(ctx, client, http.MethodGet, endpoint, token)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("harness mcp tools endpoint returned HTTP %d", response.StatusCode)
	}
	var payload sessioncontract.HarnessMCPToolsResponse
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&payload); err != nil {
		return nil, err
	}
	return payload.Tools, nil
}

func (w *Worker) executeTool(ctx context.Context, claim db.HarnessTurnClaim, tool db.HarnessTool, token string) error {
	endpoint, err := url.JoinPath(w.apiURL, "v2", "ccr-sessions", claim.CodeSession.ExternalID, "harness", "turns", claim.Task.Ref.UUID, "tools", claim.Task.UUID)
	if err != nil {
		return err
	}
	client := llmproviders.NewHTTPClient(0)
	if tool.IsAsyncExecute() {
		return w.waitForToolBatch(ctx, client, claim, endpoint, token)
	}
	response, err := sendSandboxToolRequest(ctx, client, http.MethodPost, endpoint+"/result", token)
	if err != nil {
		return err
	}
	defer response.Body.Close()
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
	defer response.Body.Close()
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

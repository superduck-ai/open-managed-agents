package db

import (
	"cmp"
	"context"
	"encoding/json"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/yourbatis"
)

const (
	HarnessMCPCatalogReady            = "ready"
	HarnessMCPCatalogAuthFailed       = "auth_failed"
	HarnessMCPCatalogConnectionFailed = "connection_failed"

	HarnessMCPCallStateRunning          = "running"
	HarnessMCPCallStateSucceeded        = "succeeded"
	HarnessMCPCallStateFailed           = "failed"
	HarnessMCPCallStateAuthFailed       = "auth_failed"
	HarnessMCPCallStateConnectionFailed = "connection_failed"
	HarnessMCPCallStateCancelled        = "cancelled"
	HarnessMCPCallStateExpired          = "expired"
	HarnessMCPCallStateLost             = "lost"
)

type HarnessMCPCatalogTool struct {
	Name        string          `json:"name"`
	RemoteName  string          `json:"remote_name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
	ReadOnly    bool            `json:"read_only,omitempty"`
}

type HarnessMCPCatalog struct {
	SessionUUID         string
	ThreadUUID          string
	ServerName          string
	ServerPrefix        string
	ServerURL           string
	ConfigSHA256        string
	Status              string
	Tools               []HarnessMCPCatalogTool
	Instructions        string
	LastAttemptTurnUUID *string
	ErrorCode           string
	DiscoveredAt        time.Time
	UpdatedAt           time.Time
}

type HarnessMCPToolCall struct {
	ToolUUID          string
	OrganizationUUID  string
	WorkspaceUUID     string
	SessionUUID       string
	ThreadUUID        string
	CodeSessionUUID   string
	ExecutionTurnUUID string
	ToolName          string
	ServerName        string
	WorkerUUID        string
	State             string
	ResultText        string
	ResultMedia       []sessioncontract.HarnessToolMedia
	ResultFailed      bool
	FinishedAt        *time.Time
}

type HarnessMCPToolCallSubmission struct {
	Turn           HarnessTurnRef
	ToolUUID       string
	ServerName     string
	WorkerUUID     string
	LeaseExpiresAt time.Time
	DeadlineAt     time.Time
}

type HarnessMCPToolCallCompletion struct {
	SessionUUID       string
	ThreadUUID        string
	ExecutionTurnUUID string
	ToolUUID          string
	ServerName        string
	State             string
	ResultText        string
	ResultMedia       []sessioncontract.HarnessToolMedia
	ResultFailed      bool
}

type HarnessMCPProxyCredential struct {
	OrganizationUUID      string
	WorkspaceUUID         string
	SessionUUID           string
	SessionExternalID     string
	ThreadUUID            string
	ThreadExternalID      string
	CodeSessionUUID       string
	CodeSessionExternalID string
	ServerName            string
}

func (r harnessMCPCallRow) model() HarnessMCPToolCall {
	call := HarnessMCPToolCall{
		ToolUUID: r.ToolUUID, OrganizationUUID: r.OrganizationUUID, WorkspaceUUID: r.WorkspaceUUID,
		SessionUUID: r.SessionUUID, ThreadUUID: r.ThreadUUID, ExecutionTurnUUID: r.ExecutionTurnUUID,
		ToolName: r.ToolName, ServerName: r.ServerName, State: r.State,
		ResultFailed: r.ResultFailed, FinishedAt: r.FinishedAt,
	}
	if r.CodeSessionUUID != nil {
		call.CodeSessionUUID = *r.CodeSessionUUID
	}
	if r.WorkerUUID != nil {
		call.WorkerUUID = *r.WorkerUUID
	}
	if r.ResultText != nil {
		call.ResultText = *r.ResultText
	}
	call.ResultMedia = decodeHarnessToolMedia(r.ResultMedia)
	return call
}

func HarnessMCPCallDone(state string) bool {
	return state != "" && state != HarnessMCPCallStateRunning
}

func (d *DB) ListHarnessMCPCatalogs(ctx context.Context, sessionUUID, threadUUID string) ([]HarnessMCPCatalog, error) {
	rows, err := NewHarnessMCPMapper(d.mapperDB).ListCatalogs(ctx, sessionUUID, cmp.Or(threadUUID, sessionUUID))
	if err != nil {
		return nil, err
	}
	result := make([]HarnessMCPCatalog, len(rows))
	for i, r := range rows {
		var tools []HarnessMCPCatalogTool
		if len(r.ToolsJSON) > 0 {
			if err := json.Unmarshal(r.ToolsJSON, &tools); err != nil {
				return nil, err
			}
		}
		result[i] = HarnessMCPCatalog{
			SessionUUID: r.SessionUUID, ThreadUUID: r.ThreadUUID, ServerName: r.ServerName,
			ServerPrefix: r.ServerPrefix, ServerURL: r.ServerURL, ConfigSHA256: r.ConfigSHA256,
			Status: r.Status, Tools: tools, Instructions: r.Instructions,
			LastAttemptTurnUUID: r.LastAttemptTurnUUID,
			ErrorCode:           r.ErrorCode, DiscoveredAt: r.DiscoveredAt, UpdatedAt: r.UpdatedAt,
		}
	}
	return result, nil
}

func (d *DB) UpsertHarnessMCPCatalog(ctx context.Context, catalog HarnessMCPCatalog) error {
	tools := catalog.Tools
	if tools == nil {
		tools = []HarnessMCPCatalogTool{}
	}
	encoded, err := json.Marshal(tools)
	if err != nil {
		return err
	}
	return NewHarnessMCPMapper(d.mapperDB).UpsertCatalog(ctx, harnessMCPCatalogUpsertParams{
		SessionUUID: catalog.SessionUUID, ThreadUUID: cmp.Or(catalog.ThreadUUID, catalog.SessionUUID),
		ServerName: catalog.ServerName, ServerPrefix: catalog.ServerPrefix, ServerURL: catalog.ServerURL,
		ConfigSHA256: catalog.ConfigSHA256, Status: catalog.Status, ToolsJSON: string(encoded),
		Instructions: catalog.Instructions, LastAttemptTurnUUID: catalog.LastAttemptTurnUUID, ErrorCode: catalog.ErrorCode,
	})
}

func (d *DB) DispatchHarnessMCPToolCall(ctx context.Context, sub HarnessMCPToolCallSubmission) (HarnessToolExecutionStatus, error) {
	rows, err := NewHarnessMCPMapper(d.mapperDB).StartToolCall(ctx, harnessMCPStartParams{
		Ref: sub.Turn.normalized(), ToolUUID: sub.ToolUUID, ServerName: sub.ServerName,
		WorkerUUID: sub.WorkerUUID, DeadlineAt: sub.DeadlineAt, LeaseExpiresAt: sub.LeaseExpiresAt,
	})
	if err != nil || rows == 0 {
		return HarnessToolExecutionIgnored, err
	}
	return HarnessToolExecutionReady, nil
}

func (d *DB) FailQueuedHarnessMCPToolCall(ctx context.Context, ref HarnessTurnRef, toolUUID, resultText string) (bool, error) {
	rows, err := NewHarnessMCPMapper(d.mapperDB).FailQueuedToolCall(ctx, harnessMCPFailQueuedParams{
		Ref: ref.normalized(), ToolUUID: toolUUID, ResultText: resultText,
	})
	return rows > 0, err
}

func (d *DB) RenewHarnessMCPWorkerLease(ctx context.Context, workerUUID string, leaseExpiresAt time.Time) ([]string, error) {
	rows, err := NewHarnessMCPMapper(d.mapperDB).RenewWorkerLease(ctx, workerUUID, leaseExpiresAt)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i] = row.UUID
	}
	return ids, nil
}

func (d *DB) ReleaseHarnessMCPWorkerLease(ctx context.Context, workerUUID string) ([]HarnessMCPToolCall, error) {
	return d.expireHarnessMCPToolCalls(ctx, workerUUID, 0)
}

func (d *DB) ExpireStaleHarnessMCPToolCalls(ctx context.Context, limit int) ([]HarnessMCPToolCall, error) {
	return d.expireHarnessMCPToolCalls(ctx, "", limit)
}

func (d *DB) expireHarnessMCPToolCalls(ctx context.Context, workerUUID string, limit int) ([]HarnessMCPToolCall, error) {
	rows, err := NewHarnessMCPMapper(d.mapperDB).ExpireToolCalls(ctx, workerUUID, limit)
	if err != nil {
		return nil, err
	}
	calls := make([]HarnessMCPToolCall, len(rows))
	for i, row := range rows {
		calls[i] = row.model()
	}
	return calls, nil
}

func (d *DB) CompleteHarnessMCPToolCall(ctx context.Context, c HarnessMCPToolCallCompletion) (bool, error) {
	var updated bool
	mediaJSON, err := encodeHarnessToolMedia(c.ResultMedia)
	if err != nil {
		return false, err
	}
	err = d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewHarnessMCPMapper(executor)
		rows, err := mapper.CompleteToolCall(ctx, harnessMCPCompleteParams{
			ToolUUID: c.ToolUUID, State: c.State, ResultText: c.ResultText, ResultMedia: mediaJSON, ResultFailed: c.ResultFailed,
		})
		if err != nil || rows == 0 {
			return err
		}
		updated = true
		if c.State == HarnessMCPCallStateAuthFailed || c.State == HarnessMCPCallStateConnectionFailed {
			status, code := HarnessMCPCatalogConnectionFailed, "mcp_connection_failed_error"
			if c.State == HarnessMCPCallStateAuthFailed {
				status, code = HarnessMCPCatalogAuthFailed, "mcp_authentication_failed_error"
			}
			return mapper.MarkCatalogFailed(ctx, c.SessionUUID, cmp.Or(c.ThreadUUID, c.SessionUUID), c.ServerName, status, c.ExecutionTurnUUID, code)
		}
		return nil
	})
	return updated, err
}

func (d *DB) GetHarnessMCPToolCallByUUID(ctx context.Context, organizationUUID, workspaceUUID, toolUUID string) (HarnessMCPToolCall, error) {
	row, found, err := NewHarnessMCPMapper(d.mapperDB).FindToolCallByUUID(ctx, organizationUUID, workspaceUUID, toolUUID)
	if err != nil {
		return HarnessMCPToolCall{}, err
	}
	if !found {
		return HarnessMCPToolCall{}, ErrNotFound
	}
	return row.model(), nil
}

func (d *DB) ListUnsettledHarnessMCPToolEvents(ctx context.Context, limit int) ([]HarnessToolEvent, error) {
	rows, err := NewHarnessMCPMapper(d.mapperDB).ListUnsettledToolEvents(ctx, limit)
	if err != nil {
		return nil, err
	}
	events := make([]HarnessToolEvent, len(rows))
	for i, row := range rows {
		events[i] = ResolveHarnessMCPToolEvent(row.model())
	}
	return events, nil
}

func (d *DB) LookupHarnessMCPCallProxyCredential(ctx context.Context, toolUUID string) (HarnessMCPProxyCredential, bool, error) {
	r, found, err := NewHarnessMCPMapper(d.mapperDB).FindProxyCredentialByToolUUID(ctx, toolUUID)
	if err != nil || !found {
		return HarnessMCPProxyCredential{}, false, err
	}
	return HarnessMCPProxyCredential{
		OrganizationUUID: r.OrganizationUUID, WorkspaceUUID: r.WorkspaceUUID,
		SessionUUID: r.SessionUUID, SessionExternalID: r.SessionExternalID,
		ThreadUUID: r.ThreadUUID, ThreadExternalID: r.ThreadExternalID,
		CodeSessionUUID: r.CodeSessionUUID, CodeSessionExternalID: r.CodeSessionExternalID,
		ServerName: r.ServerName,
	}, true, nil
}

func ResolveHarnessMCPToolEvent(call HarnessMCPToolCall) HarnessToolEvent {
	occurredAt := time.Now().UTC()
	if call.FinishedAt != nil && !call.FinishedAt.IsZero() {
		occurredAt = call.FinishedAt.UTC()
	}
	return HarnessToolEvent{
		Kind: HarnessToolEventKindTerminal, Pool: sessioncontract.HarnessToolPoolMCP,
		OrganizationUUID: call.OrganizationUUID, WorkspaceUUID: call.WorkspaceUUID,
		SessionUUID: call.SessionUUID, ThreadUUID: call.ThreadUUID,
		CodeSessionUUID: call.CodeSessionUUID, CallUUID: call.ToolUUID, ToolUUID: call.ToolUUID,
		ToolName: call.ToolName, Attempt: 1, State: call.State, OccurredAt: occurredAt,
	}
}

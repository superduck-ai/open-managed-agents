package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/yourbatis"
)

type scriptedUsageExecutor struct {
	t           *testing.T
	addedUsage  []byte
	settledRaw  []byte
	idlePayload []byte
}

func (e *scriptedUsageExecutor) Dialect() yourbatis.Dialect {
	return yourbatis.DialectPostgres
}

func (e *scriptedUsageExecutor) rowsFor(columns []string, rows [][]driver.Value) (*sql.Rows, error) {
	database := sql.OpenDB(mapperTestConnector{response: mapperTestResponse{columns: columns, rows: rows}})
	e.t.Cleanup(func() { _ = database.Close() })
	return database.QueryContext(context.Background(), "SELECT scripted")
}

func (e *scriptedUsageExecutor) eventColumns() []string {
	return []string{
		"id", "thread_seq", "uuid", "external_id", "organization_uuid", "workspace_uuid",
		"session_uuid", "session_external_id", "thread_uuid", "thread_external_id",
		"event_type", "payload", "payload_blob_uuid", "tool_use_id", "processed_at",
		"created_at", "deleted_at",
	}
}

func (e *scriptedUsageExecutor) Query(_ context.Context, statement yourbatis.Statement, bound yourbatis.BoundSQL) (*sql.Rows, error) {
	now := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
	switch statement.ID {
	case "SessionEventMapper.InsertIfAbsent":
		args := map[string]any{}
		for _, arg := range bound.Args {
			args[arg.Name] = arg.Value
		}
		deref := func(v any) any {
			if p, ok := v.(*string); ok && p != nil {
				return *p
			}
			return v
		}
		return e.rowsFor(e.eventColumns(), [][]driver.Value{{
			int64(1), int64(1), args["params.UUID"], args["params.ExternalID"], args["params.OrganizationUUID"], args["params.WorkspaceUUID"],
			args["params.SessionUUID"], args["params.SessionExternalID"], deref(args["params.ThreadUUID"]), deref(args["params.ThreadExternalID"]),
			args["params.EventType"], []byte(`{}`), nil, nil, now, now, nil,
		}})
	case "SessionMapper.AddUsage":
		return e.rowsFor([]string{"usage"}, [][]driver.Value{{e.addedUsage}})
	case "SessionEventMapper.HasInputBlockingIdle":
		return e.rowsFor([]string{"exists"}, [][]driver.Value{{false}})
	case "SessionThreadMapper.HasOtherActiveThread":
		return e.rowsFor([]string{"exists"}, [][]driver.Value{{false}})
	case "HarnessLLMMapper.LockCosts":
		return e.rowsFor([]string{"model_base", "tool_base", "web_search_requests", "model_delta", "pending_count", "pending_amount"}, [][]driver.Value{{
			"0", "0", int64(0), "0", int64(0), "0",
		}})
	case "SessionUsageMapper.SumModelRequestMilliseconds":
		return e.rowsFor([]string{"ms"}, [][]driver.Value{{int64(250)}})
	case "SessionEventMapper.InsertBatchIfAbsent":
		e.idlePayload = nil
		for _, arg := range bound.Args {
			if arg.Name == "params.Payloads" {
				if payloads, ok := arg.Value.([]string); ok && len(payloads) == 3 {
					e.idlePayload = []byte(payloads[1])
				}
			}
		}
		rows := make([][]driver.Value, 0, 3)
		for i, eventType := range []string{"session.thread_status_idle", "session.usage", "session.status_idle"} {
			var payload []byte
			if i == 1 {
				payload = e.idlePayload
			} else {
				payload = []byte(`{}`)
			}
			rows = append(rows, []driver.Value{
				int64(i + 2), int64(i + 2), "evt-uuid", "sevt_idle", "org_1", "ws_1",
				"ses_uuid", "sesn_1", "thr_uuid", "sthr_1",
				eventType, payload, nil, nil, now, now, nil,
			})
		}
		return e.rowsFor(e.eventColumns(), rows)
	default:
		e.t.Fatalf("unexpected query statement: %s", statement.ID)
		return nil, nil
	}
}

func (e *scriptedUsageExecutor) Exec(_ context.Context, statement yourbatis.Statement, bound yourbatis.BoundSQL) (sql.Result, error) {
	switch statement.ID {
	case "UsageRecordMapper.Insert":
		return driver.RowsAffected(1), nil
	case "SessionThreadMapper.SettleIdleState":
		for _, arg := range bound.Args {
			if arg.Name == "params.Usage" {
				if raw, ok := arg.Value.(json.RawMessage); ok {
					e.settledRaw = append([]byte(nil), raw...)
				} else if raw, ok := arg.Value.([]byte); ok {
					e.settledRaw = append([]byte(nil), raw...)
				}
			}
		}
		return driver.RowsAffected(1), nil
	default:
		e.t.Fatalf("unexpected exec statement: %s", statement.ID)
		return nil, nil
	}
}

func TestInsertSessionHistoryPropagatesUsageToIdleSettlement(t *testing.T) {
	now := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
	started := now.Add(-time.Second)
	session := Session{
		UUID:                "ses_uuid",
		ExternalID:          "sesn_1",
		OrganizationUUID:    "org_1",
		WorkspaceUUID:       "ws_1",
		ExecutionRuntime:    sessioncontract.CloudHarnessRuntime,
		Status:              "running",
		Usage:               json.RawMessage(`{"input_tokens":100,"output_tokens":20,"cache_read_input_tokens":500}`),
		RuntimeRunningSince: &started,
	}
	primary := SessionThread{
		UUID:              "thr_uuid",
		ExternalID:        "sthr_1",
		OrganizationUUID:  "org_1",
		WorkspaceUUID:     "ws_1",
		SessionUUID:       "ses_uuid",
		SessionExternalID: "sesn_1",
		Status:            "running",
	}
	executor := &scriptedUsageExecutor{
		t:          t,
		addedUsage: []byte(`{"input_tokens":337,"output_tokens":60,"cache_read_input_tokens":3828,"cache_creation":{"ephemeral_5m_input_tokens":12,"ephemeral_1h_input_tokens":0}}`),
	}
	inputTokens := int64(237)
	outputTokens := int64(40)
	cacheReadTokens := int64(3328)
	cache5mTokens := int64(12)
	endEvent := SessionEvent{
		UUID:              "evt_end",
		ExternalID:        "sevt_end",
		OrganizationUUID:  session.OrganizationUUID,
		WorkspaceUUID:     session.WorkspaceUUID,
		SessionUUID:       session.UUID,
		SessionExternalID: session.ExternalID,
		EventType:         "span.model_request_end",
		Payload:           json.RawMessage(`{"type":"span.model_request_end"}`),
		ProcessedAt:       now,
		CreatedAt:         now,
		UsageIncrement: &SessionUsageIncrement{
			InputTokens:                &inputTokens,
			OutputTokens:               &outputTokens,
			CacheReadInputTokens:       &cacheReadTokens,
			CacheCreation5mInputTokens: &cache5mTokens,
		},
	}
	worker := codeSessionInputStateRow{Status: "active", WorkerStatus: "idle"}
	if _, err := insertSessionHistoryWithStateTx(t.Context(), executor, &session, &primary, &worker, nil, []SessionEvent{endEvent}, nil); err != nil {
		t.Fatalf("insert model end: %v", err)
	}
	if string(session.Usage) != string(executor.addedUsage) {
		t.Fatalf("session.Usage not updated: got %s want %s", session.Usage, executor.addedUsage)
	}
	idleEvent := SessionEvent{
		UUID:              "evt_idle",
		ExternalID:        "sevt_idle",
		OrganizationUUID:  session.OrganizationUUID,
		WorkspaceUUID:     session.WorkspaceUUID,
		SessionUUID:       session.UUID,
		SessionExternalID: session.ExternalID,
		EventType:         "session.status_idle",
		Payload:           json.RawMessage(`{"type":"session.status_idle","stop_reason":{"type":"end_turn"}}`),
		ProcessedAt:       now,
		CreatedAt:         now,
	}
	if _, err := insertSessionHistoryWithStateTx(t.Context(), executor, &session, &primary, &worker, nil, []SessionEvent{idleEvent}, nil); err != nil {
		t.Fatalf("insert idle settlement: %v", err)
	}
	var emitted struct {
		Usage struct {
			InputTokens          int64 `json:"input_tokens"`
			OutputTokens         int64 `json:"output_tokens"`
			CacheReadInputTokens int64 `json:"cache_read_input_tokens"`
			CacheCreation        struct {
				Ephemeral5mInputTokens int64 `json:"ephemeral_5m_input_tokens"`
			} `json:"cache_creation"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(executor.idlePayload, &emitted); err != nil {
		t.Fatalf("decode emitted session.usage: %v (%s)", err, executor.idlePayload)
	}
	if emitted.Usage.InputTokens != 337 || emitted.Usage.OutputTokens != 60 || emitted.Usage.CacheReadInputTokens != 3828 || emitted.Usage.CacheCreation.Ephemeral5mInputTokens != 12 {
		t.Fatalf("emitted session.usage lost tokens: %+v", emitted.Usage)
	}
	var settled struct {
		InputTokens          int64 `json:"input_tokens"`
		OutputTokens         int64 `json:"output_tokens"`
		CacheReadInputTokens int64 `json:"cache_read_input_tokens"`
		CacheCreation        struct {
			Ephemeral5mInputTokens int64 `json:"ephemeral_5m_input_tokens"`
		} `json:"cache_creation"`
	}
	if err := json.Unmarshal(executor.settledRaw, &settled); err != nil {
		t.Fatalf("decode settled usage: %v (%s)", err, executor.settledRaw)
	}
	if settled.InputTokens != 337 || settled.OutputTokens != 60 || settled.CacheReadInputTokens != 3828 || settled.CacheCreation.Ephemeral5mInputTokens != 12 {
		t.Fatalf("settled sessions.usage lost tokens: %+v", settled)
	}
}

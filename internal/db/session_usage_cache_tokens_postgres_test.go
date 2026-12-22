//go:build integration

package db

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
	"uuid"
)

func TestSessionUsageCacheTokensPostgres(t *testing.T) {
	d, _ := newTranscriptArchiveTestDB(t)
	for _, tc := range []struct {
		name           string
		cache          string
		want5m, want1h int64
	}{
		{"非数字", `{"ephemeral_5m_input_tokens":"bad","ephemeral_1h_input_tokens":"bad"}`, 0, 0},
		{"错误类型", `{"ephemeral_5m_input_tokens":true,"ephemeral_1h_input_tokens":{}}`, 0, 0},
		{"负数和小数", `{"ephemeral_5m_input_tokens":-1,"ephemeral_1h_input_tokens":1.5}`, 0, 0},
		{"空值", `{"ephemeral_5m_input_tokens":null,"ephemeral_1h_input_tokens":""}`, 0, 0},
		{"缺字段", `{}`, 0, 0},
		{"整数", `{"ephemeral_5m_input_tokens":7,"ephemeral_1h_input_tokens":11}`, 7, 11},
		{"数字字符串", `{"ephemeral_5m_input_tokens":"13","ephemeral_1h_input_tokens":"17"}`, 13, 17},
		{"单字段异常", `{"ephemeral_5m_input_tokens":"bad","ephemeral_1h_input_tokens":19}`, 0, 19},
	} {
		for _, field := range []string{"model_usage", "usage"} {
			t.Run(tc.name+"/"+field, func(t *testing.T) {
				org, ws, session := uuid.NewV4().String(), uuid.NewV4().String(), uuid.NewV4().String()
				for _, usage := range []string{
					`{"input_tokens":5,"cache_creation_input_tokens":1000}`,
					`{"input_tokens":5,"cache_creation_input_tokens":7,"cache_creation":{"ephemeral_5m_input_tokens":2,"ephemeral_1h_input_tokens":3}}`,
					`{"cache_creation":` + tc.cache + `}`,
				} {
					now := time.Now().UTC()
					payload := []byte(fmt.Sprintf(`{"%s":%s,"billing":{"list_cost":"1"}}`, field, usage))
					_, err := NewSessionEventMapper(d.mapperDB).Insert(t.Context(), sessionEventWriteParams{
						UUID: uuid.NewV4().String(), ExternalID: "event_" + uuid.NewV4().String(), OrganizationUUID: org, WorkspaceUUID: ws,
						SessionUUID: session, SessionExternalID: session, EventType: "span.model_request_end", Payload: payload, CreatedAt: now, ProcessedAt: new(now),
					})
					if err != nil {
						t.Fatal(err)
					}
				}
				totals, err := d.SumSessionUsageTotals(t.Context(), ws, session)
				if err != nil {
					t.Fatal(err)
				}
				if totals.CacheWrite5mTokens != 2+tc.want5m || totals.CacheWrite1hTokens != 3+tc.want1h || totals.CacheCreationInputTokens != 1007+tc.want5m+tc.want1h || totals.InputTokens != 10 || totals.ListCostCents != 3 {
					t.Fatalf("异常缓存字段影响聚合：%+v", totals)
				}
			})
		}
	}
}

func TestSessionCacheWriteIncrementPostgres(t *testing.T) {
	d, database := newTranscriptArchiveTestDB(t)
	scope := transcriptTestScope()
	sid := seedTranscriptArchiveSession(t, database, scope)
	mapper := NewSessionMapper(d.mapperDB)
	legacy := []byte(`{"cache_creation":{"ephemeral_5m_input_tokens":3,"ephemeral_1h_input_tokens":2}}`)
	if _, err := mapper.ReplaceUsage(t.Context(), scope.WorkspaceUUID, "ses_"+sid, legacy); err != nil {
		t.Fatal(err)
	}
	threads := NewSessionThreadMapper(d.mapperDB)
	thread, err := threads.Insert(t.Context(), sessionThreadWriteParams{
		UUID: uuid.NewV4().String(), ExternalID: "primary", OrganizationUUID: scope.OrganizationUUID, WorkspaceUUID: scope.WorkspaceUUID,
		SessionUUID: sid, SessionExternalID: "ses_" + sid, Status: "idle", AgentSnapshot: []byte("{}"), Stats: []byte("{}"), Usage: legacy, CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, increment := range []SessionUsageIncrement{
		{CacheCreationInputTokens: new(int64(1000))},
		{CacheCreationInputTokens: new(int64(7)), CacheCreation5mInputTokens: new(int64(4))},
		{InputTokens: new(int64(9))},
	} {
		if _, err := mapper.AddUsage(t.Context(), scope.WorkspaceUUID, sid, thread.UUID, increment); err != nil {
			t.Fatal(err)
		}
	}
	session, found, err := mapper.FindByExternalIDWithoutActivity(t.Context(), scope.WorkspaceUUID, "ses_"+sid)
	if err != nil || !found {
		t.Fatalf("find session: found=%v err=%v", found, err)
	}
	thread, err = threads.FindPrimary(t.Context(), scope.WorkspaceUUID, "ses_"+sid)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range [][]byte{session.Usage, thread.Usage} {
		var usage struct {
			Writes int64 `json:"cache_creation_input_tokens"`
		}
		if err := json.Unmarshal(raw, &usage); err != nil || usage.Writes != 1012 {
			t.Fatalf("cache writes = %s, error = %v", raw, err)
		}
	}
}

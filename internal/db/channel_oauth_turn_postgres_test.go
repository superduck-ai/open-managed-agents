//go:build integration

package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/superduck-ai/yourbatis"
)

func TestChannelOAuthTurnGuardPostgres(t *testing.T) {
	setup := func(t *testing.T) (*DB, Session, ChannelOAuthTurnGuard, *sql.DB) {
		store, database := newTranscriptArchiveTestDB(t)
		scope := transcriptTestScope()
		sid := seedTranscriptArchiveSession(t, database, scope)
		session, found, err := store.GetSession(t.Context(), scope.WorkspaceUUID, "ses_"+sid)
		if err != nil || !found {
			t.Fatalf("验收会话不存在: %v", err)
		}
		if _, err := store.CreateSessionThreadIfAbsent(t.Context(), SessionThread{
			UUID: uuid.NewV4().String(), ExternalID: "sthr_oauth_guard", OrganizationUUID: session.OrganizationUUID,
			WorkspaceUUID: session.WorkspaceUUID, SessionUUID: session.UUID, SessionExternalID: session.ExternalID,
			AgentSnapshot: session.AgentSnapshot, Status: "idle", Usage: []byte(`{}`), Stats: []byte(`{}`), CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		channelUUID := uuid.NewV4().String()
		const channelID, accountID = "chnl_oauth_guard", "app_fixture"
		if _, err := database.ExecContext(t.Context(), `INSERT INTO channels(uuid,external_id,organization_uuid,workspace_uuid,agent_external_id,name,channel_type,mode,binding_status,app_id,identity_resolution_mode,mounts)
VALUES($1,$2,$3,$4,'agent_fixture','OAuth 续办','feishu','pairing','bound',$5,'pairing','{"personal_oauth_providers":[{"provider":"builtin:feishu","trigger":"pairing"}]}')`, channelUUID, channelID, session.OrganizationUUID, session.WorkspaceUUID, accountID); err != nil {
			t.Fatal(err)
		}
		if err := store.SetChannelSessionBinding(t.Context(), channelID, "chat:room", session.ExternalID, "", 0); err != nil {
			t.Fatal(err)
		}
		eventID := uuid.NewV4().String()
		payload, err := json.Marshal(struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Content string `json:"content"`
		}{"sevt_" + eventID, "user.message", "原始请求"})
		if err != nil {
			t.Fatal(err)
		}
		originEvent := SessionEvent{UUID: eventID, ExternalID: "sevt_" + eventID, OrganizationUUID: session.OrganizationUUID, WorkspaceUUID: session.WorkspaceUUID, SessionUUID: session.UUID, SessionExternalID: session.ExternalID, EventType: "user.message", Payload: payload, CreatedAt: time.Now().UTC()}
		changes, err := store.AppendSessionEvents(t.Context(), session.WorkspaceUUID, session.ExternalID, []SessionEvent{originEvent}, nil)
		if err != nil || !containsUserMessage(changes.Events, originEvent.ExternalID) {
			t.Fatalf("写入原始消息失败: %v", err)
		}
		channelScope := ChannelInputScope{OrganizationUUID: session.OrganizationUUID, WorkspaceUUID: session.WorkspaceUUID, ChannelUUID: channelUUID, ChannelType: "feishu", AccountID: accountID}
		origin, fresh, err := store.ReceiveChannelInput(t.Context(), channelScope, ChannelInput{MessageID: "msg_origin", ScopeKey: "chat:room", Payload: `{"message_id":"msg_origin","user_id":"actor","chat_type":"group","chat_id":"room"}`})
		if err != nil || !fresh {
			t.Fatalf("写入原渠道输入失败: %+v %v %v", origin, fresh, err)
		}
		if _, err := database.ExecContext(t.Context(), `UPDATE channel_inputs SET state='accepted', input_event_id=$1, session_external_id=$2 WHERE uuid=$3`, originEvent.ExternalID, session.ExternalID, origin.UUID); err != nil {
			t.Fatal(err)
		}
		oauthPayload := `{"message_id":"oauth:turn","user_id":"actor","chat_type":"group","chat_id":"room","pairing_id":"oauth:turn","oauth_provider":"builtin:feishu","oauth_turn":{}}`
		if _, fresh, err := store.ReceiveChannelInput(t.Context(), channelScope, ChannelInput{MessageID: "oauth:turn", ScopeKey: "chat:room", Payload: oauthPayload}); err != nil || !fresh {
			t.Fatalf("写入续办输入失败: %v %v", fresh, err)
		}
		guard := ChannelOAuthTurnGuard{ChannelExternalID: channelID, ChannelUUID: channelUUID, ChannelType: "feishu", AccountID: accountID, ScopeKey: "chat:room", Provider: "builtin:feishu", OriginID: origin.UUID, OriginMessageID: origin.MessageID, SessionID: session.ExternalID}
		return store, session, guard, database
	}
	newEvent := func(session Session, eventType string) SessionEvent {
		id := uuid.NewV4().String()
		payload, err := json.Marshal(struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Content string `json:"content"`
		}{"sevt_" + id, eventType, "续办请求"})
		if err != nil {
			t.Fatal(err)
		}
		return SessionEvent{UUID: id, ExternalID: "sevt_" + id, OrganizationUUID: session.OrganizationUUID, WorkspaceUUID: session.WorkspaceUUID, SessionUUID: session.UUID, SessionExternalID: session.ExternalID, EventType: eventType, Payload: payload, CreatedAt: time.Now().UTC()}
	}
	t.Run("更新渠道消息后失效", func(t *testing.T) {
		store, session, guard, _ := setup(t)
		scope := ChannelInputScope{OrganizationUUID: session.OrganizationUUID, WorkspaceUUID: session.WorkspaceUUID, ChannelUUID: guard.ChannelUUID, ChannelType: guard.ChannelType, AccountID: guard.AccountID}
		if _, fresh, err := store.ReceiveChannelInput(t.Context(), scope, ChannelInput{MessageID: "msg_newer", ScopeKey: guard.ScopeKey, Payload: `{"message_id":"msg_newer","user_id":"actor","chat_type":"group","chat_id":"room"}`}); err != nil || !fresh {
			t.Fatalf("写入后续渠道消息失败: %v %v", fresh, err)
		}
		if _, err := store.AppendSessionUserEvents(t.Context(), session.WorkspaceUUID, session.ExternalID, []SessionEvent{newEvent(session, "user.message")}, nil, nil, &guard, nil); !errors.Is(err, ErrChannelOAuthTurnStale) {
			t.Fatalf("更新渠道消息后仍提交旧续办: %v", err)
		}
	})
	for _, eventType := range []string{"user.message", "user.interrupt"} {
		t.Run("会话 API "+eventType+" 后失效", func(t *testing.T) {
			store, session, guard, _ := setup(t)
			if _, err := store.AppendSessionEvents(t.Context(), session.WorkspaceUUID, session.ExternalID, []SessionEvent{newEvent(session, eventType)}, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := store.AppendSessionUserEvents(t.Context(), session.WorkspaceUUID, session.ExternalID, []SessionEvent{newEvent(session, "user.message")}, nil, nil, &guard, nil); !errors.Is(err, ErrChannelOAuthTurnStale) {
				t.Fatalf("会话出现 %s 后仍提交旧续办: %v", eventType, err)
			}
		})
	}
	t.Run("渠道停用后失效", func(t *testing.T) {
		store, session, guard, _ := setup(t)
		storeRecord, err := store.GetChannelRecordByID(t.Context(), session.OrganizationUUID, session.WorkspaceUUID, guard.ChannelExternalID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpdateChannelRecord(t.Context(), ChannelRecordUpdate{WorkspaceUUID: session.WorkspaceUUID, ExternalID: guard.ChannelExternalID, Enabled: false, BindingStatus: storeRecord.BindingStatus, AppID: storeRecord.AppID, Name: storeRecord.Name, IncludeThinking: storeRecord.IncludeThinking, IncludeToolCalls: storeRecord.IncludeToolCalls, ReplyInThread: storeRecord.ReplyInThread, DirectInThread: storeRecord.DirectInThread, Mounts: storeRecord.Mounts, ExecutionMode: storeRecord.ExecutionMode, IdentityUUID: storeRecord.IdentityUUID}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.AppendSessionUserEvents(t.Context(), session.WorkspaceUUID, session.ExternalID, []SessionEvent{newEvent(session, "user.message")}, nil, nil, &guard, nil); !errors.Is(err, ErrChannelOAuthTurnStale) {
			t.Fatalf("渠道停用后仍提交旧续办: %v", err)
		}
	})
	t.Run("通过校验后同一作用域输入等待事务结束", func(t *testing.T) {
		store, session, guard, database := setup(t)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		received := make(chan error, 1)
		scope := ChannelInputScope{OrganizationUUID: session.OrganizationUUID, WorkspaceUUID: session.WorkspaceUUID, ChannelUUID: guard.ChannelUUID, ChannelType: guard.ChannelType, AccountID: guard.AccountID}
		incoming := ChannelInput{MessageID: "concurrent", ScopeKey: guard.ScopeKey, Payload: `{"message_id":"concurrent"}`}
		err := store.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
			if err := validateChannelOAuthTurnTx(ctx, executor, session, guard); err != nil {
				return err
			}
			other := ChannelInput{MessageID: "other", ScopeKey: "chat:other", Payload: `{"message_id":"other"}`}
			if _, fresh, err := store.ReceiveChannelInput(ctx, scope, other); err != nil || !fresh {
				return errors.New("无关作用域被阻塞")
			}
			go func() {
				_, fresh, err := store.ReceiveChannelInput(ctx, scope, incoming)
				if err == nil && !fresh {
					err = errors.New("新消息未入队")
				}
				received <- err
			}()
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case err := <-received:
					return errors.Join(errors.New("同一作用域的新消息越过了续办事务"), err)
				case <-tick.C:
					var waiting bool
					err := database.QueryRowContext(ctx, `SELECT EXISTS(
						SELECT 1 FROM pg_locks WHERE locktype='advisory' AND NOT granted AND objsubid=1
						AND (classid::bigint << 32 | objid::bigint) = hashtextextended($1, 0)
					)`, scope.lockKey(guard.ScopeKey)).Scan(&waiting)
					if err != nil || waiting {
						return err
					}
				}
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := <-received; err != nil {
			t.Fatalf("提交后新消息未能入队: %v", err)
		}
	})
	t.Run("有效来源", func(t *testing.T) {
		store, session, guard, _ := setup(t)
		event := newEvent(session, "user.message")
		changes, err := store.AppendSessionUserEvents(t.Context(), session.WorkspaceUUID, session.ExternalID, []SessionEvent{event}, nil, nil, &guard, nil)
		if err != nil || !containsUserMessage(changes.Events, event.ExternalID) {
			t.Fatalf("有效 OAuth 续办未提交: %v", err)
		}
	})
}

func containsUserMessage(events []SessionEvent, id string) bool {
	for _, event := range events {
		if event.EventType == "user.message" && event.ExternalID == id {
			return true
		}
	}
	return false
}

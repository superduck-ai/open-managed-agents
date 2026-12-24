//go:build integration

package db

import (
	"encoding/json/v2"
	"errors"
	"testing"
	"time"
	"uuid"
)

func TestChannelOAuthTurnGuardPostgres(t *testing.T) {
	setup := func(t *testing.T) (*DB, Session, ChannelOAuthTurnGuard) {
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
		if err != nil || len(changes.Events) != 1 {
			t.Fatalf("写入原始消息失败: %+v %v", changes, err)
		}
		channelScope := ChannelInputScope{OrganizationUUID: session.OrganizationUUID, WorkspaceUUID: session.WorkspaceUUID, ChannelUUID: channelUUID, ChannelType: "feishu", AccountID: accountID}
		origin, fresh, err := store.ReceiveChannelInput(t.Context(), channelScope, ChannelInput{MessageID: "msg_origin", ScopeKey: "chat:room", Payload: `{"message_id":"msg_origin","user_id":"actor","chat_type":"group","chat_id":"room"}`})
		if err != nil || !fresh {
			t.Fatalf("写入原渠道输入失败: %+v %v %v", origin, fresh, err)
		}
		if _, err := database.ExecContext(t.Context(), `UPDATE channel_inputs SET state='accepted', input_event_id=$1 WHERE uuid=$2`, originEvent.ExternalID, origin.UUID); err != nil {
			t.Fatal(err)
		}
		oauthPayload := `{"message_id":"oauth:turn","user_id":"actor","chat_type":"group","chat_id":"room","pairing_id":"oauth:turn","pairing_oauth_provider":"builtin:feishu","oauth_turn":{}}`
		if _, fresh, err := store.ReceiveChannelInput(t.Context(), channelScope, ChannelInput{MessageID: "oauth:turn", ScopeKey: "chat:room", Payload: oauthPayload}); err != nil || !fresh {
			t.Fatalf("写入续办输入失败: %v %v", fresh, err)
		}
		guard := ChannelOAuthTurnGuard{ChannelExternalID: channelID, ChannelUUID: channelUUID, ChannelType: "feishu", AccountID: accountID, ScopeKey: "chat:room", Provider: "builtin:feishu", OriginID: origin.UUID, OriginMessageID: origin.MessageID, SessionID: session.ExternalID}
		return store, session, guard
	}
	newEvent := func(session Session) SessionEvent {
		id := uuid.NewV4().String()
		payload, err := json.Marshal(struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Content string `json:"content"`
		}{"sevt_" + id, "user.message", "续办请求"})
		if err != nil {
			t.Fatal(err)
		}
		return SessionEvent{UUID: id, ExternalID: "sevt_" + id, OrganizationUUID: session.OrganizationUUID, WorkspaceUUID: session.WorkspaceUUID, SessionUUID: session.UUID, SessionExternalID: session.ExternalID, EventType: "user.message", Payload: payload, CreatedAt: time.Now().UTC()}
	}
	t.Run("有效来源", func(t *testing.T) {
		store, session, guard := setup(t)
		changes, err := store.AppendSessionUserEvents(t.Context(), session.WorkspaceUUID, session.ExternalID, []SessionEvent{newEvent(session)}, nil, nil, &guard, nil)
		if err != nil || len(changes.Events) != 1 {
			t.Fatalf("有效 OAuth 续办未提交: %+v %v", changes, err)
		}
	})
	t.Run("更新渠道消息后失效", func(t *testing.T) {
		store, session, guard := setup(t)
		scope := ChannelInputScope{OrganizationUUID: session.OrganizationUUID, WorkspaceUUID: session.WorkspaceUUID, ChannelUUID: guard.ChannelUUID, ChannelType: guard.ChannelType, AccountID: guard.AccountID}
		if _, fresh, err := store.ReceiveChannelInput(t.Context(), scope, ChannelInput{MessageID: "msg_newer", ScopeKey: guard.ScopeKey, Payload: `{"message_id":"msg_newer","user_id":"actor","chat_type":"group","chat_id":"room"}`}); err != nil || !fresh {
			t.Fatalf("写入后续渠道消息失败: %v %v", fresh, err)
		}
		if _, err := store.AppendSessionUserEvents(t.Context(), session.WorkspaceUUID, session.ExternalID, []SessionEvent{newEvent(session)}, nil, nil, &guard, nil); !errors.Is(err, ErrChannelOAuthTurnStale) {
			t.Fatalf("更新渠道消息后仍提交旧续办: %v", err)
		}
	})
	t.Run("会话 API 新消息后失效", func(t *testing.T) {
		store, session, guard := setup(t)
		if _, err := store.AppendSessionEvents(t.Context(), session.WorkspaceUUID, session.ExternalID, []SessionEvent{newEvent(session)}, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := store.AppendSessionUserEvents(t.Context(), session.WorkspaceUUID, session.ExternalID, []SessionEvent{newEvent(session)}, nil, nil, &guard, nil); !errors.Is(err, ErrChannelOAuthTurnStale) {
			t.Fatalf("会话出现新输入后仍提交旧续办: %v", err)
		}
	})
	t.Run("渠道停用后失效", func(t *testing.T) {
		store, session, guard := setup(t)
		storeRecord, err := store.GetChannelRecordByID(t.Context(), session.OrganizationUUID, session.WorkspaceUUID, guard.ChannelExternalID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpdateChannelRecord(t.Context(), ChannelRecordUpdate{WorkspaceUUID: session.WorkspaceUUID, ExternalID: guard.ChannelExternalID, Enabled: false, BindingStatus: storeRecord.BindingStatus, AppID: storeRecord.AppID, Name: storeRecord.Name, IncludeThinking: storeRecord.IncludeThinking, IncludeToolCalls: storeRecord.IncludeToolCalls, ReplyInThread: storeRecord.ReplyInThread, DirectInThread: storeRecord.DirectInThread, Mounts: storeRecord.Mounts, ExecutionMode: storeRecord.ExecutionMode, IdentityUUID: storeRecord.IdentityUUID}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.AppendSessionUserEvents(t.Context(), session.WorkspaceUUID, session.ExternalID, []SessionEvent{newEvent(session)}, nil, nil, &guard, nil); !errors.Is(err, ErrChannelOAuthTurnStale) {
			t.Fatalf("渠道停用后仍提交旧续办: %v", err)
		}
	})
}

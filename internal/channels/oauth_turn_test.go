package channels

import (
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"strings"
	"testing"
)

func TestOAuthTurnPreservesOrigin(t *testing.T) {
	meta := toolOAuthMetadata{ChatType: "group", ActorID: "alice", ScopeKey: "chat:room:actor:alice"}
	src := db.ChannelInput{MessageID: "msg", UUID: "origin", ScopeKey: meta.ScopeKey, SessionExternalID: "session", Payload: `{"message_id":"msg","user_id":"alice","chat_type":"group","chat_id":"room","root_id":"topic","content":"do not replay"}`}
	req := codesessions.OAuthRequest{Provider: "builtin:feishu", InvocationID: "first"}
	wrong := meta
	wrong.ActorID = "bob"
	if _, err := newOAuthTurn(src, wrong, req); err == nil {
		t.Fatal("cross-user resume")
	}
	wrong = meta
	wrong.ScopeKey = "chat:elsewhere"
	if _, err := newOAuthTurn(src, wrong, req); err == nil {
		t.Fatal("cross-chat resume")
	}
	msg, err := newOAuthTurn(src, meta, req)
	if err != nil || msg.OAuthTurn.SessionID != "session" || msg.RootID != "topic" || msg.ChatID != "room" || msg.OAuthTurn.ReplyTo != "msg" || msg.UserID != "alice" || strings.Contains(msg.Content, "do not replay") {
		t.Fatalf("%+v %v", msg, err)
	}
	req.InvocationID = "second"
	retry, err := newOAuthTurn(src, meta, req)
	if err != nil || retry.MessageID != msg.MessageID {
		t.Fatal("same turn should not enqueue a second card")
	}
}

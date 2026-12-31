package sessions

import (
	"encoding/json"
	"testing"
)

func TestParseChannelOAuthTurnGuard(t *testing.T) {
	raw := `{"channel_external_id":"chnl","channel_uuid":"uuid","channel_type":"feishu","account_id":"app","scope_key":"chat:room","provider":"builtin:feishu","origin_id":"origin","origin_message_id":"message","session_id":"sesn"}`
	inputs := []json.RawMessage{json.RawMessage(`{"type":"user.message"}`)}
	guard, err := parseChannelOAuthTurnGuard(raw, inputs)
	if err != nil || guard == nil || guard.OriginID != "origin" || guard.Provider != "builtin:feishu" {
		t.Fatalf("有效守卫头解析失败: %+v %v", guard, err)
	}
	if guard, err := parseChannelOAuthTurnGuard("", inputs); err != nil || guard != nil {
		t.Fatalf("普通消息不应要求守卫头: %+v %v", guard, err)
	}
	for _, tc := range []struct {
		name   string
		raw    string
		inputs []json.RawMessage
	}{
		{"损坏头", `{`, inputs},
		{"多事件", raw, append(inputs, json.RawMessage(`{"type":"user.message"}`))},
		{"非用户消息", raw, []json.RawMessage{json.RawMessage(`{"type":"user.interrupt"}`)}},
		{"超长头", string(make([]byte, 4097)), inputs},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseChannelOAuthTurnGuard(tc.raw, tc.inputs); err == nil {
				t.Fatal("非法守卫头应被拒绝")
			}
		})
	}
}

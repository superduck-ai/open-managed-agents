package feishu

import (
	"cmp"
	"encoding/json/v2"
	"net/url"

	"github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
)

func oauthElements(origin string, value contracts.ActionValue, inputJSON string, stop map[string]any) []map[string]any {
	var input struct {
		Reason        string `json:"reason"`
		Provider      string `json:"provider"`
		ProviderName  string `json:"provider_name"`
		MCPServerName string `json:"mcp_server_name"`
		TargetHost    string `json:"target_host"`
	}
	var fallback string
	if err := json.Unmarshal([]byte(inputJSON), &input); err != nil || origin == "" {
		fallback = "需要连接目标服务，请在 OMA 中完成授权。"
	} else if value.ChatType != "p2p" {
		fallback = "个人服务授权请在私聊中完成。"
	}
	if fallback != "" {
		elements := []map[string]any{{"tag": "markdown", "content": fallback}}
		if stop != nil {
			elements = append(elements, stop)
		}
		return elements
	}
	target := origin + "/oauth/channels/" + url.PathEscape(value.ChannelID) + "/sessions/" + url.PathEscape(value.SessionID) + "/requests/" + url.PathEscape(value.ToolUseID)
	pairing := value.Kind == "pairing_oauth"
	if pairing {
		target = origin + "/oauth/channels/" + url.PathEscape(value.ChannelID) + "/pairing/" + url.PathEscape(value.SourceID) + "?provider=" + url.QueryEscape(input.Provider)
	}
	linkOnly := pairing || value.Kind == "group_oauth"
	value.Kind = "cancel_oauth"
	name := cmp.Or(input.ProviderName, input.MCPServerName, input.Provider, input.TargetHost)
	body, label := "连接 "+name+"，授权后继续当前操作。", "前往授权"
	if input.Reason == contracts.OAuthReauthorizationRequired {
		body = "你的 " + name + " 授权已过期或失效，请重新授权。授权成功后将自动继续处理刚才的消息，无需重新发送。"
		label = "重新授权"
	}
	buttons := []map[string]any{
		{"tag": "button", "type": "primary", "text": map[string]any{"tag": "plain_text", "content": label}, "behaviors": []any{map[string]any{"type": "open_url", "default_url": target}}},
		{"tag": "button", "text": map[string]any{"tag": "plain_text", "content": "取消"}, "value": value},
	}
	if linkOnly {
		buttons = buttons[:1]
	}
	if stop != nil {
		buttons = append(buttons, stop)
	}
	columns := make([]map[string]any, 0, len(buttons))
	for _, action := range buttons {
		columns = append(columns, map[string]any{"tag": "column", "width": "auto", "elements": []map[string]any{action}})
	}
	return []map[string]any{
		{"tag": "markdown", "content": body},
		{"tag": "column_set", "flex_mode": "none", "horizontal_spacing": "8px", "columns": columns},
	}
}

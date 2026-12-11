package feishu

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"strings"
	"time"

	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
)

const messageContextLimit = 64 << 10

func (f *Adapter) MessageContext(ctx context.Context, msg *contracts.Message) string {
	var parts []string
	if msg.RawContentType == "interactive" {
		const label = "飞书交互卡片"
		if msg.CardContent != "" {
			parts = append(parts, label+"：\n"+truncateMessageContext(msg.CardContent))
		} else {
			parts = append(parts, f.readMessageContext(ctx, msg.ChatID, msg.MessageID, label))
		}
	}
	if msg.QuoteID != "" {
		parts = append(parts, f.readMessageContext(ctx, msg.ChatID, msg.QuoteID, "飞书引用原文"))
	}
	return strings.Join(parts, "\n\n")
}

func (f *Adapter) readMessageContext(ctx context.Context, chatID, messageID, label string) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	items, err := f.fetchMessageItems(ctx, messageID)
	if err != nil {
		return label + "：暂时无法读取。"
	}
	for _, item := range items {
		if item == nil || larkcore.StringValue(item.MessageId) != messageID {
			continue
		}
		if larkcore.StringValue(item.ChatId) != chatID || larkcore.BoolValue(item.Deleted) {
			break
		}
		body, err := f.referenceBody(ctx, item, items)
		if err != nil || body == "" {
			break
		}
		return label + "：\n" + truncateMessageContext(body)
	}
	return label + "：原消息不可读。"
}

func truncateMessageContext(body string) string {
	if len(body) <= messageContextLimit {
		return body
	}
	return strings.ToValidUTF8(body[:messageContextLimit], "") + "\n[其余内容已省略]"
}

func (f *Adapter) referenceBody(ctx context.Context, item *larkim.Message, items []*larkim.Message) (string, error) {
	kind := larkcore.StringValue(item.MsgType)
	switch {
	case kind == "merge_forward":
		return formatMergeForwardTree(ctx, larkcore.StringValue(item.MessageId), items, f.fetchMessageItems)
	case kind == "interactive" && item.Body != nil:
		return formatInteractiveCardContent(larkcore.StringValue(item.Body.Content)), nil
	default:
		return formatMergeForwardChildBody(kind, item), nil
	}
}

func cardUserText(raw string) string {
	var card struct {
		UserDSL string `json:"user_dsl"`
	}
	if json.Unmarshal([]byte(raw), &card) != nil || jsontext.Value(card.UserDSL).Kind() != '{' {
		return ""
	}
	return formatInteractiveCardContent(card.UserDSL)
}

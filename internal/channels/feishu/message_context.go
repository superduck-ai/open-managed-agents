package feishu

import (
	"context"
	"strings"
	"time"

	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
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
		kind := larkcore.StringValue(item.MsgType)
		var body string
		if kind == "merge_forward" {
			body, err = formatMergeForwardTree(ctx, messageID, items, f.fetchMessageItems)
		} else {
			body = formatMessageBody(kind, item)
		}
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

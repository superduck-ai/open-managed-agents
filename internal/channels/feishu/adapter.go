package feishu

import (
	"cmp"
	"context"
	"errors"
	"strings"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/larksuite/oapi-sdk-go/v3/channel"
	"github.com/larksuite/oapi-sdk-go/v3/channel/normalize"
	"github.com/larksuite/oapi-sdk-go/v3/channel/safety"
	channeltypes "github.com/larksuite/oapi-sdk-go/v3/channel/types"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkevent "github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkapplication "github.com/larksuite/oapi-sdk-go/v3/service/application/v6"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
	"github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
)

type Adapter struct {
	Config   Config
	Client   *lark.Client
	Channel  channeltypes.Channel
	Incoming *InputPipelines
}

func (f *Adapter) Start(ctx context.Context) error { return f.Channel.Start(ctx) }
func (f *Adapter) Close(ctx context.Context) error {
	f.Incoming.Dispose()
	return f.Channel.Stop(ctx)
}

func Message(msg *channeltypes.NormalizedMessage) *contracts.Message {
	if msg == nil {
		return nil
	}
	resources := make([]contracts.Attachment, len(msg.Resources))
	for i, r := range msg.Resources {
		resources[i] = contracts.Attachment{Type: r.Type, FileKey: r.FileKey, FileName: r.FileName}
	}
	rootID, threadID, quoteID := messageReplyIDs(msg.RawEvent)
	if threadID != "" && quoteID == rootID {
		quoteID = ""
	}
	if msg.ChatType != "p2p" && threadID == "" {
		threadID = rootID
	}
	return &contracts.Message{MessageID: msg.MessageID, MessageIDs: []string{msg.MessageID}, ChatID: msg.ChatID, ChatType: msg.ChatType, UserID: msg.UserID, Content: strings.TrimSpace(msg.Content), RawContentType: msg.RawContentType, QuoteID: quoteID, RootID: rootID, ThreadID: threadID, Resources: resources}
}

func messageReplyIDs(event any) (rootID, threadID, quoteID string) {
	switch raw := event.(type) {
	case *larkim.P2MessageReceiveV1:
		if raw != nil && raw.Event != nil && raw.Event.Message != nil {
			msg := raw.Event.Message
			return larkcore.StringValue(msg.RootId), larkcore.StringValue(msg.ThreadId), larkcore.StringValue(msg.ParentId)
		}
	case map[string]any:
		rootID, _ = raw["root_id"].(string)
		threadID, _ = raw["thread_id"].(string)
		quoteID, _ = raw["parent_id"].(string)
	}
	return rootID, threadID, quoteID
}

func newWSClient(appID, secret string) *larkws.Client {
	return larkws.NewClient(appID, secret, larkws.WithEventHandler(larkevent.NewEventDispatcher("", "")))
}

func New(config Config) (contracts.Adapter, error) {
	if config.AppID == "" || config.Secret == "" {
		return nil, errors.New("飞书应用凭据不完整")
	}
	client := lark.NewClient(config.AppID, config.Secret)
	wsClient := newWSClient(config.AppID, config.Secret)
	requireMention := true
	respondToMentionAll := false
	safetyConfig := channeltypes.DefaultChannelConfig().Safety
	safetyConfig.Batch.MaxMessages = 1
	bot := channel.NewChannel(client, wsClient, channeltypes.WithPolicyConfig(channeltypes.PolicyConfig{
		RequireMention:      &requireMention,
		RespondToMentionAll: &respondToMentionAll,
		DMMode:              "open",
	}), channeltypes.WithSafetyConfig(safetyConfig))
	adapter := &Adapter{Config: config, Client: client, Channel: bot, Incoming: NewInputPipelines(channeltypes.DefaultBatchConfig())}
	bot.OnReady(func() { config.Online(true) })
	bot.OnReconnecting(func() { config.Online(false) })
	bot.OnReconnected(func() { config.Online(true) })
	bot.OnDisconnected(func() { config.Online(false) })
	wsClient.EventHandler().OnP2MessageReceiveV1(adapter.ReceiveEvent)
	wsClient.EventHandler().OnP2BotMenuV6(adapter.receiveMenuEvent)
	bot.OnCardAction(func(ctx context.Context, event *channeltypes.CardActionEvent) error {
		return config.Action(ctx, NormalizeAction(event))
	})
	return adapter, nil
}

func (f *Adapter) receiveMenuEvent(ctx context.Context, event *larkapplication.P2BotMenuV6) error {
	if event.EventV2Base == nil {
		return nil
	}
	header := event.EventV2Base.Header
	if header == nil || header.AppID != f.Config.AppID || header.EventID == "" {
		return nil
	}
	menu := event.Event
	if menu == nil || menu.EventKey == nil || *menu.EventKey != newSessionEventKey || menu.Operator == nil || menu.Operator.OperatorId == nil {
		return nil
	}
	openID := menu.Operator.OperatorId.OpenId
	if openID == nil || *openID == "" {
		return nil
	}
	return f.Config.NewSession(ctx, header.EventID, *openID)
}

func NormalizeMessage(msg *channeltypes.NormalizedMessage) (*contracts.Message, error) {
	if msg == nil {
		return nil, nil
	}
	normalized := *msg
	msg = &normalized
	if msg.RawContentType == "post" {
		if raw, ok := msg.RawEvent.(*larkim.P2MessageReceiveV1); ok && raw.Event != nil && raw.Event.Message != nil && raw.Event.Message.Content != nil {
			content, resources, err := parsePostContent(*raw.Event.Message.Content, msg.Content, msg.Resources)
			if err != nil {
				return nil, err
			}
			msg.Content, msg.Resources = content, resources
		}
	}
	for _, mention := range msg.Mentions {
		if mention.IsBot && mention.Key != "" {
			msg.Content = strings.ReplaceAll(msg.Content, mention.Key, "")
		}
	}
	message := Message(msg)
	if raw, ok := msg.RawEvent.(*larkim.P2MessageReceiveV1); ok && raw != nil && raw.Event != nil && raw.Event.Sender != nil && raw.Event.Sender.SenderId != nil {
		message.UnionID = strings.TrimSpace(larkcore.StringValue(raw.Event.Sender.SenderId.UnionId))
	}
	if msg.RawContentType == "interactive" {
		if raw, ok := msg.RawEvent.(*larkim.P2MessageReceiveV1); ok && raw.Event != nil && raw.Event.Message != nil {
			message.CardContent = formatInteractiveCardContent(larkcore.StringValue(raw.Event.Message.Content), true)
		}
	}
	return message, nil
}

func (f *Adapter) QueueInput(ctx context.Context, msg *contracts.Message) error {
	scopeKey := msg.Input.ScopeKey
	batchKey := scopeKey + "\x00" + msg.UserID
	busy := f.Config.Busy(scopeKey)
	if !busy || len(msg.Resources) > 0 || msg.QuoteID != "" || msg.RawContentType == "interactive" || msg.RawContentType == "merge_forward" || strings.HasPrefix(msg.Content, "/") {
		return f.Incoming.scope(batchKey).Run(f.Config.Context(), func() error {
			return f.Config.Prepare(ctx, msg, scopeKey)
		})
	}
	normalized := &channeltypes.NormalizedMessage{
		MessageID: msg.MessageID, ChatID: msg.ChatID, ChatType: msg.ChatType, UserID: msg.UserID,
		Content: msg.Content, RawContentType: msg.RawContentType,
		RawEvent: *msg,
	}
	f.Incoming.scope(batchKey).Push(f.Config.Context(), normalized, func(ctx context.Context, batch *channeltypes.BatchedDispatch) error {
		message, ok := batch.Message.RawEvent.(contracts.Message)
		if !ok {
			return errors.New("飞书合批缺少原消息")
		}
		message.Content = batch.Message.Content
		message.MessageIDs = batch.SourceIDs
		message.UnionID = cmp.Or(message.UnionID, msg.UnionID)
		return f.Config.Prepare(ctx, &message, scopeKey)
	})
	return nil
}

func (f *Adapter) ReceiveEvent(ctx context.Context, event *larkim.P2MessageReceiveV1) error {
	msg := normalize.ParseMessage(event)
	if msg == nil {
		return nil
	}
	identity := f.Channel.GetBotIdentity(ctx)
	if identity != nil {
		if msg.UserID == identity.OpenID {
			return nil
		}
		for i := range msg.Mentions {
			mention := &msg.Mentions[i]
			if mention.OpenID == identity.OpenID || mention.UserID == identity.OpenID || identity.UserID != "" && mention.UserID == identity.UserID {
				msg.MentionedBot = true
				mention.IsBot = true
			}
		}
	}
	policy := f.Channel.GetPolicy()
	if safety.IsStale(msg.CreateTimeMs, channeltypes.DefaultStaleWindow) || !safety.NewPolicyGate(&policy, identity).Evaluate(msg).Allowed {
		return nil
	}
	message, err := NormalizeMessage(msg)
	if err != nil {
		return err
	}
	if message != nil && message.RawContentType == "merge_forward" && f.Client != nil {
		if err := f.expandMergeForward(ctx, message); err != nil {
			return err
		}
	}
	return f.Config.Receive(ctx, message)
}

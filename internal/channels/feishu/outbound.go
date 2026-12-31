package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	channeltypes "github.com/larksuite/oapi-sdk-go/v3/channel/types"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
)

type ReplyStream struct {
	Client             *lark.Client
	messageID          string
	rejectedCard       string
	cardID             string
	sequence           int
	streaming          bool
	streamingStartedAt time.Time
	lastLayoutKey      string
	lastStreamText     string
}

func (s *ReplyStream) Update(ctx context.Context, reply contracts.Reply) error {
	if s.cardID != "" {
		return s.updateCardKit(ctx, reply)
	}
	content, custom := RenderWithMeta(reply)
	fallback := custom && content == s.rejectedCard
	if fallback {
		content = RenderFallback(reply)
	} else {
		s.rejectedCard = ""
	}
	response, err := s.patch(ctx, content)
	if err != nil {
		return err
	}
	if !response.Success() {
		if custom && !fallback && (response.Code == 230099 || response.Code == 230025) {
			s.rejectedCard = content
			return fmt.Errorf("飞书更新卡片失败: %d %s", response.Code, response.Msg)
		}
		if isPermanentPatchError(response.Code) {
			return fmt.Errorf("%w: 飞书更新卡片失败: %d %s", contracts.ErrReplyUpdatePermanent, response.Code, response.Msg)
		}
		return fmt.Errorf("飞书更新卡片失败: %d %s", response.Code, response.Msg)
	}
	s.rejectedCard = ""
	return nil
}

func (s *ReplyStream) patch(ctx context.Context, content string) (*larkim.PatchMessageResp, error) {
	request := larkim.NewPatchMessageReqBuilder().MessageId(s.messageID).Body(larkim.NewPatchMessageReqBodyBuilder().Content(content).Build()).Build()
	return s.Client.Im.V1.Message.Patch(ctx, request)
}

func isPermanentPatchError(code int) bool {
	switch code {
	case 230002, 230011, 230025, 230099, 200730:
		return true
	default:
		return false
	}
}

func (s *ReplyStream) Receipt() string { return s.messageID }
func (w *Adapter) ResumeReply(receipt string) contracts.ReplyStream {
	return &ReplyStream{Client: w.Client, messageID: receipt}
}

func (w *Adapter) ResumeReplyWithState(receipt string, state contracts.ReplyStreamState) contracts.ReplyStream {
	stream := &ReplyStream{Client: w.Client, messageID: receipt}
	if state.CardID != "" {
		stream.cardID = state.CardID
		stream.sequence = state.Sequence + cardKitSequenceJump
	}
	return stream
}

func (s *ReplyStream) Close(context.Context) error { return nil }

func (w *Adapter) SendFinalReply(ctx context.Context, msg *contracts.Message, reply contracts.Reply) (string, error) {
	if w.Client == nil {
		return "", errors.New("飞书客户端未初始化")
	}
	return w.sendInteractiveCard(ctx, msg, RenderFinalReply(reply), reply.DeliveryKey, "最终回复")
}

func (w *Adapter) sendInteractiveCard(ctx context.Context, msg *contracts.Message, content, deliveryKey, label string) (string, error) {
	if target := w.threadReplyTarget(msg); target != "" {
		return w.replyMessage(ctx, target, "interactive", content, deliveryKey)
	}
	idType, recipient := "chat_id", msg.ChatID
	if msg.ChatType == "p2p" && msg.ChatID == "" {
		idType, recipient = "open_id", msg.UserID
	}
	body := larkim.NewCreateMessageReqBodyBuilder().ReceiveId(recipient).MsgType("interactive").Content(content)
	if deliveryKey != "" {
		body.Uuid(deliveryKey)
	}
	sent, err := w.Client.Im.V1.Message.Create(ctx, larkim.NewCreateMessageReqBuilder().ReceiveIdType(idType).Body(body.Build()).Build())
	if err != nil {
		return "", err
	}
	if !sent.Success() {
		return "", fmt.Errorf("飞书发送%s失败: %d %s", label, sent.Code, sent.Msg)
	}
	if sent.Data == nil || sent.Data.MessageId == nil {
		return "", fmt.Errorf("飞书%s缺少 message_id", label)
	}
	return *sent.Data.MessageId, nil
}

func (w *Adapter) OpenReply(ctx context.Context, msg *contracts.Message, initial ...contracts.Reply) (contracts.ReplyStream, error) {
	initialReply := contracts.Reply{Thinking: w.Config.IncludeThinking}
	var deliveryKey string
	if len(initial) > 0 {
		initialReply = initial[0]
		deliveryKey = initial[0].DeliveryKey
	}
	var cardID, cardContent string
	var initialRendered renderedCard
	if len(initial) == 0 && w.Client != nil {
		initialRendered = buildCard(initialReply, true, "")
		createdID, fallback, err := w.createCardEntity(ctx, initialRendered.json)
		if err != nil {
			return nil, err
		}
		if !fallback && createdID != "" {
			cardID = createdID
			cardContent = cardRefContent(createdID)
		}
	}
	if cardContent == "" {
		cardContent = Render(initialReply)
	}
	var messageID string
	var err error
	if w.threadReplyTarget(msg) != "" || deliveryKey != "" || cardID != "" {
		messageID, err = w.sendInteractiveCard(ctx, msg, cardContent, deliveryKey, "卡片")
	} else {
		var sent *channeltypes.SendResult
		sent, err = w.Channel.Send(ctx, &channeltypes.SendInput{ChatID: msg.ChatID, Card: cardContent})
		if err == nil {
			messageID = sent.MessageID
		}
	}
	if err != nil {
		return nil, err
	}
	stream := &ReplyStream{Client: w.Client, messageID: messageID}
	if cardID != "" {
		stream.cardID = cardID
		stream.streaming = true
		stream.streamingStartedAt = time.Now()
		stream.lastLayoutKey = initialRendered.layoutKey
		stream.lastStreamText = initialRendered.streamText
	}
	return stream, nil
}

func (w *Adapter) threadReplyTarget(msg *contracts.Message) string {
	if msg.ChatType == "group" && w.Config.ReplyInThread {
		if msg.ThreadReplyTo != "" {
			return msg.ThreadReplyTo
		}
		if msg.OAuthTurn != nil {
			return msg.OAuthTurn.ReplyTo
		}
		return msg.MessageID
	}
	return msg.ThreadReplyTo
}

func (w *Adapter) replyMessage(ctx context.Context, messageID, msgType, content, deliveryKey string) (string, error) {
	body := larkim.NewReplyMessageReqBodyBuilder().MsgType(msgType).Content(content).ReplyInThread(true)
	if deliveryKey != "" {
		body.Uuid(deliveryKey)
	}
	request := larkim.NewReplyMessageReqBuilder().
		MessageId(messageID).
		Body(body.Build()).
		Build()
	response, err := w.Client.Im.V1.Message.Reply(ctx, request)
	if err != nil {
		return "", err
	}
	if !response.Success() {
		return "", fmt.Errorf("飞书回复消息失败: %d %s", response.Code, response.Msg)
	}
	if response.Data == nil || response.Data.MessageId == nil {
		return "", errors.New("飞书回复消息缺少 message_id")
	}
	return *response.Data.MessageId, nil
}

func (w *Adapter) ReplyText(ctx context.Context, msg *contracts.Message, text string) error {
	if target := w.threadReplyTarget(msg); target != "" {
		content, err := json.Marshal(map[string]string{"text": text})
		if err != nil {
			return err
		}
		_, err = w.replyMessage(ctx, target, "text", string(content), "")
		return err
	}
	_, err := w.Channel.Send(ctx, &channeltypes.SendInput{ChatID: msg.ChatID, UserID: msg.UserID, Text: text})
	return err
}

package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	larkcardkit "github.com/larksuite/oapi-sdk-go/v3/service/cardkit/v1"
	"github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
)

const (
	cardKitStreamingTTL   = 8*time.Minute + 30*time.Second
	cardKitSequenceJump   = 100
	cardKitErrClosed      = 300309
	cardKitErrSequence    = 300317
	cardKitErrNotFound    = 200740
	cardKitErrPermission1 = 99991672
	cardKitErrPermission2 = 99991663
	cardKitErrPermission3 = 99991679
)

func (w *Adapter) createCardEntity(ctx context.Context, cardJSON string) (string, bool, error) {
	if w.Client == nil {
		return "", true, nil
	}
	req := larkcardkit.NewCreateCardReqBuilder().
		Body(larkcardkit.NewCreateCardReqBodyBuilder().
			Type("card_json").
			Data(cardJSON).
			Build()).
		Build()
	resp, err := w.Client.Cardkit.V1.Card.Create(ctx, req)
	if err != nil {
		return "", false, err
	}
	if !resp.Success() {
		if isCardKitFallbackError(resp.Code) {
			return "", true, nil
		}
		return "", false, fmt.Errorf("飞书创建卡片实体失败: %d %s", resp.Code, resp.Msg)
	}
	if resp.Data == nil || resp.Data.CardId == nil || *resp.Data.CardId == "" {
		return "", true, nil
	}
	return *resp.Data.CardId, false, nil
}

func cardRefContent(cardID string) string {
	encoded, _ := json.Marshal(map[string]any{
		"type": "card",
		"data": map[string]string{"card_id": cardID},
	})
	return string(encoded)
}

func isCardKitFallbackError(code int) bool {
	switch code {
	case cardKitErrPermission1, cardKitErrPermission2, cardKitErrPermission3:
		return true
	default:
		return false
	}
}

func (s *ReplyStream) StreamState() contracts.ReplyStreamState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return contracts.ReplyStreamState{CardID: s.cardID, Sequence: s.sequence}
}

func (s *ReplyStream) nextSequence() int {
	s.sequence++
	return s.sequence
}

func (s *ReplyStream) updateCardKit(ctx context.Context, reply contracts.Reply) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if customContent, custom := RenderWithMeta(reply); custom {
		if customContent != s.rejectedCard {
			s.streaming = false
			err, code := s.updateCardEntityWithCode(ctx, customContent)
			if err == nil {
				s.rejectedCard = ""
				s.lastLayoutKey = ""
				s.lastStreamElementID = ""
				s.lastStreamText = ""
				return nil
			}
			if code == 230099 || code == 230025 {
				s.rejectedCard = customContent
				return fmt.Errorf("飞书更新卡片实体失败: %d", code)
			}
			return err
		}
	} else {
		s.rejectedCard = ""
	}
	wantStreaming := !reply.Ended && !reply.Interrupted && s.streaming
	if wantStreaming && !s.streamingStartedAt.IsZero() && time.Since(s.streamingStartedAt) >= cardKitStreamingTTL {
		wantStreaming = false
		s.streaming = false
	}
	rendered := buildCard(reply, wantStreaming)
	if wantStreaming && rendered.layoutKey == s.lastLayoutKey && rendered.streamElementID != "" && rendered.streamText != "" {
		if rendered.streamText == s.lastStreamText {
			return nil
		}
		closed, err := s.streamElementContent(ctx, rendered.streamElementID, rendered.streamText)
		if err == nil && !closed {
			s.lastStreamElementID = rendered.streamElementID
			s.lastStreamText = rendered.streamText
			return nil
		}
		if !closed {
			return err
		}
		s.streaming = false
		rendered = buildCard(reply, false)
	}
	if reply.Ended || reply.Interrupted {
		s.streaming = false
	}
	if err := s.updateCardEntity(ctx, rendered.json); err != nil {
		return err
	}
	s.lastLayoutKey = rendered.layoutKey
	s.lastStreamElementID = rendered.streamElementID
	s.lastStreamText = rendered.streamText
	return nil
}

func (s *ReplyStream) streamElementContent(ctx context.Context, elementID, content string) (bool, error) {
	for attempt := range 2 {
		seq := s.nextSequence()
		req := larkcardkit.NewContentCardElementReqBuilder().
			CardId(s.cardID).
			ElementId(elementID).
			Body(larkcardkit.NewContentCardElementReqBodyBuilder().
				Content(content).
				Sequence(seq).
				Build()).
			Build()
		resp, err := s.Client.Cardkit.V1.CardElement.Content(ctx, req)
		if err != nil {
			return false, err
		}
		if resp.Success() {
			return false, nil
		}
		if resp.Code == cardKitErrClosed {
			return true, nil
		}
		if resp.Code == cardKitErrSequence && attempt == 0 {
			s.sequence += cardKitSequenceJump
			continue
		}
		return false, cardKitError("流式更新卡片文本失败", resp.Code, resp.Msg)
	}
	return false, nil
}

func (s *ReplyStream) updateCardEntity(ctx context.Context, cardJSON string) error {
	err, _ := s.updateCardEntityWithCode(ctx, cardJSON)
	return err
}

func (s *ReplyStream) updateCardEntityWithCode(ctx context.Context, cardJSON string) (error, int) {
	for attempt := range 2 {
		seq := s.nextSequence()
		req := larkcardkit.NewUpdateCardReqBuilder().
			CardId(s.cardID).
			Body(larkcardkit.NewUpdateCardReqBodyBuilder().
				Card(larkcardkit.NewCardBuilder().
					Type("card_json").
					Data(cardJSON).
					Build()).
				Sequence(seq).
				Build()).
			Build()
		resp, err := s.Client.Cardkit.V1.Card.Update(ctx, req)
		if err != nil {
			return err, 0
		}
		if resp.Success() {
			return nil, 0
		}
		if resp.Code == cardKitErrSequence && attempt == 0 {
			s.sequence += cardKitSequenceJump
			continue
		}
		return cardKitError("更新卡片实体失败", resp.Code, resp.Msg), resp.Code
	}
	return nil, 0
}

func cardKitError(action string, code int, msg string) error {
	if isPermanentPatchError(code) || code == cardKitErrNotFound {
		return fmt.Errorf("%w: 飞书%s: %d %s", contracts.ErrReplyUpdatePermanent, action, code, msg)
	}
	return fmt.Errorf("飞书%s: %d %s", action, code, msg)
}

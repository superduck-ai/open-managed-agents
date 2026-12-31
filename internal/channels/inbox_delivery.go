package channels

import (
	"context"
	"encoding/json/v2"
	"errors"

	"github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type channelPreparedInput struct {
	ArtifactBaseline artifactBaseline           `json:"artifact_baseline"`
	Preparing        bool                       `json:"preparing,omitzero"`
	Attachments      []channelAttachmentReceipt `json:"attachments,omitempty"`
	Content          []map[string]any           `json:"content"`
	Skipped          []string                   `json:"skipped,omitempty"`
	Mounted          map[string]struct{}        `json:"mounted"`
}

func (w *channelWorker) inputSession(ctx context.Context, msg *channelMessage, scopeKey string) (string, error) {
	if msg.OAuthTurn != nil && msg.Input.State != "accepted" {
		if err := w.supervisor.oauthTurns.checkOAuthTurn(ctx, w.record, msg); err != nil {
			if errors.Is(err, db.ErrNotFound) || errors.Is(err, db.ErrInvalidState) {
				return "", errChannelExecutionHeld
			}
			return "", errors.Join(errChannelSessionUnconfirmed, err)
		}
		return msg.OAuthTurn.SessionID, nil
	}
	if msg.Input == nil || msg.Input.SessionExternalID == "" {
		return w.sessionFor(ctx, msg, scopeKey)
	}
	current, err := w.supervisor.store.GetChannelSessionBinding(ctx, w.record.ExternalID, scopeKey)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return "", errors.Join(errChannelSessionUnconfirmed, err)
	}
	if current != msg.Input.SessionExternalID {
		// 解绑或切换会话后，旧输入按已中断处理。
		return "", errChannelExecutionHeld
	}
	return msg.Input.SessionExternalID, nil
}

func (w *channelWorker) inputContent(ctx context.Context, apiKey, sessionID string, msg *channelMessage) ([]map[string]any, map[string]struct{}, error) {
	var prepared channelPreparedInput
	if msg.Input != nil && msg.Input.PreparedContent != "" {
		err := json.Unmarshal([]byte(msg.Input.PreparedContent), &prepared)
		if err != nil {
			return nil, nil, err
		}
		if len(prepared.Skipped) > 0 {
			return nil, nil, contracts.AttachmentRejection("原批次存在跳过的附件，请重新发送完整消息。")
		}
		if !prepared.Preparing {
			return prepared.Content, prepared.Mounted, nil
		}
	} else {
		prepared.Preparing = true
	}
	content, mounted, err := w.messageContent(ctx, apiKey, sessionID, msg, msg.Content, &prepared)
	if err != nil || msg.Input == nil {
		return content, mounted, err
	}
	err = w.savePreparedInput(ctx, msg, sessionID, channelPreparedInput{Content: content, Mounted: mounted, ArtifactBaseline: prepared.ArtifactBaseline})
	return content, mounted, err
}

func (w *channelWorker) savePreparedInput(ctx context.Context, msg *channelMessage, sessionID string, prepared channelPreparedInput) error {
	if msg.Input == nil {
		return nil
	}
	payload, err := json.Marshal(prepared, json.FormatNilMapAsNull(true))
	if err != nil {
		return err
	}
	return w.advanceInput(ctx, msg, db.ChannelInputAdvance{State: "prepared", SessionExternalID: sessionID, PreparedContent: string(payload)})
}

func (w *channelWorker) resumeAcceptedInput(task *channelReplyTask, msg *channelMessage, apiKey string) error {
	task.inputEventID = msg.Input.InputEventID
	row, err := w.prepareReplyDelivery(task.ctx, task, msg)
	if err != nil {
		return err
	}
	if row.ReplyMessageID != "" || row.State == "completed" || row.State == "unconfirmed" {
		return w.completeInput(task.ctx, msg)
	}
	if row.State == "sending" {
		return nil
	}
	return w.streamReply(task.ctx, task, msg, apiKey)
}

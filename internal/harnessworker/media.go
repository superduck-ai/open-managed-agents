package harnessworker

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/messagemedia"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func (w *Worker) loadTurnStepInput(ctx context.Context, claim db.HarnessTurnClaim, delivery deliveryEnvelope) (cloudharness.StepInput, error) {
	if delivery.Input == nil {
		return cloudharness.StepInput{}, errors.New("missing harness turn input")
	}
	if !delivery.Input.LoadFromDB {
		return delivery.stepInput(claim.InputEventUUID)
	}
	turn, found, err := w.database.FindHarnessTurn(ctx, claim.Lease.Ref)
	if err != nil {
		return cloudharness.StepInput{}, err
	}
	if !found {
		return cloudharness.StepInput{}, db.ErrNotFound
	}
	restored, err := w.eventPayloads.RestoreHarnessTurn(ctx, turn)
	if err != nil {
		return cloudharness.StepInput{}, err
	}
	return cloudharness.StepInput{
		Message: cloudharness.InputMessage{
			GroupID:  delivery.Input.GroupID,
			Content:  cloudharness.UserMessage{Text: restored.Text, Blocks: codesessions.HarnessUserBlocks(restored.Blocks)},
			Metadata: restored.Metadata,
		},
		DedupID: claim.InputEventUUID,
	}, nil
}

func (w *Worker) resolveHistoryMedia(ctx context.Context, workspaceUUID string, history []cloudharness.Message) ([]cloudharness.Message, error) {
	resolved := make([]cloudharness.Message, len(history))
	copy(resolved, history)
	for i, message := range resolved {
		user, ok := message.(cloudharness.UserMessage)
		if !ok || len(user.Blocks) == 0 {
			continue
		}
		blocks, err := w.resolveUserBlocks(ctx, workspaceUUID, user.Blocks)
		if err != nil {
			return nil, err
		}
		user.Blocks = blocks
		resolved[i] = user
	}
	return resolved, nil
}

func (w *Worker) resolveUserBlocks(ctx context.Context, workspaceUUID string, blocks []cloudharness.UserContentBlock) ([]cloudharness.UserContentBlock, error) {
	resolved := make([]cloudharness.UserContentBlock, len(blocks))
	copy(resolved, blocks)
	for i, block := range resolved {
		if block.Type != messagemedia.BlockImage || block.Offloaded || (block.Data != "" && block.MediaType != "") {
			continue
		}
		var data []byte
		var mediaType string
		var err error
		switch {
		case block.FileID != "":
			data, mediaType, err = w.loadFileImage(ctx, workspaceUUID, block.FileID)
		case block.URL != "":
			data, mediaType, err = codesessions.DownloadMessageImage(ctx, nil, sessioncontract.HarnessToolMediaMaxBytes, block.URL)
		default:
			continue
		}
		if err != nil {
			return nil, err
		}
		resolved[i].MediaType = mediaType
		resolved[i].Data = base64.StdEncoding.EncodeToString(data)
	}
	return resolved, nil
}

func (w *Worker) loadFileImage(ctx context.Context, workspaceUUID, fileID string) ([]byte, string, error) {
	if w.objects == nil {
		return nil, "", errors.New("object storage is required to resolve file image")
	}
	record, err := w.database.GetFile(ctx, workspaceUUID, fileID)
	if err != nil {
		return nil, "", fmt.Errorf("load image file %s: %w", fileID, err)
	}
	if !messagemedia.SupportedMediaType(messagemedia.BlockImage, record.MimeType) {
		return nil, "", fmt.Errorf("file %s has unsupported image media type %q", fileID, record.MimeType)
	}
	if record.SizeBytes <= 0 || record.SizeBytes > sessioncontract.HarnessToolMediaMaxBytes {
		return nil, "", fmt.Errorf("file %s exceeds image size limit", fileID)
	}
	object, err := w.objects.Open(ctx, record.S3Key, nil)
	if err != nil {
		return nil, "", fmt.Errorf("open image file %s: %w", fileID, err)
	}
	defer object.Body.Close()
	data, err := io.ReadAll(io.LimitReader(object.Body, sessioncontract.HarnessToolMediaMaxBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("read image file %s: %w", fileID, err)
	}
	if len(data) == 0 || len(data) > sessioncontract.HarnessToolMediaMaxBytes {
		return nil, "", fmt.Errorf("file %s exceeds image size limit", fileID)
	}
	if !messagemedia.ContentMatches(record.MimeType, data) {
		return nil, "", fmt.Errorf("file %s content does not match media type %q", fileID, record.MimeType)
	}
	return data, record.MimeType, nil
}

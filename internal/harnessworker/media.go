package harnessworker

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/superduck-ai/open-managed-agents/internal/brainattachments"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/attachment"
	attremote "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/attachment/remote"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/messagemedia"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

type cachedImageValue struct {
	dataB64   string
	mediaType string
}

func (w *Worker) loadTurnStepInput(ctx context.Context, claim db.HarnessTurnClaim, delivery deliveryEnvelope) (cloudharness.StepInput, error) {
	delivery.Input = delivery.turnInput(claim.Lease.Ref)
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
	prepared, changed, err := w.documentService.PrepareHarnessTurnDocuments(ctx, claim.Lease.Ref, restored.EventExternalID, restored.Blocks)
	if err != nil {
		return cloudharness.StepInput{}, err
	}
	blocks := codesessions.HarnessUserBlocks(prepared)
	user, err := w.normalizeTurnInputImages(ctx, claim.Lease.Ref, cloudharness.UserMessage{
		Text:   restored.Text,
		Blocks: blocks,
	})
	if err != nil {
		return cloudharness.StepInput{}, err
	}
	if claim.Lease.Ref.EffectiveThreadUUID() == claim.Lease.Ref.SessionUUID && (changed || turn.Message.NeedsRestore() || !slices.Equal(blocks, user.Blocks)) {
		restored.Blocks = codesessions.HarnessTurnBlocks(user.Blocks)
		if err := w.database.HarnessConversation(claim.Lease).SavePreparedInput(ctx, restored); err != nil {
			return cloudharness.StepInput{}, err
		}
	}
	return cloudharness.StepInput{
		Message: cloudharness.InputMessage{
			GroupID:  delivery.Input.GroupID,
			Content:  user,
			Metadata: restored.Metadata,
		},
		DedupID: claim.InputEventUUID,
	}, nil
}

func (w *Worker) normalizeTurnInputImages(ctx context.Context, ref db.HarnessTurnRef, msg cloudharness.UserMessage) (cloudharness.UserMessage, error) {
	if len(msg.Blocks) == 0 {
		return msg, nil
	}
	blocks := slices.Clone(msg.Blocks)
	changed := false
	store := w.attachmentStore()
	scope := attachment.Scope{
		OrganizationUUID: ref.OrganizationUUID,
		WorkspaceUUID:    ref.WorkspaceUUID,
		SessionUUID:      ref.SessionUUID,
	}
	for i, block := range blocks {
		if block.Type != messagemedia.BlockImage || block.Offloaded {
			continue
		}
		if block.FileID != "" && block.AttachmentSHA256 == "" && w != nil && w.database != nil {
			normalized, ok, err := brainattachments.NormalizeFileImage(ctx, w.database, w.objects, store, scope, block.FileID, block.MediaType)
			if err != nil {
				return cloudharness.UserMessage{}, fmt.Errorf("normalize file image attachment: %w", err)
			}
			if ok {
				blocks[i].AttachmentSHA256 = normalized.AttachmentSHA256
				blocks[i].MediaType = normalized.MediaType
				blocks[i].SizeBytes = normalized.SizeBytes
				blocks[i].Width = normalized.Width
				blocks[i].Height = normalized.Height
				if normalized.AttachmentSHA256 != "" {
					blocks[i].Data = ""
				}
				changed = true
			}
			continue
		}
		if block.Data == "" || block.AttachmentSHA256 != "" {
			continue
		}
		decoded, err := base64.StdEncoding.DecodeString(block.Data)
		if err != nil || len(decoded) == 0 {
			continue
		}
		if store != nil {
			stored, err := store.SaveImage(ctx, scope, attachment.SaveImageInput{
				Data:      decoded,
				MediaType: block.MediaType,
			})
			if err != nil {
				return cloudharness.UserMessage{}, fmt.Errorf("normalize user image attachment: %w", err)
			}
			blocks[i].AttachmentSHA256 = stored.Ref.SHA256
			blocks[i].MediaType = stored.Ref.MediaType
			blocks[i].SizeBytes = stored.Ref.Bytes
			blocks[i].Width = stored.Ref.Width
			blocks[i].Height = stored.Ref.Height
			blocks[i].Data = ""
			changed = true
			continue
		}
		normalized, err := attachment.NormalizeImage(decoded, block.MediaType, attachment.Limits{}, attachment.NormalizationPolicy{})
		if err != nil {
			return cloudharness.UserMessage{}, fmt.Errorf("normalize inline user image: %w", err)
		}
		blocks[i].MediaType = normalized.Ref.MediaType
		blocks[i].SizeBytes = normalized.Ref.Bytes
		blocks[i].Width = normalized.Ref.Width
		blocks[i].Height = normalized.Ref.Height
		blocks[i].Data = base64.StdEncoding.EncodeToString(normalized.Data)
		changed = true
	}
	if !changed {
		return msg, nil
	}
	msg.Blocks = blocks
	return msg, nil
}

func (w *Worker) resolveHistoryMedia(ctx context.Context, workspaceUUID, sessionUUID string, history []cloudharness.Message) ([]cloudharness.Message, error) {
	resolved := make([]cloudharness.Message, len(history))
	copy(resolved, history)
	for i, message := range resolved {
		switch value := message.(type) {
		case cloudharness.UserMessage:
			if len(value.Blocks) == 0 {
				continue
			}
			blocks, err := w.resolveUserBlocks(ctx, workspaceUUID, sessionUUID, value.Blocks)
			if err != nil {
				return nil, err
			}
			value.Blocks = blocks
			resolved[i] = value
		case cloudharness.ToolResult:
			if value.Failed || len(value.Media) == 0 {
				continue
			}
			media, err := w.resolveToolMedia(ctx, workspaceUUID, sessionUUID, value.Media)
			if err != nil {
				return nil, err
			}
			value.Media = media
			resolved[i] = value
		}
	}
	return resolved, nil
}

func (w *Worker) resolveUserBlocks(ctx context.Context, workspaceUUID, sessionUUID string, blocks []cloudharness.UserContentBlock) ([]cloudharness.UserContentBlock, error) {
	resolved := make([]cloudharness.UserContentBlock, len(blocks))
	copy(resolved, blocks)
	for i, block := range resolved {
		if block.Type != messagemedia.BlockImage || block.Offloaded || (block.Data != "" && block.MediaType != "") {
			continue
		}
		var dataB64 string
		var mediaType string
		var err error
		switch {
		case block.AttachmentSHA256 != "":
			dataB64, mediaType, err = w.loadAttachmentImageBase64(ctx, workspaceUUID, sessionUUID, block.AttachmentSHA256)
		case block.FileID != "":
			dataB64, mediaType, err = w.loadFileImageBase64(ctx, workspaceUUID, block.FileID)
		case block.URL != "":
			var raw []byte
			raw, mediaType, err = codesessions.DownloadMessageImage(ctx, nil, sessioncontract.HarnessToolMediaMaxBytes, block.URL)
			if err == nil {
				dataB64 = base64.StdEncoding.EncodeToString(raw)
			}
		default:
			continue
		}
		if err != nil {
			return nil, err
		}
		resolved[i].MediaType = mediaType
		resolved[i].Data = dataB64
	}
	return resolved, nil
}

func (w *Worker) resolveToolMedia(ctx context.Context, workspaceUUID, sessionUUID string, media []cloudharness.ToolMedia) ([]cloudharness.ToolMedia, error) {
	resolved := make([]cloudharness.ToolMedia, len(media))
	copy(resolved, media)
	for i, item := range resolved {
		if item.Offloaded || (item.Data != "" && item.MediaType != "") || item.AttachmentSHA256 == "" {
			continue
		}
		dataB64, mediaType, err := w.loadAttachmentImageBase64(ctx, workspaceUUID, sessionUUID, item.AttachmentSHA256)
		if err != nil {
			return nil, err
		}
		resolved[i].MediaType = mediaType
		resolved[i].Data = dataB64
	}
	return resolved, nil
}

func (w *Worker) loadAttachmentImageBase64(ctx context.Context, workspaceUUID, sessionUUID, digest string) (string, string, error) {
	store := w.attachmentStore()
	if store == nil {
		return "", "", errors.New("object storage is required to resolve attachment image")
	}
	stored, err := store.ReadImage(ctx, attachment.Scope{
		WorkspaceUUID: workspaceUUID,
		SessionUUID:   sessionUUID,
	}, digest)
	if err != nil {
		return "", "", fmt.Errorf("load image attachment %s: %w", digest, err)
	}
	return base64.StdEncoding.EncodeToString(stored.Data), stored.Ref.MediaType, nil
}

func (w *Worker) attachmentStore() *attremote.Store {
	if w == nil {
		return nil
	}
	if w.imageStore != nil && w.imageStore.Enabled() {
		return w.imageStore
	}
	if w.database != nil && w.objects != nil {
		return brainattachments.NewRemoteStore(w.database, w.objects, sessioncontract.HarnessToolMediaMaxBytes)
	}
	return nil
}

func (w *Worker) loadFileImageBase64(ctx context.Context, workspaceUUID, fileID string) (string, string, error) {
	cacheKey := "file:" + workspaceUUID + "/" + fileID
	if w != nil && w.fileImageCache != nil {
		if cached, ok := w.fileImageCache.Get(cacheKey); ok {
			return cached.dataB64, cached.mediaType, nil
		}
	}
	data, mediaType, err := w.loadFileImage(ctx, workspaceUUID, fileID)
	if err != nil {
		return "", "", err
	}
	dataB64 := base64.StdEncoding.EncodeToString(data)
	if w != nil && w.fileImageCache != nil {
		size := int64(len(dataB64) + len(mediaType) + len(cacheKey))
		w.fileImageCache.Put(cacheKey, cachedImageValue{dataB64: dataB64, mediaType: mediaType}, size)
	}
	return dataB64, mediaType, nil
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

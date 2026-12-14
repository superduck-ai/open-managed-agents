package codesessions

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"unicode/utf8"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/messagemedia"
	"github.com/superduck-ai/open-managed-agents/internal/sandboxmount"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

const harnessInlineTextDocumentMaxBytes = 256 << 10

func needsDocumentPreparation(blockType, sourceType, data, attachmentFileID, unavailableReason string) bool {
	if blockType != messagemedia.BlockDocument {
		return false
	}
	if attachmentFileID != "" || unavailableReason != "" {
		return false
	}
	if sourceType == messagemedia.SourceText && data != "" {
		return false
	}
	return true
}

func (s *Service) attachmentObjectStore() storage.ObjectStore {
	if s == nil {
		return nil
	}
	if s.eventPayloads != nil {
		if objects := s.eventPayloads.ObjectStore(); objects != nil {
			return objects
		}
	}
	return s.workerEventObjects
}

func (s *Service) PrepareHarnessTurnDocuments(
	ctx context.Context,
	ref db.HarnessTurnRef,
	eventExternalID string,
	blocks []sessioncontract.HarnessUserContentBlock,
) ([]sessioncontract.HarnessUserContentBlock, bool, error) {
	if s == nil || len(blocks) == 0 {
		return blocks, false, nil
	}
	var session db.Session
	sessionLoaded := false
	eventID := eventExternalID
	if eventID == "" {
		eventID = ref.UUID
	}
	out := slices.Clone(blocks)
	changed := false
	for i, block := range out {
		if !needsDocumentPreparation(block.Type, block.SourceType, block.Data, block.AttachmentFileID, block.UnavailableReason) {
			continue
		}
		if !sessionLoaded {
			if s.db == nil {
				out[i].UnavailableReason = "attachment storage is not configured"
				out[i].Data = ""
				changed = true
				continue
			}
			loaded, found, err := s.db.GetSessionByUUID(ctx, ref.WorkspaceUUID, ref.SessionUUID)
			if err != nil {
				return nil, false, err
			}
			if !found {
				return nil, false, db.ErrNotFound
			}
			session = loaded
			sessionLoaded = true
		}
		prepared, err := s.materializeHarnessDocument(ctx, session, eventID, i, block)
		if err != nil {
			return nil, false, err
		}
		out[i] = prepared
		changed = true
	}
	if !changed {
		return blocks, false, nil
	}
	return out, true, nil
}

func (s *Service) PrepareHarnessUserDocuments(
	ctx context.Context,
	ref db.HarnessTurnRef,
	eventExternalID string,
	blocks []cloudharness.UserContentBlock,
) ([]cloudharness.UserContentBlock, error) {
	if s == nil || len(blocks) == 0 {
		return blocks, nil
	}
	hasUnprepared := slices.ContainsFunc(blocks, func(block cloudharness.UserContentBlock) bool {
		return needsDocumentPreparation(block.Type, block.SourceType, block.Data, block.AttachmentFileID, block.UnavailableReason)
	})
	if !hasUnprepared {
		return blocks, nil
	}
	contractBlocks := make([]sessioncontract.HarnessUserContentBlock, len(blocks))
	for i, block := range blocks {
		contractBlocks[i] = sessioncontract.HarnessUserContentBlock{
			Type:              block.Type,
			Text:              block.Text,
			SourceType:        block.SourceType,
			MediaType:         block.MediaType,
			Data:              block.Data,
			FileID:            block.FileID,
			URL:               block.URL,
			Title:             block.Title,
			Context:           block.Context,
			AttachmentFileID:  block.AttachmentFileID,
			SandboxPath:       block.SandboxPath,
			UnavailableReason: block.UnavailableReason,
			AttachmentSHA256:  block.AttachmentSHA256,
			SizeBytes:         block.SizeBytes,
			Width:             block.Width,
			Height:            block.Height,
		}
	}
	prepared, changed, err := s.PrepareHarnessTurnDocuments(ctx, ref, eventExternalID, contractBlocks)
	if err != nil || !changed {
		return blocks, err
	}
	return HarnessUserBlocks(prepared), nil
}

func (s *Service) materializeHarnessDocument(
	ctx context.Context,
	session db.Session,
	eventExternalID string,
	index int,
	block sessioncontract.HarnessUserContentBlock,
) (sessioncontract.HarnessUserContentBlock, error) {
	markUnavailable := func(reason string) sessioncontract.HarnessUserContentBlock {
		out := block
		out.Data = ""
		out.UnavailableReason = reason
		return out
	}
	if s.attachmentFiles == nil {
		return markUnavailable("attachment storage is not configured"), nil
	}
	if stored, targetPath, found, err := s.findStoredDocumentAttachment(ctx, session, eventExternalID, index); err != nil {
		return sessioncontract.HarnessUserContentBlock{}, err
	} else if found {
		return s.finalizeHarnessDocumentBlock(ctx, block, stored, targetPath)
	}

	var source *db.FileRecord
	var reader io.Reader
	mediaType := block.MediaType
	switch block.SourceType {
	case messagemedia.SourceBase64:
		decoded, err := base64.StdEncoding.DecodeString(block.Data)
		if err != nil || len(decoded) == 0 {
			return markUnavailable("source data must be valid non-empty base64"), nil
		}
		if mediaType == "" {
			mediaType = messagemedia.MediaTypePDF
		}
		reader = bytes.NewReader(decoded)
	case messagemedia.SourceFile:
		file, err := s.attachmentFiles.GetFile(ctx, session.WorkspaceUUID, block.FileID)
		if errors.Is(err, db.ErrNotFound) {
			return markUnavailable("the referenced file was not found"), nil
		}
		if err != nil {
			return sessioncontract.HarnessUserContentBlock{}, err
		}
		source = &file
		mediaType = file.MimeType
	case messagemedia.SourceURL:
		if s.attachments == nil {
			return markUnavailable("attachment storage is not configured"), nil
		}
		body, kind, err := s.downloadMessageDocument(ctx, block.URL)
		if errors.Is(err, errMessageImageRejected) {
			return markUnavailable("the URL document content was rejected"), nil
		}
		if err != nil {
			return sessioncontract.HarnessUserContentBlock{}, err
		}
		defer body.Close()
		reader = body
		mediaType = kind
	default:
		return markUnavailable(fmt.Sprintf("source type %q is not supported", block.SourceType)), nil
	}

	if !messagemedia.SupportedMediaType(messagemedia.BlockDocument, mediaType) {
		return markUnavailable(fmt.Sprintf("media type %q is not supported", mediaType)), nil
	}
	if s.attachments == nil {
		return markUnavailable("attachment storage is not configured"), nil
	}
	targetPath := messagemedia.AttachmentPath(eventExternalID, index, messagemedia.BlockDocument, mediaType)
	target := filestore.SessionAttachmentTarget{
		WorkspaceUUID:     session.WorkspaceUUID,
		SessionExternalID: session.ExternalID,
		Path:              targetPath,
	}
	stored, err := s.attachmentFiles.GetSessionAttachmentFileByPath(ctx, session.WorkspaceUUID, session.UUID, targetPath)
	if errors.Is(err, db.ErrNotFound) {
		if source != nil {
			err = s.attachments.CopyFileToSessionAttachment(ctx, target, *source)
		} else {
			err = s.attachments.PutSessionAttachment(ctx, target, mediaType, reader)
		}
		var tooLarge *http.MaxBytesError
		if errors.Is(err, filestore.ErrSessionAttachmentRejected) || errors.As(err, &tooLarge) {
			return markUnavailable("the attachment content was rejected"), nil
		}
		if err != nil {
			return sessioncontract.HarnessUserContentBlock{}, err
		}
		stored, err = s.attachmentFiles.GetSessionAttachmentFileByPath(ctx, session.WorkspaceUUID, session.UUID, targetPath)
	}
	if err != nil {
		return sessioncontract.HarnessUserContentBlock{}, err
	}
	return s.finalizeHarnessDocumentBlock(ctx, block, stored, targetPath)
}

func (s *Service) findStoredDocumentAttachment(
	ctx context.Context,
	session db.Session,
	eventExternalID string,
	index int,
) (db.FileRecord, string, bool, error) {
	for _, mediaType := range messagemedia.CandidateMediaTypes(messagemedia.BlockDocument) {
		targetPath := messagemedia.AttachmentPath(eventExternalID, index, messagemedia.BlockDocument, mediaType)
		stored, err := s.attachmentFiles.GetSessionAttachmentFileByPath(ctx, session.WorkspaceUUID, session.UUID, targetPath)
		if errors.Is(err, db.ErrNotFound) {
			continue
		}
		if err != nil {
			return db.FileRecord{}, "", false, err
		}
		return stored, targetPath, true, nil
	}
	return db.FileRecord{}, "", false, nil
}

func (s *Service) finalizeHarnessDocumentBlock(
	ctx context.Context,
	block sessioncontract.HarnessUserContentBlock,
	stored db.FileRecord,
	targetPath string,
) (sessioncontract.HarnessUserContentBlock, error) {
	out := block
	out.AttachmentFileID = stored.ExternalID
	out.SandboxPath = sandboxmount.SandboxPath(targetPath)
	out.MediaType = stored.MimeType
	out.SizeBytes = stored.SizeBytes
	out.Data = ""
	out.UnavailableReason = ""

	if stored.MimeType == messagemedia.MediaTypeText && stored.SizeBytes >= 0 && stored.SizeBytes <= harnessInlineTextDocumentMaxBytes {
		if objects := s.attachmentObjectStore(); objects != nil && stored.S3Key != "" {
			obj, err := objects.Open(ctx, stored.S3Key, nil)
			if err != nil {
				return sessioncontract.HarnessUserContentBlock{}, err
			}
			raw, readErr := io.ReadAll(io.LimitReader(obj.Body, harnessInlineTextDocumentMaxBytes+1))
			obj.Body.Close()
			if readErr != nil {
				return sessioncontract.HarnessUserContentBlock{}, readErr
			}
			if int64(len(raw)) <= harnessInlineTextDocumentMaxBytes {
				if !utf8.Valid(raw) {
					out.UnavailableReason = "text document is not valid UTF-8"
					return out, nil
				}
				out.Data = string(raw)
			}
		}
	}
	return out, nil
}

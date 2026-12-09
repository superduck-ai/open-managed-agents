package brainattachments

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/attachment"
	attremote "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/attachment/remote"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

type FileLookup interface {
	GetFile(ctx context.Context, workspaceUUID, externalID string) (db.FileRecord, error)
}

type NormalizedFileImage struct {
	AttachmentSHA256 string
	MediaType        string
	SizeBytes        int64
	Width            int
	Height           int
}

func NormalizeFileImage(
	ctx context.Context,
	files FileLookup,
	objects storage.ObjectStore,
	store *attremote.Store,
	scope attachment.Scope,
	fileID string,
	expectedMediaType string,
) (NormalizedFileImage, bool, error) {
	if files == nil || fileID == "" {
		return NormalizedFileImage{}, false, nil
	}
	record, err := files.GetFile(ctx, scope.WorkspaceUUID, fileID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return NormalizedFileImage{}, false, nil
		}
		return NormalizedFileImage{}, false, fmt.Errorf("load image file %s: %w", fileID, err)
	}
	mediaType := expectedMediaType
	if mediaType == "" {
		mediaType = record.MimeType
	}
	if objects == nil || store == nil || !store.Enabled() {
		return NormalizedFileImage{
			MediaType: mediaType,
			SizeBytes: record.SizeBytes,
		}, true, nil
	}
	maxInputBytes := attachment.DefaultMaxImageBytes
	if record.SizeBytes <= 0 || record.SizeBytes > maxInputBytes {
		return NormalizedFileImage{}, false, fmt.Errorf("file %s exceeds image size limit: %w", fileID, attachment.ErrImageTooLarge)
	}
	object, err := objects.Open(ctx, record.S3Key, nil)
	if err != nil {
		return NormalizedFileImage{}, false, fmt.Errorf("open image file %s: %w", fileID, err)
	}
	defer object.Body.Close()
	data, err := io.ReadAll(io.LimitReader(object.Body, maxInputBytes+1))
	if err != nil {
		return NormalizedFileImage{}, false, fmt.Errorf("read image file %s: %w", fileID, err)
	}
	if len(data) == 0 || int64(len(data)) > maxInputBytes {
		return NormalizedFileImage{}, false, fmt.Errorf("file %s exceeds image size limit: %w", fileID, attachment.ErrImageTooLarge)
	}
	stored, err := store.SaveImage(ctx, scope, attachment.SaveImageInput{
		Data:      data,
		MediaType: mediaType,
	})
	if err != nil {
		return NormalizedFileImage{}, false, fmt.Errorf("normalize image file %s: %w", fileID, err)
	}
	return NormalizedFileImage{
		AttachmentSHA256: stored.Ref.SHA256,
		MediaType:        stored.Ref.MediaType,
		SizeBytes:        stored.Ref.Bytes,
		Width:            stored.Ref.Width,
		Height:           stored.Ref.Height,
	}, true, nil
}

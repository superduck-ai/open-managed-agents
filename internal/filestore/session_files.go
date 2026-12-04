package filestore

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"path"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/filestorepath"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

type SessionFileTarget struct {
	OrganizationUUID  string
	WorkspaceUUID     string
	SessionExternalID string
	Path              string
}

func (s *Service) ReadSessionFile(ctx context.Context, target SessionFileTarget, maxBytes int64) ([]byte, error) {
	filesystem, err := s.db.GetFilestoreFilesystemBySession(ctx, target.WorkspaceUUID, target.SessionExternalID)
	if err != nil {
		return nil, err
	}
	if filesystem.OrganizationUUID != target.OrganizationUUID {
		return nil, db.ErrNotFound
	}
	principal := Principal{
		OrganizationUUID:     target.OrganizationUUID,
		WorkspaceUUID:        target.WorkspaceUUID,
		FilesystemUUID:       filesystem.UUID,
		FilesystemExternalID: filesystem.ExternalID,
	}
	result, apiErr := s.ReadFile(ctx, principal, readFileRequest{
		FilesystemID: filesystem.ExternalID,
		Path:         target.Path,
	})
	if apiErr != nil {
		if apiErr.Status == 404 {
			return nil, db.ErrNotFound
		}
		return nil, apiErr
	}
	defer result.Body.Close()
	if maxBytes > 0 && result.Size > maxBytes {
		return nil, db.ErrLimitExceeded
	}
	var reader io.Reader = result.Body
	if maxBytes > 0 {
		reader = io.LimitReader(result.Body, maxBytes+1)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, db.ErrLimitExceeded
	}
	return data, nil
}

func (s *Service) WriteSessionFile(ctx context.Context, target SessionFileTarget, content []byte) error {
	filesystem, err := s.db.GetFilestoreFilesystemBySession(ctx, target.WorkspaceUUID, target.SessionExternalID)
	if err != nil {
		return fmt.Errorf("load session filesystem: %w", err)
	}
	if filesystem.OrganizationUUID != target.OrganizationUUID {
		return db.ErrNotFound
	}
	if s.cfg.Storage.MaxFileBytes > 0 && int64(len(content)) > s.cfg.Storage.MaxFileBytes {
		return db.ErrLimitExceeded
	}
	now := s.now().UTC()
	parentDir := filestorepath.Parent(target.Path)
	if parentDir != "" && parentDir != "/" {
		if _, err := s.db.MakeFilestoreDirectory(ctx, db.MakeFilestoreDirectoryInput{
			WorkspaceUUID:  target.WorkspaceUUID,
			FilesystemUUID: filesystem.UUID,
			Path:           parentDir,
			MakeParents:    true,
			Now:            now,
		}); err != nil {
			return fmt.Errorf("create session file directory: %w", err)
		}
	}
	mediaType := mime.TypeByExtension(path.Ext(target.Path))
	if mediaType == "" {
		mediaType = "text/plain; charset=utf-8"
	}
	mediaType = normalizeMediaType(mediaType)
	md5Sum := md5.Sum(content)
	sha256Sum := sha256.Sum256(content)
	principal := Principal{
		OrganizationUUID:     target.OrganizationUUID,
		WorkspaceUUID:        target.WorkspaceUUID,
		FilesystemUUID:       filesystem.UUID,
		FilesystemExternalID: filesystem.ExternalID,
	}
	var upload storage.UploadResult
	staged, apiErr := s.stageFilestoreObject(ctx, principal, filesystem, now, func(objectKey string) (objectWriteResult, *apiError) {
		var uploadErr error
		upload, uploadErr = s.store.Upload(ctx, objectKey, bytes.NewReader(content), storage.UploadOptions{
			Size:        int64(len(content)),
			ContentType: mediaType,
		})
		result := objectWriteResult{ETag: upload.ETag, VersionID: upload.VersionID}
		if uploadErr != nil {
			return result, mapBlobstoreError("upload session file", uploadErr)
		}
		return result, nil
	})
	if apiErr != nil {
		return apiErr
	}
	_, err = s.db.PutFilestoreFile(ctx, db.PutFilestoreFileInput{
		WorkspaceUUID:  target.WorkspaceUUID,
		FilesystemUUID: filesystem.UUID,
		Path:           target.Path,
		Blob: db.FilestoreFileBlob{
			SizeBytes:        upload.Size,
			MediaType:        mediaType,
			DetectedMimeType: mediaType,
			MD5:              hex.EncodeToString(md5Sum[:]),
			SHA256:           hex.EncodeToString(sha256Sum[:]),
			S3Bucket:         s.store.Name(),
			S3Key:            staged.Key,
			S3ETag:           upload.ETag,
			S3VersionID:      upload.VersionID,
		},
		OverwriteExisting:          true,
		WorkspaceStorageLimitBytes: s.cfg.Storage.WorkspaceLimitBytes,
		OrphanCleanupJobExternalID: staged.CleanupJob.ExternalID,
		Now:                        now,
	})
	if errors.Is(err, db.ErrFilestorePathExists) {
		return fmt.Errorf("write session file conflict: %w", err)
	}
	return err
}

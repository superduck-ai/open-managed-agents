package brainattachments

import (
	"bytes"
	"context"
	"errors"
	"io"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/attachment"
	attremote "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/attachment/remote"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

type StoreDatabase interface {
	GetBrainImageAttachment(context.Context, string, string, string) (db.BrainImageAttachment, error)
	PutBrainImageAttachment(context.Context, db.BrainImageAttachment, func() error) (bool, error)
}

type RemoteBackend struct {
	database       StoreDatabase
	objects        storage.ObjectStore
	maxObjectBytes int64
}

var _ attachment.RemoteBackend = (*RemoteBackend)(nil)

func NewRemoteBackend(database StoreDatabase, objects storage.ObjectStore, maxObjectBytes int64) *RemoteBackend {
	if maxObjectBytes <= 0 {
		maxObjectBytes = MaxObjectBytes
	}
	return &RemoteBackend{
		database:       database,
		objects:        objects,
		maxObjectBytes: maxObjectBytes,
	}
}

func NewRemoteStore(database StoreDatabase, objects storage.ObjectStore, maxObjectBytes int64) *attremote.Store {
	if database == nil || objects == nil {
		return nil
	}
	if maxObjectBytes <= 0 {
		maxObjectBytes = MaxObjectBytes
	}
	return attremote.NewStore(attremote.Options{
		Backend: NewRemoteBackend(database, objects, maxObjectBytes),
		Policy: attachment.NormalizationPolicy{
			MaxPixels:    attachment.DefaultNormalizedMaxPixels,
			MaxDimension: attachment.DefaultNormalizedMaxDimension,
			MaxBytes:     min(attachment.DefaultNormalizedMaxBytes, maxObjectBytes),
		},
	})
}

func ObjectKey(workspaceUUID, sessionUUID, digest string) string {
	return "brain-image-attachments/v1/" + workspaceUUID + "/" + sessionUUID + "/" + digest
}

func DetectImageMetadata(data []byte) (string, int, int, bool) {
	meta, ok := attachment.DetectMetadata(data)
	if !ok {
		return "", 0, 0, false
	}
	return meta.MediaType, meta.Width, meta.Height, true
}

func (b *RemoteBackend) PutObject(ctx context.Context, scope attachment.Scope, ref attachment.ImageRef, data []byte) (bool, error) {
	if b == nil || b.database == nil || b.objects == nil {
		return false, attachment.ErrStorageUnavailable
	}
	if int64(len(data)) > b.maxObjectBytes {
		return false, attachment.ErrImageTooLarge
	}
	uploadCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	input := db.BrainImageAttachment{
		OrganizationUUID: scope.OrganizationUUID,
		WorkspaceUUID:    scope.WorkspaceUUID,
		SessionUUID:      scope.SessionUUID,
		SHA256:           ref.SHA256,
		MediaType:        ref.MediaType,
		SizeBytes:        int64(len(data)),
		Bucket:           b.objects.Name(),
		ObjectKey:        ObjectKey(scope.WorkspaceUUID, scope.SessionUUID, ref.SHA256),
	}
	return b.database.PutBrainImageAttachment(uploadCtx, input, func() error {
		_, uploadErr := b.objects.Upload(uploadCtx, input.ObjectKey, bytes.NewReader(data), storage.UploadOptions{
			Size:        input.SizeBytes,
			ContentType: ref.MediaType,
		})
		return uploadErr
	})
}

func (b *RemoteBackend) GetObject(ctx context.Context, scope attachment.Scope, digest string) (attachment.RemoteObject, error) {
	if b == nil || b.database == nil || b.objects == nil {
		return attachment.RemoteObject{}, attachment.ErrStorageUnavailable
	}
	record, err := b.database.GetBrainImageAttachment(ctx, scope.WorkspaceUUID, scope.SessionUUID, digest)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return attachment.RemoteObject{}, attachment.ErrNotFound
		}
		return attachment.RemoteObject{}, err
	}
	if record.Bucket != b.objects.Name() {
		return attachment.RemoteObject{}, attachment.ErrNotFound
	}
	if record.SizeBytes <= 0 || record.SizeBytes > b.maxObjectBytes {
		return attachment.RemoteObject{}, attachment.ErrImageTooLarge
	}
	object, err := b.objects.Open(ctx, record.ObjectKey, nil)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return attachment.RemoteObject{}, attachment.ErrNotFound
		}
		return attachment.RemoteObject{}, err
	}
	defer object.Body.Close()
	data, err := io.ReadAll(io.LimitReader(object.Body, b.maxObjectBytes+1))
	if err != nil {
		return attachment.RemoteObject{}, err
	}
	return attachment.RemoteObject{
		Data:      data,
		MediaType: record.MediaType,
		SizeBytes: record.SizeBytes,
	}, nil
}

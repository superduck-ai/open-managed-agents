package remote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"slices"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/attachment"
)

const ExtensionName = "attachment-remote-store"

type Options struct {
	Backend       attachment.RemoteBackend
	Limits        attachment.Limits
	Policy        attachment.NormalizationPolicy
	Concurrency   int
	CacheMaxBytes int64
}

type Store struct {
	backend attachment.RemoteBackend
	limits  attachment.Limits
	policy  attachment.NormalizationPolicy
	sem     chan struct{}
	cache   *ByteCache[attachment.StoredImage]
}

var _ attachment.Store = (*Store)(nil)

func NewStore(opts Options) *Store {
	concurrency := opts.Concurrency
	if concurrency <= 0 {
		concurrency = attachment.DefaultCompressionConcurrency
	}
	cacheMaxBytes := opts.CacheMaxBytes
	if cacheMaxBytes == 0 {
		cacheMaxBytes = attachment.DefaultCacheMaxBytes
	}
	return &Store{
		backend: opts.Backend,
		limits:  opts.Limits.WithDefaults(),
		policy:  opts.Policy.WithDefaults(),
		sem:     make(chan struct{}, concurrency),
		cache:   NewByteCache[attachment.StoredImage](cacheMaxBytes),
	}
}

func (s *Store) Enabled() bool {
	return s != nil && s.backend != nil
}

func (s *Store) Limits() attachment.Limits {
	return s.limits
}

func (s *Store) Policy() attachment.NormalizationPolicy {
	return s.policy
}

func (s *Store) ValidateImage(ctx context.Context, input attachment.SaveImageInput) error {
	_, err := s.normalize(ctx, input)
	return err
}

func (s *Store) SaveImage(ctx context.Context, scope attachment.Scope, input attachment.SaveImageInput) (attachment.StoredImage, error) {
	if !s.Enabled() {
		return attachment.StoredImage{}, &attachment.Error{
			Code:     attachment.CodeStorageUnavailable,
			Message:  "remote attachment backend is unavailable",
			Sentinel: attachment.ErrStorageUnavailable,
		}
	}
	normalized, err := s.normalize(ctx, input)
	if err != nil {
		return attachment.StoredImage{}, err
	}
	created, err := s.backend.PutObject(ctx, scope, normalized.Ref, normalized.Data)
	if err != nil {
		return attachment.StoredImage{}, err
	}
	stored := attachment.StoredImage{
		Ref:     normalized.Ref,
		Data:    slices.Clone(normalized.Data),
		Created: created,
	}
	s.cacheImage(cacheKey(scope, normalized.Ref.SHA256), stored)
	return stored, nil
}

func (s *Store) ReadImage(ctx context.Context, scope attachment.Scope, digest string) (attachment.StoredImage, error) {
	if !attachment.ValidSHA256(digest) {
		return attachment.StoredImage{}, &attachment.Error{
			Code:     attachment.CodeInvalidRef,
			Message:  "invalid image attachment digest",
			Sentinel: attachment.ErrInvalidRef,
		}
	}
	key := cacheKey(scope, digest)
	if cached, ok := s.cache.Get(key); ok {
		cached.Data = slices.Clone(cached.Data)
		cached.Created = false
		return cached, nil
	}
	if !s.Enabled() {
		return attachment.StoredImage{}, &attachment.Error{
			Code:     attachment.CodeStorageUnavailable,
			Message:  "remote attachment backend is unavailable",
			Sentinel: attachment.ErrStorageUnavailable,
		}
	}
	obj, err := s.backend.GetObject(ctx, scope, digest)
	if err != nil {
		return attachment.StoredImage{}, err
	}
	sum := sha256.Sum256(obj.Data)
	detected := http.DetectContentType(obj.Data)
	if int64(len(obj.Data)) != obj.SizeBytes || hex.EncodeToString(sum[:]) != digest || detected != obj.MediaType {
		return attachment.StoredImage{}, &attachment.Error{
			Code:     attachment.CodeCorrupt,
			Message:  "stored image attachment failed integrity check",
			Sentinel: attachment.ErrCorrupt,
		}
	}
	meta, _ := attachment.DetectMetadata(obj.Data)
	stored := attachment.StoredImage{
		Ref: attachment.ImageRef{
			AttachmentID: attachment.AttachmentIDForDigest(digest),
			SHA256:       digest,
			MediaType:    obj.MediaType,
			Bytes:        obj.SizeBytes,
			Width:        meta.Width,
			Height:       meta.Height,
		},
		Data: obj.Data,
	}
	s.cacheImage(key, stored)
	stored.Data = slices.Clone(stored.Data)
	return stored, nil
}

func (s *Store) cacheImage(key string, stored attachment.StoredImage) {
	if s.cache == nil || len(stored.Data) == 0 {
		return
	}
	copied := stored
	copied.Data = slices.Clone(stored.Data)
	copied.Created = false
	size := int64(len(copied.Data) + len(copied.Ref.MediaType) + len(key))
	s.cache.Put(key, copied, size)
}

func (s *Store) normalize(ctx context.Context, input attachment.SaveImageInput) (attachment.NormalizedImage, error) {
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-ctx.Done():
		return attachment.NormalizedImage{}, ctx.Err()
	}
	return attachment.NormalizeImage(input.Data, input.MediaType, s.limits, s.policy)
}

func cacheKey(scope attachment.Scope, digest string) string {
	return scope.WorkspaceUUID + "/" + scope.SessionUUID + "/" + digest
}

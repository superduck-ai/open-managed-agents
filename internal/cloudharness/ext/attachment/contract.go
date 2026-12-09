package attachment

import (
	"context"
	"regexp"
)

const (
	DefaultMaxImageBytes          int64 = 50 << 20
	DefaultMaxImagesPerMessage          = 20
	DefaultMaxMessageImageBytes   int64 = 200 << 20
	DefaultMaxImagePixels         int64 = 64_000_000
	DefaultMaxImageDimension            = 65_535
	DefaultNormalizedMaxPixels    int64 = 2048 * 2048
	DefaultNormalizedMaxDimension       = 8192
	DefaultNormalizedMaxBytes     int64 = 4 << 20
	DefaultCompressionConcurrency       = 2
	DefaultCacheMaxBytes          int64 = 64 << 20
)

var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

type Scope struct {
	OrganizationUUID string
	WorkspaceUUID    string
	SessionUUID      string
}

type ImageDimensions struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

type ImageRef struct {
	AttachmentID       string           `json:"attachment_id"`
	SHA256             string           `json:"sha256"`
	MediaType          string           `json:"media_type"`
	Bytes              int64            `json:"bytes"`
	Width              int              `json:"width"`
	Height             int              `json:"height"`
	OriginalDimensions *ImageDimensions `json:"original_dimensions,omitempty"`
}

type SaveImageInput struct {
	Data      []byte
	MediaType string
}

type StoredImage struct {
	Ref     ImageRef
	Data    []byte
	Created bool
}

type Limits struct {
	MaxImageBytes        int64
	MaxImagesPerMessage  int
	MaxMessageImageBytes int64
	MaxImagePixels       int64
	MaxImageDimension    int
}

func (l Limits) WithDefaults() Limits {
	if l.MaxImageBytes <= 0 {
		l.MaxImageBytes = DefaultMaxImageBytes
	}
	if l.MaxImagesPerMessage <= 0 {
		l.MaxImagesPerMessage = DefaultMaxImagesPerMessage
	}
	if l.MaxMessageImageBytes <= 0 {
		l.MaxMessageImageBytes = DefaultMaxMessageImageBytes
	}
	if l.MaxImagePixels <= 0 {
		l.MaxImagePixels = DefaultMaxImagePixels
	}
	if l.MaxImageDimension <= 0 {
		l.MaxImageDimension = DefaultMaxImageDimension
	}
	return l
}

type NormalizationPolicy struct {
	MaxPixels    int64
	MaxDimension int
	MaxBytes     int64
}

func (p NormalizationPolicy) WithDefaults() NormalizationPolicy {
	if p.MaxPixels <= 0 {
		p.MaxPixels = DefaultNormalizedMaxPixels
	}
	if p.MaxDimension <= 0 {
		p.MaxDimension = DefaultNormalizedMaxDimension
	}
	if p.MaxBytes <= 0 {
		p.MaxBytes = DefaultNormalizedMaxBytes
	}
	return p
}

type RemoteObject struct {
	Data      []byte
	MediaType string
	SizeBytes int64
}

type RemoteBackend interface {
	PutObject(ctx context.Context, scope Scope, ref ImageRef, data []byte) (bool, error)
	GetObject(ctx context.Context, scope Scope, digest string) (RemoteObject, error)
}

type Store interface {
	ValidateImage(ctx context.Context, input SaveImageInput) error
	SaveImage(ctx context.Context, scope Scope, input SaveImageInput) (StoredImage, error)
	ReadImage(ctx context.Context, scope Scope, digest string) (StoredImage, error)
}

func ValidSHA256(digest string) bool {
	return sha256Pattern.MatchString(digest)
}

func AttachmentIDForDigest(digest string) string {
	return "sha256:" + digest
}

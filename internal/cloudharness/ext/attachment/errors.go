package attachment

import (
	"errors"
	"fmt"
)

const (
	CodeInvalidImage         = "INVALID_IMAGE"
	CodeImageTooLarge        = "IMAGE_TOO_LARGE"
	CodeUnsupportedMediaType = "UNSUPPORTED_IMAGE_MEDIA_TYPE"
	CodeInvalidRef           = "INVALID_ATTACHMENT_REF"
	CodeNotFound             = "ATTACHMENT_NOT_FOUND"
	CodeCorrupt              = "ATTACHMENT_CORRUPT"
	CodeStorageUnavailable   = "ATTACHMENT_STORAGE_UNAVAILABLE"
)

var (
	ErrInvalidImage         = errors.New("attachment: invalid image")
	ErrImageTooLarge        = errors.New("attachment: image exceeds limit")
	ErrUnsupportedMediaType = errors.New("attachment: unsupported image media type")
	ErrInvalidRef           = errors.New("attachment: invalid attachment reference")
	ErrNotFound             = errors.New("attachment: image not found")
	ErrCorrupt              = errors.New("attachment: stored image is corrupt")
	ErrStorageUnavailable   = errors.New("attachment: storage unavailable")
)

type Error struct {
	Code     string
	Message  string
	Sentinel error
	Cause    error
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Sentinel != nil {
		return e.Sentinel.Error()
	}
	return e.Code
}

func (e *Error) Unwrap() []error {
	var out []error
	if e.Sentinel != nil {
		out = append(out, e.Sentinel)
	}
	if e.Cause != nil {
		out = append(out, e.Cause)
	}
	return out
}

func wrapError(code string, sentinel error, message string, cause error) error {
	return &Error{
		Code:     code,
		Message:  message,
		Sentinel: sentinel,
		Cause:    cause,
	}
}

func IsAttachmentError(err error) bool {
	var target *Error
	return errors.As(err, &target)
}

func ErrorCode(err error) string {
	var target *Error
	if errors.As(err, &target) {
		return target.Code
	}
	return ""
}

func invalidImageError(message string, cause error) error {
	return wrapError(CodeInvalidImage, ErrInvalidImage, message, cause)
}

func tooLargeError(message string) error {
	return wrapError(CodeImageTooLarge, ErrImageTooLarge, message, nil)
}

func unsupportedMediaTypeError(mediaType string) error {
	return wrapError(CodeUnsupportedMediaType, ErrUnsupportedMediaType, fmt.Sprintf("unsupported image media type %q", mediaType), nil)
}

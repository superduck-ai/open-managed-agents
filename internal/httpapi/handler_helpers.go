package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/superduck-ai/open-managed-agents/internal/common/jsonx"
)

type MetadataValidator func(map[string]string) error

type invalidJSONBodyError struct {
	cause error
}

func (e *invalidJSONBodyError) Error() string {
	return "Invalid JSON body"
}

func (e *invalidJSONBodyError) Unwrap() error {
	return e.cause
}

func DecodeObjectBodyAs[T any](w http.ResponseWriter, r *http.Request, maxBodySize int64) (*T, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	decoder := json.NewDecoder(r.Body)
	var body *T
	if err := decoder.Decode(&body); err != nil {
		return nil, &invalidJSONBodyError{cause: err}
	}
	if body == nil {
		return nil, errors.New("JSON body must be an object")
	}
	return body, nil
}

// Deprecated: use jsonx.Encode.
func MarshalRaw(value any) (json.RawMessage, error) {
	return jsonx.Encode(value)
}

// Deprecated: use jsonx.IsNull.
func IsJSONNull(raw json.RawMessage) bool {
	return jsonx.IsNull(raw)
}

func NormalizeMetadata(raw json.RawMessage, validate MetadataValidator) (json.RawMessage, error) {
	if IsJSONNull(raw) {
		return json.RawMessage(`{}`), nil
	}
	var metadata map[string]string
	if err := json.Unmarshal(raw, &metadata); err != nil {
		return nil, errors.New("metadata must be an object with string values")
	}
	if validate != nil {
		if err := validate(metadata); err != nil {
			return nil, err
		}
	}
	return MarshalRaw(metadata)
}

func ValidateMetadataEntryLimit(metadata map[string]string, max int, message string) error {
	if len(metadata) > max {
		return errors.New(message)
	}
	return nil
}

func ValidateMetadataKeyValueLengths(key, value string) error {
	if key == "" || utf8.RuneCountInString(key) > 64 {
		return errors.New("metadata keys must be between 1 and 64 characters")
	}
	if utf8.RuneCountInString(value) > 512 {
		return errors.New("metadata values must be at most 512 characters")
	}
	return nil
}

func ValidateMetadataRuneLimits(metadata map[string]string, maxEntries int, entryLimitMessage string) error {
	if err := ValidateMetadataEntryLimit(metadata, maxEntries, entryLimitMessage); err != nil {
		return err
	}
	for key, value := range metadata {
		if err := ValidateMetadataKeyValueLengths(key, value); err != nil {
			return err
		}
	}
	return nil
}

func PatchMetadata(current json.RawMessage, raw json.RawMessage, validate MetadataValidator) (json.RawMessage, error) {
	if IsJSONNull(raw) {
		return json.RawMessage(`{}`), nil
	}
	var metadata map[string]string
	if len(current) > 0 && !IsJSONNull(current) {
		if err := json.Unmarshal(current, &metadata); err != nil {
			return nil, errors.New("stored metadata is invalid")
		}
	}
	if metadata == nil {
		metadata = map[string]string{}
	}
	var patch map[string]*string
	if err := json.Unmarshal(raw, &patch); err != nil {
		return nil, errors.New("metadata must be an object with string or null values")
	}
	for key, value := range patch {
		if value == nil || *value == "" {
			delete(metadata, key)
			continue
		}
		metadata[key] = *value
	}
	if validate != nil {
		if err := validate(metadata); err != nil {
			return nil, err
		}
	}
	return MarshalRaw(metadata)
}

// Deprecated: use jsonx.Default.
func RawOr(raw json.RawMessage, fallback string) json.RawMessage {
	return jsonx.Default(raw, fallback)
}

func FormatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

func OptionalTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	value := FormatTime(*t)
	return &value
}

func ParseLimit(r *http.Request, max int) (int, error) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return 20, nil
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit < 0 || limit > max {
		return 0, fmt.Errorf("limit must be between 1 and %d", max)
	}
	if limit == 0 {
		return 20, nil
	}
	return limit, nil
}

func ParseOptionalTime(r *http.Request, name string) (*time.Time, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, fmt.Errorf("%s must be RFC3339", name)
	}
	parsed = parsed.UTC()
	return &parsed, nil
}

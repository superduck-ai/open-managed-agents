package jsonl

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"strings"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
)

const (
	SchemaVersion   = 7
	DefaultMaxBytes = 2 << 30
	DefaultMaxAge   = 72 * time.Hour
	MaxLineBytes    = 16 << 20
	escapedPrefix   = "_esc_"
)

type diskHeaderLine struct {
	Version             int    `json:"v"`
	SessionUUID         string `json:"session_uuid"`
	ThreadUUID          string `json:"thread_uuid"`
	CheckpointSeq       int64  `json:"checkpoint_seq"`
	CompactedThroughSeq int64  `json:"compacted_through_seq"`
}

type diskRecordLine struct {
	Seq      int64           `json:"seq"`
	ID       string          `json:"id"`
	Kind     string          `json:"kind"`
	TurnUUID string          `json:"turn_uuid,omitempty"`
	Time     int64           `json:"time"`
	Raw      json.RawMessage `json:"raw"`
}

func EncodeThreadFilename(threadUUID string) string {
	if isSafeFilenameSegment(threadUUID) {
		return threadUUID
	}
	return escapedPrefix + hex.EncodeToString([]byte(threadUUID))
}

func DecodeThreadFilename(encoded string) (string, bool) {
	if strings.HasPrefix(encoded, escapedPrefix) {
		raw, err := hex.DecodeString(strings.TrimPrefix(encoded, escapedPrefix))
		if err != nil {
			return "", false
		}
		return string(raw), true
	}
	if !isSafeFilenameSegment(encoded) {
		return "", false
	}
	return encoded, true
}

func isSafeFilenameSegment(value string) bool {
	if len(value) == 0 || len(value) > 128 || strings.HasPrefix(value, escapedPrefix) {
		return false
	}
	for i := range len(value) {
		ch := value[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' {
			continue
		}
		return false
	}
	return true
}

func bucketForEncoded(encoded string) string {
	cleaned := strings.ToLower(encoded)
	if len(cleaned) >= 2 {
		return cleaned[:2]
	}
	return "00"
}

func readHeaderLine(reader *bufio.Reader, threadUUID, path string) (diskHeaderLine, int64, error) {
	headerBytes, complete, err := readBoundedLine(reader)
	if err != nil || !complete {
		return diskHeaderLine{}, int64(len(headerBytes)), &persistence.CorruptionError{
			ThreadID: threadUUID,
			Path:     path,
			Reason:   "incomplete or unreadable header line",
			Cause:    err,
		}
	}
	var header diskHeaderLine
	if unmarshalErr := json.Unmarshal(headerBytes, &header); unmarshalErr != nil {
		return diskHeaderLine{}, int64(len(headerBytes)), &persistence.CorruptionError{
			ThreadID: threadUUID,
			Path:     path,
			Reason:   "malformed header JSON",
			Cause:    unmarshalErr,
		}
	}
	if header.Version <= 0 {
		return diskHeaderLine{}, int64(len(headerBytes)), &persistence.CorruptionError{
			ThreadID: threadUUID,
			Path:     path,
			Reason:   "missing or invalid header version",
		}
	}
	if header.Version != SchemaVersion {
		return diskHeaderLine{}, int64(len(headerBytes)), &persistence.FormatUnsupportedError{
			ThreadID:         threadUUID,
			Version:          header.Version,
			SupportedVersion: SchemaVersion,
			Path:             path,
		}
	}
	if header.CompactedThroughSeq < 0 || header.CheckpointSeq < header.CompactedThroughSeq || header.ThreadUUID == "" {
		return diskHeaderLine{}, int64(len(headerBytes)), &persistence.CorruptionError{
			ThreadID: threadUUID,
			Path:     path,
			Reason:   "invalid header metadata",
		}
	}
	return header, int64(len(headerBytes)), nil
}

func newThreadEntryFromHeader(sessionUUID, threadUUID string, header diskHeaderLine) *persistence.ThreadEntry {
	return &persistence.ThreadEntry{
		SessionUUID:         sessionUUID,
		ThreadUUID:          threadUUID,
		CheckpointSeq:       header.CheckpointSeq,
		CompactedThroughSeq: header.CompactedThroughSeq,
		TailSeq:             header.CompactedThroughSeq,
	}
}

func readDiskEntry(r io.Reader, codec persistence.MessageCodec, sessionUUID, threadUUID, path string) (*persistence.ThreadEntry, int64, int64, error) {
	reader := bufio.NewReaderSize(r, 64<<10)
	header, headerLen, err := readHeaderLine(reader, threadUUID, path)
	if err != nil {
		return nil, 0, headerLen, err
	}
	if header.SessionUUID != sessionUUID || header.ThreadUUID != threadUUID {
		return nil, 0, headerLen, &persistence.CorruptionError{
			ThreadID: threadUUID,
			Path:     path,
			Reason:   "header session/thread identity mismatch",
		}
	}
	entry := newThreadEntryFromHeader(sessionUUID, threadUUID, header)
	validOffset := headerLen
	totalOffset := validOffset
	expectedSeq := header.CompactedThroughSeq + 1
	for {
		line, lineComplete, readErr := readBoundedLine(reader)
		totalOffset += int64(len(line))
		if len(line) == 0 && errors.Is(readErr, io.EOF) {
			break
		}
		if !lineComplete || (readErr != nil && !errors.Is(readErr, io.EOF)) {
			break
		}
		item, parseOK := parseDiskRecord(codec, line, expectedSeq)
		if !parseOK {
			break
		}
		entry.Entries = append(entry.Entries, item)
		entry.TailSeq = item.Seq
		expectedSeq++
		validOffset = totalOffset
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	return entry, validOffset, totalOffset, nil
}

func readBoundedLine(reader *bufio.Reader) ([]byte, bool, error) {
	var buf bytes.Buffer
	for {
		chunk, err := reader.ReadSlice('\n')
		if len(chunk) > 0 {
			if buf.Len()+len(chunk) > MaxLineBytes {
				return buf.Bytes(), false, errors.New("disk cache line exceeds limit")
			}
			buf.Write(chunk)
		}
		if err == nil {
			return buf.Bytes(), true, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return buf.Bytes(), false, err
	}
}

func parseDiskRecord(codec persistence.MessageCodec, line []byte, expectedSeq int64) (persistence.SequencedEntry, bool) {
	var rec diskRecordLine
	if jsonv2.Unmarshal(line, &rec, jsonv2.RejectUnknownMembers(true)) != nil {
		return persistence.SequencedEntry{}, false
	}
	kind := harness.EntryKind(rec.Kind)
	rawBytes := bytes.TrimSpace(rec.Raw)
	if rec.Seq != expectedSeq || rec.ID == "" || rec.Time < 0 || len(rawBytes) == 0 {
		return persistence.SequencedEntry{}, false
	}
	decoded, err := persistence.DecodeRecord(codec, kind, rawBytes)
	if err != nil {
		return persistence.SequencedEntry{}, false
	}
	decoded.ID = rec.ID
	decoded.Seq = rec.Seq
	decoded.TurnUUID = rec.TurnUUID
	decoded.TimeMs = rec.Time
	return persistence.SequencedEntry{
		Seq:      rec.Seq,
		ID:       rec.ID,
		Kind:     decoded.Kind,
		TurnUUID: rec.TurnUUID,
		TimeMs:   rec.Time,
		Entry:    decoded,
	}, true
}

func singleLineRawJSON(raw string) ([]byte, error) {
	rawBytes := []byte(raw)
	if bytes.IndexAny(rawBytes, "\r\n") < 0 {
		return rawBytes, nil
	}
	var compact bytes.Buffer
	compact.Grow(len(rawBytes))
	if err := json.Compact(&compact, rawBytes); err != nil {
		return nil, err
	}
	return compact.Bytes(), nil
}

func encodeDiskRecord(codec persistence.MessageCodec, item persistence.SequencedEntry) ([]byte, error) {
	kind := item.Kind
	if !harness.ValidEntryKind(kind) || item.ID == "" {
		return nil, harness.ErrInvalidEntryPayload
	}
	raw := item.RawData
	if raw == "" {
		encoded, err := persistence.EncodeEntryPayload(codec, item.Entry)
		if err != nil {
			return nil, err
		}
		raw = encoded
	}
	rawBytes, err := singleLineRawJSON(raw)
	if err != nil {
		return nil, err
	}
	rec := diskRecordLine{
		Seq:      item.Seq,
		ID:       item.ID,
		Kind:     string(persistence.StorageKind(item.Entry)),
		TurnUUID: item.TurnUUID,
		Time:     max(int64(0), item.TimeMs),
		Raw:      json.RawMessage(rawBytes),
	}
	return marshalJSONLine(rec)
}

func marshalJSONLine(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeFullDiskEntry(w io.Writer, codec persistence.MessageCodec, entry *persistence.ThreadEntry) (int64, error) {
	bw := bufio.NewWriterSize(w, 64<<10)
	header := diskHeaderLine{
		Version:             SchemaVersion,
		SessionUUID:         entry.SessionUUID,
		ThreadUUID:          entry.ThreadUUID,
		CheckpointSeq:       entry.CheckpointSeq,
		CompactedThroughSeq: entry.CompactedThroughSeq,
	}
	hLine, err := marshalJSONLine(header)
	if err != nil {
		return 0, err
	}
	var total int64
	n, err := bw.Write(hLine)
	total += int64(n)
	if err != nil {
		return total, err
	}
	for _, item := range entry.Entries {
		rLine, err := encodeDiskRecord(codec, item)
		if err != nil {
			return total, err
		}
		n, err := bw.Write(rLine)
		total += int64(n)
		if err != nil {
			return total, err
		}
	}
	return total, bw.Flush()
}

package jsonl

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash/crc32"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
)

const (
	SchemaVersion   = 2
	DefaultMaxBytes = 2 << 30
	DefaultMaxAge   = 72 * time.Hour
	MaxLineBytes    = 16 << 20
	escapedPrefix   = "_esc_"
)

type diskHeaderLine struct {
	Version     int    `json:"v"`
	SessionUUID string `json:"session_uuid"`
	ThreadUUID  string `json:"thread_uuid"`
	SummarySeq  int64  `json:"summary_seq"`
	Summary     string `json:"summary,omitempty"`
}

type diskRecordLine struct {
	Seq int64           `json:"seq"`
	ID  string          `json:"id"`
	CRC uint32          `json:"crc"`
	Raw json.RawMessage `json:"raw"`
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
	if header.SummarySeq < 0 || header.ThreadUUID == "" {
		return diskHeaderLine{}, int64(len(headerBytes)), &persistence.CorruptionError{
			ThreadID: threadUUID,
			Path:     path,
			Reason:   "invalid header metadata",
		}
	}
	return header, int64(len(headerBytes)), nil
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
	var summaryDigest string
	if header.SummarySeq > 0 {
		summaryDigest = codec.SummaryDigest(header.Summary)
	}
	entry := &persistence.ThreadEntry{
		SessionUUID:   sessionUUID,
		ThreadUUID:    threadUUID,
		SummarySeq:    header.SummarySeq,
		SummaryText:   header.Summary,
		SummaryDigest: summaryDigest,
		MaxSeq:        header.SummarySeq,
	}
	validOffset := headerLen
	totalOffset := validOffset
	expectedSeq := header.SummarySeq + 1
	for {
		line, lineComplete, readErr := readBoundedLine(reader)
		totalOffset += int64(len(line))
		if len(line) == 0 && errors.Is(readErr, io.EOF) {
			break
		}
		if !lineComplete || (readErr != nil && !errors.Is(readErr, io.EOF)) {
			break
		}
		msg, parseOK := parseDiskRecord(codec, line, expectedSeq)
		if !parseOK {
			break
		}
		entry.Messages = append(entry.Messages, msg)
		entry.MaxSeq = msg.Seq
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

func parseDiskRecord(codec persistence.MessageCodec, line []byte, expectedSeq int64) (persistence.SequencedMessage, bool) {
	seq, id, crc, rawBytes, ok := scanCanonicalDiskRecord(line)
	if !ok {
		var rec diskRecordLine
		if json.Unmarshal(line, &rec) != nil {
			return persistence.SequencedMessage{}, false
		}
		seq, id, crc, rawBytes = rec.Seq, rec.ID, rec.CRC, bytes.TrimSpace(rec.Raw)
	}
	if seq != expectedSeq || id == "" || len(rawBytes) == 0 {
		return persistence.SequencedMessage{}, false
	}
	if RecordChecksum(seq, id, rawBytes) != crc {
		return persistence.SequencedMessage{}, false
	}
	msg, err := codec.DecodeMessage(rawBytes)
	if err != nil {
		return persistence.SequencedMessage{}, false
	}
	return persistence.SequencedMessage{
		Seq:     seq,
		ID:      id,
		RawData: string(rawBytes),
		Message: msg,
	}, true
}

func scanCanonicalDiskRecord(line []byte) (int64, string, uint32, []byte, bool) {
	trimmed := bytes.TrimRight(line, "\r\n")
	if len(trimmed) < 24 || !bytes.HasPrefix(trimmed, []byte(`{"seq":`)) || trimmed[len(trimmed)-1] != '}' {
		return 0, "", 0, nil, false
	}
	rest := trimmed[len(`{"seq":`):]
	commaIdx := bytes.IndexByte(rest, ',')
	if commaIdx <= 0 {
		return 0, "", 0, nil, false
	}
	seq, err := strconv.ParseInt(string(rest[:commaIdx]), 10, 64)
	if err != nil {
		return 0, "", 0, nil, false
	}
	rest = rest[commaIdx:]
	if !bytes.HasPrefix(rest, []byte(`,"id":`)) {
		return 0, "", 0, nil, false
	}
	rest = rest[len(`,"id":`):]
	id, afterID, ok := consumeJSONString(rest)
	if !ok || !bytes.HasPrefix(afterID, []byte(`,"crc":`)) {
		return 0, "", 0, nil, false
	}
	rest = afterID[len(`,"crc":`):]
	crcComma := bytes.IndexByte(rest, ',')
	if crcComma <= 0 {
		return 0, "", 0, nil, false
	}
	crc64, err := strconv.ParseUint(string(rest[:crcComma]), 10, 32)
	if err != nil {
		return 0, "", 0, nil, false
	}
	rest = rest[crcComma:]
	if !bytes.HasPrefix(rest, []byte(`,"raw":`)) {
		return 0, "", 0, nil, false
	}
	rawBytes := rest[len(`,"raw":`) : len(rest)-1]
	return seq, id, uint32(crc64), rawBytes, len(rawBytes) > 0
}

func consumeJSONString(b []byte) (string, []byte, bool) {
	if len(b) < 2 || b[0] != '"' {
		return "", nil, false
	}
	escaped := false
	for i := 1; i < len(b); i++ {
		ch := b[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == '"' {
			if bytes.IndexByte(b[1:i], '\\') < 0 {
				return string(b[1:i]), b[i+1:], true
			}
			unquoted, err := strconv.Unquote(string(b[:i+1]))
			if err != nil {
				return "", nil, false
			}
			return unquoted, b[i+1:], true
		}
	}
	return "", nil, false
}

func RecordChecksum(seq int64, id string, raw []byte) uint32 {
	var numBuf [24]byte
	h := crc32.NewIEEE()
	_, _ = h.Write(strconv.AppendInt(numBuf[:0], seq, 10))
	_, _ = h.Write([]byte{'|'})
	_, _ = io.WriteString(h, id)
	_, _ = h.Write([]byte{'|'})
	_, _ = h.Write(raw)
	return h.Sum32()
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

func encodeDiskRecord(codec persistence.MessageCodec, msg persistence.SequencedMessage) ([]byte, error) {
	raw := msg.RawData
	if raw == "" {
		encoded, err := codec.EncodeMessage(msg.Message)
		if err != nil {
			return nil, err
		}
		raw = encoded
	}
	rawBytes, err := singleLineRawJSON(raw)
	if err != nil {
		return nil, err
	}
	idJSON, err := json.Marshal(msg.ID)
	if err != nil {
		return nil, err
	}
	crc := RecordChecksum(msg.Seq, msg.ID, rawBytes)
	var buf bytes.Buffer
	buf.Grow(len(rawBytes) + len(idJSON) + 48)
	buf.WriteString(`{"seq":`)
	var numBuf [24]byte
	buf.Write(strconv.AppendInt(numBuf[:0], msg.Seq, 10))
	buf.WriteString(`,"id":`)
	buf.Write(idJSON)
	buf.WriteString(`,"crc":`)
	buf.Write(strconv.AppendUint(numBuf[:0], uint64(crc), 10))
	buf.WriteString(`,"raw":`)
	buf.Write(rawBytes)
	buf.WriteString("}\n")
	return buf.Bytes(), nil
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
		Version:     SchemaVersion,
		SessionUUID: entry.SessionUUID,
		ThreadUUID:  entry.ThreadUUID,
		SummarySeq:  entry.SummarySeq,
		Summary:     entry.SummaryText,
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
	for _, msg := range entry.Messages {
		rLine, err := encodeDiskRecord(codec, msg)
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

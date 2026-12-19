package harnesstranscript

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const (
	Codec       = "jsonl+zstd.v1"
	maxRawBytes = 64 << 20
)

type segmentRecord struct {
	EntrySeq  int64     `json:"entry_seq"`
	EntryID   string    `json:"entry_id"`
	EntryKind string    `json:"entry_kind"`
	TurnUUID  *string   `json:"turn_uuid"`
	CreatedAt time.Time `json:"created_at"`
	EntryData string    `json:"entry_data"`
}

type EncodedSegment struct {
	Body     []byte
	RawBytes int64
	SHA256   string
	Count    int
}

type Expectation struct {
	Size     int64
	RawBytes int64
	SHA256   string
	Count    int
	FromSeq  int64
	ToSeq    int64
}

func EncodeRecord(entry db.HarnessTranscriptEntry) ([]byte, error) {
	if entry.Seq <= 0 || entry.ID == "" || entry.Kind == "" {
		return nil, ErrInvalidSegment
	}
	rec := segmentRecord{
		EntrySeq:  entry.Seq,
		EntryID:   entry.ID,
		EntryKind: entry.Kind,
		TurnUUID:  entry.TurnUUID,
		CreatedAt: entry.CreatedAt,
		EntryData: entry.Data,
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(rec); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func Encode(entries []db.HarnessTranscriptEntry) (EncodedSegment, error) {
	if len(entries) == 0 {
		return EncodedSegment{}, ErrInvalidSegment
	}
	var buf bytes.Buffer
	expectedSeq := entries[0].Seq
	for _, entry := range entries {
		if entry.Seq != expectedSeq {
			return EncodedSegment{}, ErrInvalidSegment
		}
		line, err := EncodeRecord(entry)
		if err != nil {
			return EncodedSegment{}, err
		}
		if buf.Len()+len(line) > maxRawBytes {
			return EncodedSegment{}, ErrSegmentTooLarge
		}
		buf.Write(line)
		expectedSeq++
	}
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		return EncodedSegment{}, err
	}
	defer encoder.Close()
	compressed := encoder.EncodeAll(buf.Bytes(), nil)
	sum := sha256.Sum256(compressed)
	return EncodedSegment{
		Body:     compressed,
		RawBytes: int64(buf.Len()),
		SHA256:   hex.EncodeToString(sum[:]),
		Count:    len(entries),
	}, nil
}

func Decode(r io.Reader, expect Expectation) ([]db.HarnessTranscriptEntry, error) {
	if expect.Size <= 0 || expect.RawBytes <= 0 || expect.RawBytes > maxRawBytes || expect.Count <= 0 || expect.FromSeq <= 0 || expect.ToSeq < expect.FromSeq {
		return nil, ErrInvalidSegment
	}
	compressed, err := io.ReadAll(io.LimitReader(r, expect.Size+1))
	if err != nil {
		return nil, err
	}
	if int64(len(compressed)) != expect.Size {
		return nil, ErrIntegrity
	}
	sum := sha256.Sum256(compressed)
	if hex.EncodeToString(sum[:]) != expect.SHA256 {
		return nil, ErrIntegrity
	}
	decoder, err := zstd.NewReader(bytes.NewReader(compressed), zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(maxRawBytes))
	if err != nil {
		return nil, err
	}
	defer decoder.Close()
	plain, err := io.ReadAll(io.LimitReader(decoder, expect.RawBytes+1))
	if err != nil {
		return nil, ErrInvalidSegment
	}
	if int64(len(plain)) != expect.RawBytes {
		return nil, ErrIntegrity
	}
	return decodeRecords(plain, expect)
}

func decodeRecords(plain []byte, expect Expectation) ([]db.HarnessTranscriptEntry, error) {
	dec := json.NewDecoder(bytes.NewReader(plain))
	entries := make([]db.HarnessTranscriptEntry, 0, expect.Count)
	expectedSeq := expect.FromSeq
	for {
		var rec segmentRecord
		err := dec.Decode(&rec)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, ErrInvalidSegment
		}
		if rec.EntrySeq != expectedSeq {
			return nil, ErrIntegrity
		}
		if rec.EntryID == "" || rec.EntryKind == "" {
			return nil, ErrInvalidSegment
		}
		entries = append(entries, db.HarnessTranscriptEntry{
			Seq:       rec.EntrySeq,
			ID:        rec.EntryID,
			Kind:      rec.EntryKind,
			TurnUUID:  rec.TurnUUID,
			CreatedAt: rec.CreatedAt,
			Data:      rec.EntryData,
		})
		expectedSeq++
	}
	if len(entries) != expect.Count || expectedSeq-1 != expect.ToSeq {
		return nil, ErrIntegrity
	}
	return entries, nil
}

func Equal(a, b []db.HarnessTranscriptEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Seq != b[i].Seq || a[i].ID != b[i].ID || a[i].Kind != b[i].Kind || a[i].Data != b[i].Data {
			return false
		}
		if !a[i].CreatedAt.Equal(b[i].CreatedAt) {
			return false
		}
		if (a[i].TurnUUID == nil) != (b[i].TurnUUID == nil) {
			return false
		}
		if a[i].TurnUUID != nil && *a[i].TurnUUID != *b[i].TurnUUID {
			return false
		}
	}
	return true
}

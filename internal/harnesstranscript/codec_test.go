package harnesstranscript

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestExportTimeoutLessThanDeleteGrace(t *testing.T) {
	if exportTimeout+objectReadTimeout >= db.HarnessSegmentDeleteGrace {
		t.Fatalf("exportTimeout (%v) + objectReadTimeout (%v) must be < HarnessSegmentDeleteGrace (%v)", exportTimeout, objectReadTimeout, db.HarnessSegmentDeleteGrace)
	}
}

func TestCodecRoundTripAndValidation(t *testing.T) {
	turn := "turn-uuid-1"
	ts1 := time.Date(2026, 12, 19, 10, 0, 0, 123456000, time.UTC)
	ts2 := ts1.Add(500 * time.Microsecond)
	entries := []db.HarnessTranscriptEntry{
		{Seq: 1, ID: "e1", Kind: "message", TurnUUID: &turn, CreatedAt: ts1, Data: "hello\x00\"\\world\nline2 中文 😀"},
		{Seq: 2, ID: "e2", Kind: "compaction_checkpoint", TurnUUID: nil, CreatedAt: ts2, Data: `{"summary":"ok"}`},
	}
	encoded, err := Encode(entries)
	if err != nil {
		t.Fatal(err)
	}
	expect := Expectation{
		Size:     int64(len(encoded.Body)),
		RawBytes: encoded.RawBytes,
		SHA256:   encoded.SHA256,
		Count:    encoded.Count,
		FromSeq:  1,
		ToSeq:    2,
	}
	decoded, err := Decode(bytes.NewReader(encoded.Body), expect)
	if err != nil {
		t.Fatal(err)
	}
	if !Equal(entries, decoded) {
		t.Fatalf("round-trip mismatch:\nwant: %+v\ngot:  %+v", entries, decoded)
	}

	badSHA := expect
	badSHA.SHA256 = strings.Repeat("0", 64)
	if _, err := Decode(bytes.NewReader(encoded.Body), badSHA); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("tampered SHA error = %v, want ErrIntegrity", err)
	}

	if _, err := Decode(bytes.NewReader(encoded.Body[:len(encoded.Body)-1]), expect); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("truncated body error = %v, want ErrIntegrity", err)
	}

	badCount := expect
	badCount.Count = 3
	if _, err := Decode(bytes.NewReader(encoded.Body), badCount); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("count mismatch error = %v, want ErrIntegrity", err)
	}

	badStart := expect
	badStart.FromSeq = 2
	badStart.ToSeq = 3
	if _, err := Decode(bytes.NewReader(encoded.Body), badStart); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("seq mismatch error = %v, want ErrIntegrity", err)
	}

	if _, err := Encode([]db.HarnessTranscriptEntry{entries[0], {Seq: 3, ID: "e3", Kind: "message", CreatedAt: ts2, Data: "{}"}}); !errors.Is(err, ErrInvalidSegment) {
		t.Fatalf("non-contiguous encode error = %v, want ErrInvalidSegment", err)
	}

	oversized := db.HarnessTranscriptEntry{
		Seq:       1,
		ID:        "big",
		Kind:      "message",
		CreatedAt: ts1,
		Data:      strings.Repeat("a", maxRawBytes),
	}
	if _, err := Encode([]db.HarnessTranscriptEntry{oversized}); !errors.Is(err, ErrSegmentTooLarge) {
		t.Fatalf("oversized encode error = %v, want ErrSegmentTooLarge", err)
	}
}

func TestEncodeRecordHighEscapeUpperBound(t *testing.T) {
	var raw bytes.Buffer
	enc := json.NewEncoder(&raw)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(map[string]string{
		"text": strings.Repeat(`"\`+"\n"+`<>&`, 500),
	}); err != nil {
		t.Fatal(err)
	}
	payload := bytes.TrimSuffix(raw.Bytes(), []byte("\n"))
	entry := db.HarnessTranscriptEntry{
		Seq:       1,
		ID:        "esc-1",
		Kind:      "message",
		CreatedAt: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC),
		Data:      string(payload),
	}
	line, err := EncodeRecord(entry)
	if err != nil {
		t.Fatal(err)
	}
	upper := 2*len(entry.Data) + recordOverheadBytes
	if len(line) > upper {
		t.Fatalf("encoded length %d exceeds 2x upper bound %d", len(line), upper)
	}
	if !bytes.Contains(line, []byte("<")) || bytes.Contains(line, []byte(`\u003c`)) {
		t.Fatalf("expected unescaped HTML characters in record: %q", line[:min(len(line), 200)])
	}
	encoded, err := Encode([]db.HarnessTranscriptEntry{entry})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := Decode(bytes.NewReader(encoded.Body), Expectation{
		Size:     int64(len(encoded.Body)),
		RawBytes: encoded.RawBytes,
		SHA256:   encoded.SHA256,
		Count:    1,
		FromSeq:  1,
		ToSeq:    1,
	})
	if err != nil || !Equal([]db.HarnessTranscriptEntry{entry}, decoded) {
		t.Fatalf("round-trip failed: err=%v", err)
	}
}

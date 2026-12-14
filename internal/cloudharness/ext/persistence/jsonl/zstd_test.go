package jsonl_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence/jsonl"
)

var zstdMagicBytes = []byte{0x28, 0xB5, 0x2F, 0xFD}

func deterministicNoise(length int) string {
	var state uint32 = 0x12345678
	out := make([]byte, length)
	for i := range length {
		state = state*1664525 + 1013904223
		out[i] = byte(33 + (state % 90))
	}
	return string(out)
}

func emptyStructuralFrame(descriptor byte) []byte {
	contentSizeFlag := descriptor >> 6
	singleSegment := (descriptor & 0x20) != 0
	dictBytes := []int{0, 1, 2, 4}[descriptor&0x03]
	contentSizeBytes := 0
	if contentSizeFlag == 0 {
		if singleSegment {
			contentSizeBytes = 1
		}
	} else {
		contentSizeBytes = 1 << contentSizeFlag
	}
	windowBytes := 1
	if singleSegment {
		windowBytes = 0
	}
	var buf bytes.Buffer
	buf.Write(zstdMagicBytes)
	buf.WriteByte(descriptor)
	buf.Write(make([]byte, windowBytes+dictBytes+contentSizeBytes))
	buf.Write([]byte{1, 0, 0})
	if (descriptor & 0x04) != 0 {
		buf.Write(make([]byte, 4))
	}
	return buf.Bytes()
}

func decodeAllFrames(t *testing.T, data []byte) []byte {
	t.Helper()
	scan, err := jsonl.ScanZstdFrames(data, 0)
	if err != nil {
		t.Fatal(err)
	}
	if scan.TornStart != nil {
		t.Fatalf("unexpected torn start at %d", *scan.TornStart)
	}
	var out bytes.Buffer
	for _, f := range scan.Frames {
		plain, decErr := jsonl.DecompressZstdFrame(data[f.Start:f.End])
		if decErr != nil {
			t.Fatal(decErr)
		}
		out.Write(plain)
	}
	return out.Bytes()
}

func makeTornFrame(t *testing.T, plaintext []byte, accepts func(string) bool) []byte {
	t.Helper()
	frame, err := jsonl.CompressZstdFrame(plaintext)
	if err != nil {
		t.Fatal(err)
	}
	candidates := []int{
		len(frame) - 1,
		len(frame) - 4,
	}
	for _, pct := range []int{90, 75, 60, 50, 40, 25, 15, 10, 5} {
		candidates = append(candidates, len(frame)*pct/100)
	}
	for _, end := range candidates {
		if end <= 0 || end >= len(frame) {
			continue
		}
		candidate := frame[:end]
		scan, scanErr := jsonl.ScanZstdFrames(candidate, 0)
		if scanErr != nil || scan.TornStart == nil || *scan.TornStart != 0 {
			continue
		}
		decoded, _ := jsonl.DecompressZstdPrefix(candidate)
		if len(decoded) == 0 {
			continue
		}
		if accepts(string(decoded)) {
			return append([]byte(nil), candidate...)
		}
	}
	t.Fatal("test fixture could not produce the requested torn Zstandard frame")
	return nil
}

func encodeRecordLines(t *testing.T, msgs []persistence.SequencedMessage) []byte {
	t.Helper()
	tmpStore := mustStore(t, jsonl.Options{Root: t.TempDir(), Compression: jsonl.CompressionNone})
	entry := &persistence.ThreadEntry{
		SessionUUID: "s-helper",
		ThreadUUID:  "t-helper",
		SummarySeq:  msgs[0].Seq - 1,
		Messages:    msgs,
		MaxSeq:      msgs[len(msgs)-1].Seq,
	}
	if err := tmpStore.Rewrite(entry); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(tmpStore.FilePath("t-helper"))
	if err != nil {
		t.Fatal(err)
	}
	idx := bytes.IndexByte(raw, '\n')
	if idx < 0 {
		t.Fatal("missing header newline")
	}
	return raw[idx+1:]
}

func TestZstdFrameStructureScanLimitAndChecksum(t *testing.T) {
	first, err := jsonl.CompressZstdFrame([]byte("header\n"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := jsonl.CompressZstdFrame([]byte("event\n"))
	if err != nil {
		t.Fatal(err)
	}
	stream := append(append([]byte(nil), first...), second...)

	emptyScan, err := jsonl.ScanZstdFrames(nil, 0)
	if err != nil || len(emptyScan.Frames) != 0 || emptyScan.TornStart != nil {
		t.Fatalf("empty scan = (%+v, %v)", emptyScan, err)
	}

	fullScan, err := jsonl.ScanZstdFrames(stream, 0)
	if err != nil || fullScan.TornStart != nil || len(fullScan.Frames) != 2 {
		t.Fatalf("full scan = (%+v, %v)", fullScan, err)
	}
	if fullScan.Frames[0] != (jsonl.ZstdFrameRange{Start: 0, End: len(first)}) ||
		fullScan.Frames[1] != (jsonl.ZstdFrameRange{Start: len(first), End: len(stream)}) {
		t.Fatalf("unexpected frame ranges: %+v", fullScan.Frames)
	}
	if binary.LittleEndian.Uint32(first[:4]) != jsonl.ZstdMagic || binary.LittleEndian.Uint32(second[:4]) != jsonl.ZstdMagic {
		t.Fatalf("frames missing Zstd magic")
	}
	if first[4]&0x04 != 0x04 || second[4]&0x04 != 0x04 {
		t.Fatalf("frames missing checksum flag bit: first=%x second=%x", first[4], second[4])
	}

	limitedScan, err := jsonl.ScanZstdFrames(stream, 1)
	if err != nil || len(limitedScan.Frames) != 1 || limitedScan.Frames[0].End != len(first) {
		t.Fatalf("limited scan = (%+v, %v)", limitedScan, err)
	}

	plain, err := jsonl.DecompressZstdFrame(first)
	if err != nil || string(plain) != "header\n" {
		t.Fatalf("decompress first = (%q, %v)", string(plain), err)
	}

	corrupt := append([]byte(nil), first...)
	corrupt[len(corrupt)-1] ^= 0xFF
	if _, err := jsonl.DecompressZstdFrame(corrupt); err == nil {
		t.Fatal("expected checksum error on corrupted frame")
	}

	missingChecksumByte := second[:len(second)-1]
	tornScan, err := jsonl.ScanZstdFrames(missingChecksumByte, 0)
	if err != nil || len(tornScan.Frames) != 0 || tornScan.TornStart == nil || *tornScan.TornStart != 0 {
		t.Fatalf("missing checksum byte scan = (%+v, %v)", tornScan, err)
	}
}

func TestZstdFrameStructureDistinguishesIncompleteFromCorrupt(t *testing.T) {
	if scan, err := jsonl.ScanZstdFrames(zstdMagicBytes[:2], 0); err != nil || scan.TornStart == nil || *scan.TornStart != 0 {
		t.Fatalf("partial magic scan = (%+v, %v)", scan, err)
	}
	if scan, err := jsonl.ScanZstdFrames(zstdMagicBytes, 0); err != nil || scan.TornStart == nil || *scan.TornStart != 0 {
		t.Fatalf("magic only scan = (%+v, %v)", scan, err)
	}
	if _, err := jsonl.ScanZstdFrames(make([]byte, 4), 0); err == nil || !strings.Contains(err.Error(), "invalid frame magic") {
		t.Fatalf("invalid magic err = %v", err)
	}
	if _, err := jsonl.ScanZstdFrames(append(append([]byte(nil), zstdMagicBytes...), 0x08), 0); err == nil || !strings.Contains(err.Error(), "reserved frame-header bit") {
		t.Fatalf("reserved header bit err = %v", err)
	}
	if scan, err := jsonl.ScanZstdFrames(append(append([]byte(nil), zstdMagicBytes...), 0x00), 0); err != nil || scan.TornStart == nil || *scan.TornStart != 0 {
		t.Fatalf("missing window descriptor scan = (%+v, %v)", scan, err)
	}
	if scan, err := jsonl.ScanZstdFrames(append(append([]byte(nil), zstdMagicBytes...), 0x20, 0x00, 0x01, 0x00), 0); err != nil || scan.TornStart == nil || *scan.TornStart != 0 {
		t.Fatalf("partial block header scan = (%+v, %v)", scan, err)
	}
	truncatedRaw := append(append([]byte(nil), zstdMagicBytes...), 0x20, 0x00, (5<<3)|1, 0x00, 0x00, 0x01, 0x02)
	if scan, err := jsonl.ScanZstdFrames(truncatedRaw, 0); err != nil || scan.TornStart == nil || *scan.TornStart != 0 {
		t.Fatalf("truncated raw block scan = (%+v, %v)", scan, err)
	}
	reservedBlock := append(append([]byte(nil), zstdMagicBytes...), 0x20, 0x00, 0x07, 0x00, 0x00)
	if _, err := jsonl.ScanZstdFrames(reservedBlock, 0); err == nil || !strings.Contains(err.Error(), "reserved block type") {
		t.Fatalf("reserved block err = %v", err)
	}
}

func TestZstdFrameStructureHeaderVariantsRLEMultipleBlocksAndChecksums(t *testing.T) {
	for _, descriptor := range []byte{0x00, 0x21, 0x42, 0x83, 0xE3} {
		frame := emptyStructuralFrame(descriptor)
		scan, err := jsonl.ScanZstdFrames(frame, 0)
		if err != nil || scan.TornStart != nil || len(scan.Frames) != 1 || scan.Frames[0].End != len(frame) {
			t.Fatalf("descriptor 0x%x scan = (%+v, %v)", descriptor, scan, err)
		}
	}

	rle := append(append([]byte(nil), zstdMagicBytes...), 0x20, 0x01, (1<<3)|(1<<1)|1, 0x00, 0x00, 0x41)
	if scan, err := jsonl.ScanZstdFrames(rle, 0); err != nil || scan.TornStart != nil || len(scan.Frames) != 1 || scan.Frames[0].End != len(rle) {
		t.Fatalf("rle scan = (%+v, %v)", scan, err)
	}

	twoBlocks := append(append([]byte(nil), zstdMagicBytes...), 0x20, 0x00, 0, 0, 0, 1, 0, 0)
	if scan, err := jsonl.ScanZstdFrames(twoBlocks, 0); err != nil || scan.TornStart != nil || len(scan.Frames) != 1 || scan.Frames[0].End != len(twoBlocks) {
		t.Fatalf("two-block scan = (%+v, %v)", scan, err)
	}

	checksummed := emptyStructuralFrame(0x24)
	if scan, err := jsonl.ScanZstdFrames(checksummed[:len(checksummed)-1], 0); err != nil || scan.TornStart == nil || *scan.TornStart != 0 {
		t.Fatalf("checksummed minus 1 scan = (%+v, %v)", scan, err)
	}
	if scan, err := jsonl.ScanZstdFrames(checksummed, 0); err != nil || scan.TornStart != nil || len(scan.Frames) != 1 || scan.Frames[0].End != len(checksummed) {
		t.Fatalf("checksummed scan = (%+v, %v)", scan, err)
	}
}

func TestJSONLStoreZstdDefaultEncodingHeaderBatchAndAppend(t *testing.T) {
	root := t.TempDir()
	store := mustStore(t, jsonl.Options{Root: root, SyncWrites: true})
	if store.Compression() != jsonl.CompressionZstd {
		t.Fatalf("default compression = %q, want zstd", store.Compression())
	}

	emptyEntry := &persistence.ThreadEntry{SessionUUID: "s1", ThreadUUID: "empty-zstd"}
	if err := store.Rewrite(emptyEntry); err != nil {
		t.Fatal(err)
	}
	emptyPath := store.FilePath("empty-zstd")
	if !strings.HasSuffix(emptyPath, ".jsonl.zstd") {
		t.Fatalf("emptyPath = %q, want .jsonl.zstd suffix", emptyPath)
	}
	emptyRaw, err := os.ReadFile(emptyPath)
	if err != nil {
		t.Fatal(err)
	}
	emptyScan, err := jsonl.ScanZstdFrames(emptyRaw, 0)
	if err != nil || len(emptyScan.Frames) != 1 {
		t.Fatalf("empty entry frames = (%+v, %v), want 1 header frame", emptyScan, err)
	}
	loadedEmpty, err := store.Load("s1", "empty-zstd")
	if err != nil || len(loadedEmpty.Messages) != 0 {
		t.Fatalf("loaded empty = (%+v, %v)", loadedEmpty, err)
	}

	entry := makeEntry("s1", "default-zstd", "one", "two")
	if err := store.Rewrite(entry); err != nil {
		t.Fatal(err)
	}
	path := store.FilePath("default-zstd")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before[:4], zstdMagicBytes) {
		t.Fatalf("missing zstd magic in %s", path)
	}
	if _, err := os.Stat(strings.TrimSuffix(path, ".zstd")); !os.IsNotExist(err) {
		t.Fatalf("unexpected plaintext .jsonl alongside .jsonl.zstd")
	}
	if scan, err := jsonl.ScanZstdFrames(before, 0); err != nil || len(scan.Frames) != 2 {
		t.Fatalf("initial write frames = (%+v, %v), want 2 frames", scan, err)
	}

	codec := persistence.JSONMessageCodec{}
	msg3 := harness.AssistantMessage{Text: "three"}
	raw3, _ := codec.EncodeMessage(msg3)
	delta := []persistence.SequencedMessage{{Seq: 3, ID: "m-three", TimeMs: 1734000003000, RawData: raw3, Message: msg3}}
	entry.Messages = append(entry.Messages, delta...)
	entry.MaxSeq = 3
	if err := store.Append(entry, delta); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after[:len(before)], before) {
		t.Fatal("append rewrote prior frame bytes")
	}
	if scan, err := jsonl.ScanZstdFrames(after, 0); err != nil || len(scan.Frames) != 3 {
		t.Fatalf("after append frames = (%+v, %v), want 3 frames", scan, err)
	}
	reloaded, err := store.Load("s1", "default-zstd")
	if err != nil || len(reloaded.Messages) != 3 || reloaded.Messages[2].TimeMs != 1734000003000 {
		t.Fatalf("reloaded = (%+v, %v)", reloaded, err)
	}
}

func TestJSONLStoreZstdListsLargeHeaderWithoutDecodingCorruptEventFrame(t *testing.T) {
	root := t.TempDir()
	store := mustStore(t, jsonl.Options{Root: root})
	entry := makeEntry("s1", "large-header", "m1", "m2")
	entry.SummarySeq = 0
	entry.SummaryText = strings.Repeat("x", 24000)
	if err := store.Rewrite(entry); err != nil {
		t.Fatal(err)
	}
	path := store.FilePath("large-header")
	buf, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	scan, err := jsonl.ScanZstdFrames(buf, 0)
	if err != nil || len(scan.Frames) != 2 {
		t.Fatalf("scan = (%+v, %v)", scan, err)
	}
	buf[scan.Frames[1].End-1] ^= 0xFF
	if err := os.WriteFile(path, buf, 0o600); err != nil {
		t.Fatal(err)
	}

	listed, err := store.List()
	if err != nil || len(listed) != 1 || listed[0].ThreadUUID != "large-header" {
		t.Fatalf("List = (%+v, %v)", listed, err)
	}
	snap, err := store.Stat("large-header")
	if err != nil || snap.ThreadUUID != "large-header" || snap.Version != jsonl.SchemaVersion {
		t.Fatalf("Stat = (%+v, %v)", snap, err)
	}
	if _, err := store.Load("s1", "large-header"); !errors.Is(err, persistence.ErrCorruption) || !strings.Contains(err.Error(), "failed validation") {
		t.Fatalf("Load corrupt event frame err = %v", err)
	}
}

func TestJSONLStoreZstdTornTailRecoveryAndRepair(t *testing.T) {
	t.Run("recovers_complete_records_from_torn_final_frame", func(t *testing.T) {
		root := t.TempDir()
		store := mustStore(t, jsonl.Options{Root: root, SyncWrites: true})
		entry := makeEntry("s1", "recover-torn", "one", "two")
		if err := store.Rewrite(entry); err != nil {
			t.Fatal(err)
		}
		path := store.FilePath("recover-torn")
		committed, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}

		codec := persistence.JSONMessageCodec{}
		m3 := harness.UserMessage{Text: "three"}
		r3, _ := codec.EncodeMessage(m3)
		m4 := harness.AssistantMessage{Text: "four"}
		r4, _ := codec.EncodeMessage(m4)
		m5 := harness.AssistantMessage{Text: deterministicNoise(300000)}
		r5, _ := codec.EncodeMessage(m5)
		extra := []persistence.SequencedMessage{
			{Seq: 3, ID: "m-three", TimeMs: 1734000003000, RawData: r3, Message: m3},
			{Seq: 4, ID: "m-four", TimeMs: 1734000004000, RawData: r4, Message: m4},
			{Seq: 5, ID: "m-five", TimeMs: 1734000005000, RawData: r5, Message: m5},
		}
		plainExtra := encodeRecordLines(t, extra)
		torn := makeTornFrame(t, plainExtra, func(decoded string) bool {
			return strings.Count(decoded, "\n") >= 2 && !strings.HasSuffix(decoded, "\n")
		})
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write(torn)
		_ = f.Close()

		loaded, err := store.Load("s1", "recover-torn")
		if err != nil || len(loaded.Messages) != 4 || loaded.MaxSeq != 4 {
			t.Fatalf("loaded = (%+v, %v), want 4 recovered messages", loaded, err)
		}
		repaired, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(repaired[:len(committed)], committed) {
			t.Fatal("repair altered committed prefix bytes")
		}
		if scan, err := jsonl.ScanZstdFrames(repaired, 0); err != nil || scan.TornStart != nil {
			t.Fatalf("repaired scan = (%+v, %v)", scan, err)
		}

		m5Clean := harness.AssistantMessage{Text: "five-clean"}
		r5Clean, _ := codec.EncodeMessage(m5Clean)
		nextDelta := []persistence.SequencedMessage{{Seq: 5, ID: "m-five-clean", TimeMs: 1734000005000, RawData: r5Clean, Message: m5Clean}}
		loaded.Messages = append(loaded.Messages, nextDelta...)
		loaded.MaxSeq = 5
		if err := store.Append(loaded, nextDelta); err != nil {
			t.Fatal(err)
		}
		finalLoaded, err := store.Load("s1", "recover-torn")
		if err != nil || len(finalLoaded.Messages) != 5 || finalLoaded.MaxSeq != 5 {
			t.Fatalf("finalLoaded = (%+v, %v)", finalLoaded, err)
		}
	})

	t.Run("drops_frame_torn_in_magic_header", func(t *testing.T) {
		root := t.TempDir()
		store := mustStore(t, jsonl.Options{Root: root})
		entry := makeEntry("s1", "partial-magic", "one", "two")
		if err := store.Rewrite(entry); err != nil {
			t.Fatal(err)
		}
		path := store.FilePath("partial-magic")
		committed, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write(zstdMagicBytes[:2])
		_ = f.Close()

		loaded, err := store.Load("s1", "partial-magic")
		if err != nil || len(loaded.Messages) != 2 || loaded.MaxSeq != 2 {
			t.Fatalf("loaded = (%+v, %v)", loaded, err)
		}
		repaired, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(repaired, committed) {
			t.Fatalf("expected file truncated back to committed prefix")
		}
	})

	t.Run("recovers_final_frame_torn_at_checksum_byte_in_full", func(t *testing.T) {
		root := t.TempDir()
		store := mustStore(t, jsonl.Options{Root: root})
		entry := makeEntry("s1", "partial-checksum", "one", "two")
		if err := store.Rewrite(entry); err != nil {
			t.Fatal(err)
		}
		path := store.FilePath("partial-checksum")
		committed, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		codec := persistence.JSONMessageCodec{}
		m3 := harness.UserMessage{Text: "three"}
		r3, _ := codec.EncodeMessage(m3)
		m4 := harness.AssistantMessage{Text: "four"}
		r4, _ := codec.EncodeMessage(m4)
		extra := []persistence.SequencedMessage{
			{Seq: 3, ID: "m-three", TimeMs: 1734000003000, RawData: r3, Message: m3},
			{Seq: 4, ID: "m-four", TimeMs: 1734000004000, RawData: r4, Message: m4},
		}
		frame, err := jsonl.CompressZstdFrame(encodeRecordLines(t, extra))
		if err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write(frame[:len(frame)-1])
		_ = f.Close()

		loaded, err := store.Load("s1", "partial-checksum")
		if err != nil || len(loaded.Messages) != 4 || loaded.MaxSeq != 4 {
			t.Fatalf("loaded = (%+v, %v), want 4 messages", loaded, err)
		}
		repaired, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(repaired[:len(committed)], committed) {
			t.Fatal("repair altered committed bytes")
		}
		decoded := decodeAllFrames(t, repaired)
		if !strings.Contains(string(decoded), `"m-four"`) {
			t.Fatalf("repaired stream missing recovered record: %s", string(decoded))
		}
	})

	t.Run("rejects_complete_frame_containing_torn_jsonl_record", func(t *testing.T) {
		root := t.TempDir()
		store := mustStore(t, jsonl.Options{Root: root})
		entry := makeEntry("s1", "complete-bad-jsonl", "one")
		if err := store.Rewrite(entry); err != nil {
			t.Fatal(err)
		}
		badFrame, err := jsonl.CompressZstdFrame([]byte(`{"seq":2,"id":"broken"`))
		if err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(store.FilePath("complete-bad-jsonl"), os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write(badFrame)
		_ = f.Close()

		if _, err := store.Load("s1", "complete-bad-jsonl"); !errors.Is(err, persistence.ErrCorruption) || !strings.Contains(err.Error(), "complete frame") {
			t.Fatalf("Load complete torn jsonl frame err = %v", err)
		}
	})
}

func TestJSONLStoreZstdHeaderValidationAndDiscoveryFiltering(t *testing.T) {
	root := t.TempDir()
	store := mustStore(t, jsonl.Options{Root: root})

	writeRaw := func(tid string, data []byte) {
		p := store.FilePath(tid)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeRaw("empty-file", nil)
	writeRaw("partial-only", zstdMagicBytes)
	emptyFrame, _ := jsonl.CompressZstdFrame(nil)
	writeRaw("empty-header", emptyFrame)
	twoLines, _ := jsonl.CompressZstdFrame([]byte(
		`{"v":3,"session_uuid":"s1","thread_uuid":"two-lines","summary_seq":0}` + "\n" +
			`{"seq":1,"id":"m1","time":1,"crc":1,"raw":{}}` + "\n",
	))
	writeRaw("two-lines", twoLines)
	corruptHeader, _ := jsonl.CompressZstdFrame([]byte(`{"v":3,"session_uuid":"s1","thread_uuid":"bad-checksum","summary_seq":0}` + "\n"))
	corruptHeader[len(corruptHeader)-1] ^= 0xFF
	writeRaw("bad-checksum", corruptHeader)

	listed, err := store.List()
	if err != nil || len(listed) != 0 {
		t.Fatalf("List with only unreadable headers = (%+v, %v), want empty", listed, err)
	}

	if _, err := store.Load("s1", "empty-file"); !errors.Is(err, persistence.ErrCorruption) {
		t.Fatalf("empty-file Load err = %v", err)
	}
	if _, err := store.Load("s1", "partial-only"); !errors.Is(err, persistence.ErrCorruption) || !strings.Contains(err.Error(), "empty or header-less") {
		t.Fatalf("partial-only Load err = %v", err)
	}
	if _, err := store.Load("s1", "empty-header"); !errors.Is(err, persistence.ErrCorruption) || !strings.Contains(err.Error(), "first frame is not exactly one header line") {
		t.Fatalf("empty-header Load err = %v", err)
	}
	if _, err := store.Load("s1", "two-lines"); !errors.Is(err, persistence.ErrCorruption) || !strings.Contains(err.Error(), "first frame is not exactly one header line") {
		t.Fatalf("two-lines Load err = %v", err)
	}
	if _, err := store.Stat("bad-checksum"); !errors.Is(err, persistence.ErrCorruption) || !strings.Contains(err.Error(), "header frame failed validation") {
		t.Fatalf("bad-checksum Stat err = %v", err)
	}
	if _, err := store.Load("s1", "bad-checksum"); !errors.Is(err, persistence.ErrCorruption) || !strings.Contains(err.Error(), "header frame failed validation") {
		t.Fatalf("bad-checksum Load err = %v", err)
	}

	futureFrame, _ := jsonl.CompressZstdFrame([]byte(`{"v":99,"session_uuid":"s1","thread_uuid":"future-zstd","summary_seq":0}` + "\n"))
	writeRaw("future-zstd", futureFrame)
	if _, err := store.Load("s1", "future-zstd"); !errors.Is(err, persistence.ErrFormatUnsupported) {
		t.Fatalf("future-zstd Load err = %v, want ErrFormatUnsupported", err)
	}
	if _, err := os.Stat(store.FilePath("future-zstd")); err != nil {
		t.Fatalf("future-zstd must not be deleted on ErrFormatUnsupported: %v", err)
	}
	if _, err := store.Stat("future-zstd"); !errors.Is(err, persistence.ErrFormatUnsupported) {
		t.Fatalf("future-zstd Stat err = %v, want ErrFormatUnsupported", err)
	}
}

func TestJSONLStoreEncodingSelectionRejectsOppositeRootsInBothDirections(t *testing.T) {
	if _, err := jsonl.New(jsonl.Options{Root: t.TempDir(), Compression: jsonl.Compression("gzip")}); err == nil {
		t.Fatal("expected error for unsupported compression")
	}

	rawRoot := t.TempDir()
	rawStore := mustStore(t, jsonl.Options{Root: rawRoot, Compression: jsonl.CompressionNone})
	if err := rawStore.Rewrite(makeEntry("s1", "raw-log", "hello")); err != nil {
		t.Fatal(err)
	}
	zstdOnRaw := mustStore(t, jsonl.Options{Root: rawRoot})
	if _, err := zstdOnRaw.List(); !errors.Is(err, persistence.ErrEncodingMismatch) {
		t.Fatalf("zstd List on raw root err = %v, want ErrEncodingMismatch", err)
	}
	if _, err := zstdOnRaw.Load("s1", "raw-log"); !errors.Is(err, persistence.ErrEncodingMismatch) {
		t.Fatalf("zstd Load on raw root err = %v, want ErrEncodingMismatch", err)
	}
	if _, err := zstdOnRaw.Stat("raw-log"); !errors.Is(err, persistence.ErrEncodingMismatch) {
		t.Fatalf("zstd Stat on raw root err = %v, want ErrEncodingMismatch", err)
	}
	if err := zstdOnRaw.Rewrite(makeEntry("s1", "raw-log", "overwrite")); !errors.Is(err, persistence.ErrEncodingMismatch) {
		t.Fatalf("zstd Rewrite on raw root err = %v, want ErrEncodingMismatch", err)
	}
	if _, err := os.Stat(zstdOnRaw.FilePath("raw-log")); !os.IsNotExist(err) {
		t.Fatal("zstd Rewrite must not materialize .jsonl.zstd when .jsonl exists")
	}

	zstdRoot := t.TempDir()
	zstdStore := mustStore(t, jsonl.Options{Root: zstdRoot})
	if err := zstdStore.Rewrite(makeEntry("s1", "zstd-log", "hello")); err != nil {
		t.Fatal(err)
	}
	rawOnZstd := mustStore(t, jsonl.Options{Root: zstdRoot, Compression: jsonl.CompressionNone})
	if _, err := rawOnZstd.List(); !errors.Is(err, persistence.ErrEncodingMismatch) {
		t.Fatalf("raw List on zstd root err = %v, want ErrEncodingMismatch", err)
	}
	if _, err := rawOnZstd.Load("s1", "zstd-log"); !errors.Is(err, persistence.ErrEncodingMismatch) {
		t.Fatalf("raw Load on zstd root err = %v, want ErrEncodingMismatch", err)
	}
	if _, err := rawOnZstd.Stat("zstd-log"); !errors.Is(err, persistence.ErrEncodingMismatch) {
		t.Fatalf("raw Stat on zstd root err = %v, want ErrEncodingMismatch", err)
	}
	if err := rawOnZstd.Rewrite(makeEntry("s1", "zstd-log", "overwrite")); !errors.Is(err, persistence.ErrEncodingMismatch) {
		t.Fatalf("raw Rewrite on zstd root err = %v, want ErrEncodingMismatch", err)
	}
}

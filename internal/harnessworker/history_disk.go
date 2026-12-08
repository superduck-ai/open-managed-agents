package harnessworker

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const (
	diskSchemaVersion   = 2
	defaultDiskMaxBytes = 2 << 30
	defaultDiskMaxAge   = 72 * time.Hour
	maxDiskLineBytes    = 16 << 20
)

type diskHeaderLine struct {
	Version        int               `json:"v"`
	SessionUUID    string            `json:"session_uuid"`
	ThreadUUID     string            `json:"thread_uuid"`
	SummarySeq     int64             `json:"summary_seq"`
	Summary        string            `json:"summary,omitempty"`
	AncestorLoaded bool              `json:"ancestor_loaded"`
	Ancestors      []json.RawMessage `json:"ancestors,omitempty"`
}

type diskRecordLine struct {
	Seq int64           `json:"seq"`
	ID  string          `json:"id"`
	CRC uint32          `json:"crc"`
	Raw json.RawMessage `json:"raw"`
}

type diskLedgerEntry struct {
	path      string
	size      int64
	updatedAt time.Time
}

type diskHistoryStore struct {
	root     string
	maxBytes int64
	maxAge   time.Duration

	mu         sync.Mutex
	totalBytes int64
	entries    map[string]diskLedgerEntry
}

func newDiskHistoryStore(root string, maxBytes int64, maxAge time.Duration) (*diskHistoryStore, error) {
	if root == "" {
		return nil, nil
	}
	if maxBytes <= 0 {
		maxBytes = defaultDiskMaxBytes
	}
	if maxAge <= 0 {
		maxAge = defaultDiskMaxAge
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	store := &diskHistoryStore{
		root:     root,
		maxBytes: maxBytes,
		maxAge:   maxAge,
		entries:  make(map[string]diskLedgerEntry),
	}
	store.scanExisting()
	return store, nil
}

func (d *diskHistoryStore) filePath(threadUUID string) string {
	bucket := "00"
	cleaned := strings.ToLower(threadUUID)
	if len(cleaned) >= 2 {
		bucket = cleaned[:2]
	}
	return filepath.Join(d.root, bucket, threadUUID+".jsonl")
}

func (d *diskHistoryStore) scanExisting() {
	cutoff := time.Now().Add(-d.maxAge)
	_ = filepath.WalkDir(d.root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		name := entry.Name()
		if strings.Contains(name, ".tmp.") {
			_ = os.Remove(path)
			return nil
		}
		if !strings.HasSuffix(name, ".jsonl") {
			return nil
		}
		info, statErr := entry.Info()
		if statErr != nil {
			return nil
		}
		if info.ModTime().Before(cutoff) || (d.maxBytes > 0 && info.Size() > d.maxBytes) {
			_ = os.Remove(path)
			return nil
		}
		threadUUID := strings.TrimSuffix(name, ".jsonl")
		d.entries[threadUUID] = diskLedgerEntry{
			path:      path,
			size:      info.Size(),
			updatedAt: info.ModTime(),
		}
		d.totalBytes += info.Size()
		return nil
	})
	d.mu.Lock()
	d.evictOverflowLocked("")
	d.mu.Unlock()
}

func (d *diskHistoryStore) Load(sessionUUID, threadUUID string) (*cachedThreadEntry, bool) {
	if d == nil {
		return nil, false
	}
	path := d.filePath(threadUUID)
	file, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	info, statErr := file.Stat()
	entry, validOffset, _, ok := readDiskEntry(file, sessionUUID, threadUUID)
	_ = file.Close()
	if !ok || statErr != nil {
		d.Delete(threadUUID)
		return nil, false
	}
	diskSize := info.Size()
	if validOffset < diskSize {
		if err := os.Truncate(path, validOffset); err == nil {
			d.recordSize(threadUUID, path, validOffset)
		} else {
			d.Delete(threadUUID)
		}
	} else {
		d.touch(threadUUID, path, diskSize)
	}
	return entry, true
}

func readDiskEntry(r io.Reader, sessionUUID, threadUUID string) (*cachedThreadEntry, int64, int64, bool) {
	reader := bufio.NewReaderSize(r, 64<<10)
	headerBytes, complete, err := readBoundedLine(reader)
	if err != nil || !complete {
		return nil, 0, int64(len(headerBytes)), false
	}
	var header diskHeaderLine
	if json.Unmarshal(headerBytes, &header) != nil {
		return nil, 0, int64(len(headerBytes)), false
	}
	if header.Version != diskSchemaVersion || header.SessionUUID != sessionUUID || header.ThreadUUID != threadUUID || header.SummarySeq < 0 {
		return nil, 0, int64(len(headerBytes)), false
	}
	ancestors, ancestorStrings, ok := decodeRawMessages(header.Ancestors)
	if !ok {
		return nil, 0, int64(len(headerBytes)), false
	}
	var summaryDigest string
	if header.SummarySeq > 0 {
		summaryDigest = db.HarnessSummaryDigest(header.Summary)
	}
	entry := &cachedThreadEntry{
		sessionUUID:    sessionUUID,
		threadUUID:     threadUUID,
		summarySeq:     header.SummarySeq,
		summaryText:    header.Summary,
		summaryDigest:  summaryDigest,
		ancestorLoaded: header.AncestorLoaded,
		ancestorPrefix: ancestors,
		ancestorRaw:    ancestorStrings,
		messageIDs:     make(map[string]struct{}),
		maxSeq:         header.SummarySeq,
	}
	validOffset := int64(len(headerBytes))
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
		msg, parseOK := parseDiskRecord(line, expectedSeq)
		if !parseOK {
			break
		}
		entry.messages = append(entry.messages, msg)
		entry.messageIDs[msg.ID] = struct{}{}
		entry.maxSeq = msg.Seq
		expectedSeq++
		validOffset = totalOffset
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	entry.recomputeBytes()
	return entry, validOffset, totalOffset, true
}

func readBoundedLine(reader *bufio.Reader) ([]byte, bool, error) {
	var buf bytes.Buffer
	for {
		chunk, err := reader.ReadSlice('\n')
		if len(chunk) > 0 {
			if buf.Len()+len(chunk) > maxDiskLineBytes {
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

func decodeRawMessages(rawList []json.RawMessage) ([]cloudharness.Message, []string, bool) {
	if len(rawList) == 0 {
		return nil, nil, true
	}
	out := make([]cloudharness.Message, 0, len(rawList))
	strs := make([]string, 0, len(rawList))
	for _, raw := range rawList {
		msg, err := db.DecodeHarnessConversationMessageBytes(raw)
		if err != nil {
			return nil, nil, false
		}
		out = append(out, msg)
		strs = append(strs, string(raw))
	}
	return out, strs, true
}

func parseDiskRecord(line []byte, expectedSeq int64) (db.HarnessSequencedMessage, bool) {
	seq, id, crc, rawBytes, ok := scanCanonicalDiskRecord(line)
	if !ok {
		var rec diskRecordLine
		if json.Unmarshal(line, &rec) != nil {
			return db.HarnessSequencedMessage{}, false
		}
		seq, id, crc, rawBytes = rec.Seq, rec.ID, rec.CRC, bytes.TrimSpace(rec.Raw)
	}
	if seq != expectedSeq || id == "" || len(rawBytes) == 0 {
		return db.HarnessSequencedMessage{}, false
	}
	if recordChecksumBytes(seq, id, rawBytes) != crc {
		return db.HarnessSequencedMessage{}, false
	}
	msg, err := db.DecodeHarnessConversationMessageBytes(rawBytes)
	if err != nil {
		return db.HarnessSequencedMessage{}, false
	}
	return db.HarnessSequencedMessage{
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

func recordChecksumBytes(seq int64, id string, raw []byte) uint32 {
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

func encodeDiskRecord(msg db.HarnessSequencedMessage) ([]byte, error) {
	raw := msg.RawData
	if raw == "" {
		encoded, err := db.EncodeHarnessConversationMessage(msg.Message)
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
	crc := recordChecksumBytes(msg.Seq, msg.ID, rawBytes)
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

func (d *diskHistoryStore) Rewrite(entry *cachedThreadEntry) error {
	if d == nil || entry == nil {
		return nil
	}
	path := d.filePath(entry.threadUUID)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, entry.threadUUID+".jsonl.tmp.*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	written, writeErr := writeFullDiskEntry(tmp, entry)
	closeErr := tmp.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(tmpPath)
		return cmpErr(writeErr, closeErr)
	}
	if d.maxBytes > 0 && written > d.maxBytes {
		_ = os.Remove(tmpPath)
		d.Delete(entry.threadUUID)
		return nil
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	d.recordSize(entry.threadUUID, path, written)
	return nil
}

func writeFullDiskEntry(w io.Writer, entry *cachedThreadEntry) (int64, error) {
	bw := bufio.NewWriterSize(w, 64<<10)
	var ancestors []json.RawMessage
	if len(entry.ancestorRaw) > 0 {
		ancestors = make([]json.RawMessage, 0, len(entry.ancestorRaw))
		for _, a := range entry.ancestorRaw {
			b, err := singleLineRawJSON(a)
			if err != nil {
				return 0, err
			}
			ancestors = append(ancestors, b)
		}
	}
	header := diskHeaderLine{
		Version:        diskSchemaVersion,
		SessionUUID:    entry.sessionUUID,
		ThreadUUID:     entry.threadUUID,
		SummarySeq:     entry.summarySeq,
		Summary:        entry.summaryText,
		AncestorLoaded: entry.ancestorLoaded,
		Ancestors:      ancestors,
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
	for _, msg := range entry.messages {
		rLine, err := encodeDiskRecord(msg)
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

func (d *diskHistoryStore) Append(entry *cachedThreadEntry, delta []db.HarnessSequencedMessage) error {
	if d == nil || entry == nil || len(delta) == 0 {
		return nil
	}
	path := d.filePath(entry.threadUUID)
	info, err := os.Stat(path)
	if err != nil {
		return d.Rewrite(entry)
	}
	d.mu.Lock()
	recorded, hasRecorded := d.entries[entry.threadUUID]
	d.mu.Unlock()
	if !hasRecorded || info.Size() != recorded.size {
		return d.Rewrite(entry)
	}
	var buf bytes.Buffer
	for _, msg := range delta {
		line, encErr := encodeDiskRecord(msg)
		if encErr != nil {
			return encErr
		}
		buf.Write(line)
	}
	if d.maxBytes > 0 && info.Size()+int64(buf.Len()) > d.maxBytes {
		d.Delete(entry.threadUUID)
		return nil
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return d.Rewrite(entry)
	}
	n, writeErr := file.Write(buf.Bytes())
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		return d.Rewrite(entry)
	}
	d.recordSize(entry.threadUUID, path, info.Size()+int64(n))
	return nil
}

func (d *diskHistoryStore) Touch(threadUUID string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if cur, ok := d.entries[threadUUID]; ok {
		cur.updatedAt = time.Now()
		d.entries[threadUUID] = cur
	}
}

func (d *diskHistoryStore) usage() (int, int64) {
	if d == nil {
		return 0, 0
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.entries), d.totalBytes
}

func (d *diskHistoryStore) Delete(threadUUID string) {
	if d == nil {
		return
	}
	path := d.filePath(threadUUID)
	_ = os.Remove(path)
	d.mu.Lock()
	defer d.mu.Unlock()
	if prev, ok := d.entries[threadUUID]; ok {
		d.totalBytes -= prev.size
		if d.totalBytes < 0 {
			d.totalBytes = 0
		}
		delete(d.entries, threadUUID)
	}
}

func (d *diskHistoryStore) touch(threadUUID, path string, size int64) {
	d.recordSize(threadUUID, path, size)
}

func (d *diskHistoryStore) recordSize(threadUUID, path string, size int64) {
	if d.maxBytes > 0 && size > d.maxBytes {
		_ = os.Remove(path)
		d.mu.Lock()
		if prev, ok := d.entries[threadUUID]; ok {
			d.totalBytes -= prev.size
			if d.totalBytes < 0 {
				d.totalBytes = 0
			}
			delete(d.entries, threadUUID)
		}
		d.mu.Unlock()
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if prev, ok := d.entries[threadUUID]; ok {
		d.totalBytes -= prev.size
	}
	d.entries[threadUUID] = diskLedgerEntry{
		path:      path,
		size:      size,
		updatedAt: time.Now(),
	}
	d.totalBytes += size
	d.evictOverflowLocked(threadUUID)
}

func (d *diskHistoryStore) evictOverflowLocked(protectedThreadUUID string) {
	if d.totalBytes <= d.maxBytes && len(d.entries) == 0 {
		return
	}
	cutoff := time.Now().Add(-d.maxAge)
	for tid, item := range d.entries {
		if tid == protectedThreadUUID {
			continue
		}
		if item.updatedAt.Before(cutoff) {
			_ = os.Remove(item.path)
			d.totalBytes -= item.size
			delete(d.entries, tid)
		}
	}
	if d.totalBytes <= d.maxBytes {
		return
	}
	type candidate struct {
		threadUUID string
		entry      diskLedgerEntry
	}
	candidates := make([]candidate, 0, len(d.entries))
	for tid, item := range d.entries {
		if tid == protectedThreadUUID {
			continue
		}
		candidates = append(candidates, candidate{threadUUID: tid, entry: item})
	}
	slices.SortFunc(candidates, func(a, b candidate) int {
		return a.entry.updatedAt.Compare(b.entry.updatedAt)
	})
	for _, cand := range candidates {
		if d.totalBytes <= d.maxBytes {
			break
		}
		_ = os.Remove(cand.entry.path)
		d.totalBytes -= cand.entry.size
		delete(d.entries, cand.threadUUID)
	}
	if d.totalBytes < 0 {
		d.totalBytes = 0
	}
}

func cmpErr(first, second error) error {
	if first != nil {
		return first
	}
	if second != nil {
		return second
	}
	return fmt.Errorf("unknown disk cache write failure")
}

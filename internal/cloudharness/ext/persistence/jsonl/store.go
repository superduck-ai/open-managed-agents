package jsonl

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
)

type Options struct {
	Root        string
	MaxBytes    int64
	MaxAge      time.Duration
	SyncWrites  bool
	LockWrites  bool
	Compression Compression
	Codec       persistence.MessageCodec
}

type ledgerEntry struct {
	path      string
	size      int64
	updatedAt time.Time
}

type Store struct {
	root        string
	maxBytes    int64
	maxAge      time.Duration
	syncWrites  bool
	compression Compression
	codec       persistence.MessageCodec
	lock        *dirLock

	mu         sync.Mutex
	closed     bool
	totalBytes int64
	entries    map[string]ledgerEntry
}

var _ persistence.LocalLogStore = (*Store)(nil)

func New(opts Options) (*Store, error) {
	if opts.Root == "" {
		return nil, nil
	}
	compression, err := ResolveCompression(opts.Compression)
	if err != nil {
		return nil, err
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	maxAge := opts.MaxAge
	if maxAge <= 0 {
		maxAge = DefaultMaxAge
	}
	codec := opts.Codec
	if codec == nil {
		codec = persistence.JSONMessageCodec{}
	}
	if err := os.MkdirAll(opts.Root, 0o700); err != nil {
		return nil, err
	}
	var lock *dirLock
	if opts.LockWrites {
		acquired, err := acquireDirLock(opts.Root)
		if err != nil {
			return nil, err
		}
		lock = acquired
	}
	store := &Store{
		root:        opts.Root,
		maxBytes:    maxBytes,
		maxAge:      maxAge,
		syncWrites:  opts.SyncWrites,
		compression: compression,
		codec:       codec,
		lock:        lock,
		entries:     make(map[string]ledgerEntry),
	}
	store.scanExisting()
	return store, nil
}

func (s *Store) Compression() Compression {
	if s == nil {
		return CompressionZstd
	}
	return s.compression
}

func (s *Store) FilePath(threadUUID string) string {
	encoded := EncodeThreadFilename(threadUUID)
	return filepath.Join(s.root, bucketForEncoded(encoded), encoded+LogSuffix(s.compression))
}

func (s *Store) oppositeFilePath(threadUUID string) string {
	encoded := EncodeThreadFilename(threadUUID)
	return filepath.Join(s.root, bucketForEncoded(encoded), encoded+LogSuffix(oppositeCompression(s.compression)))
}

func (s *Store) checkOppositeArtifact(threadUUID string) error {
	oppPath := s.oppositeFilePath(threadUUID)
	if _, err := os.Stat(oppPath); err == nil {
		oppSuffix := LogSuffix(oppositeCompression(s.compression))
		return fmt.Errorf("%w: root configured for compression %q, but thread %q uses %s", persistence.ErrEncodingMismatch, s.compression, threadUUID, oppSuffix)
	}
	return nil
}

func (s *Store) scanExisting() {
	cutoff := time.Now().Add(-s.maxAge)
	suffix := LogSuffix(s.compression)
	_ = filepath.WalkDir(s.root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		name := entry.Name()
		if strings.Contains(name, ".tmp.") {
			_ = os.Remove(path)
			return nil
		}
		if !strings.HasSuffix(name, suffix) {
			return nil
		}
		info, statErr := entry.Info()
		if statErr != nil {
			return nil
		}
		if info.ModTime().Before(cutoff) || (s.maxBytes > 0 && info.Size() > s.maxBytes) {
			_ = os.Remove(path)
			return nil
		}
		encoded := strings.TrimSuffix(name, suffix)
		threadUUID, ok := DecodeThreadFilename(encoded)
		if !ok {
			return nil
		}
		s.entries[threadUUID] = ledgerEntry{
			path:      path,
			size:      info.Size(),
			updatedAt: info.ModTime(),
		}
		s.totalBytes += info.Size()
		return nil
	})
	s.mu.Lock()
	s.evictOverflowLocked("")
	s.mu.Unlock()
}

func (s *Store) Load(sessionUUID, threadUUID string) (*persistence.ThreadEntry, error) {
	if s == nil {
		return nil, persistence.ErrNotFound
	}
	if s.isClosed() {
		return nil, persistence.ErrHandleClosed
	}
	if err := s.checkOppositeArtifact(threadUUID); err != nil {
		return nil, err
	}
	path := s.FilePath(threadUUID)
	if s.compression == CompressionZstd {
		return s.loadZstd(sessionUUID, threadUUID, path)
	}
	return s.loadPlain(sessionUUID, threadUUID, path)
}

func (s *Store) loadPlain(sessionUUID, threadUUID, path string) (*persistence.ThreadEntry, error) {
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, persistence.ErrNotFound
		}
		return nil, err
	}
	info, statErr := file.Stat()
	entry, validOffset, _, readErr := readDiskEntry(file, s.codec, sessionUUID, threadUUID, path)
	_ = file.Close()
	if readErr != nil {
		if errors.Is(readErr, persistence.ErrFormatUnsupported) {
			return nil, readErr
		}
		s.Delete(threadUUID)
		return nil, readErr
	}
	if statErr != nil {
		s.Delete(threadUUID)
		return nil, statErr
	}
	diskSize := info.Size()
	if validOffset < diskSize {
		if err := os.Truncate(path, validOffset); err == nil {
			s.recordSize(threadUUID, path, validOffset)
		} else {
			s.Delete(threadUUID)
		}
	} else {
		s.recordSize(threadUUID, path, diskSize)
	}
	return entry, nil
}

func (s *Store) loadZstd(sessionUUID, threadUUID, path string) (*persistence.ThreadEntry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, persistence.ErrNotFound
		}
		return nil, err
	}
	entry, committedEnd, recovered, readErr := readZstdDiskEntry(data, s.codec, sessionUUID, threadUUID, path)
	if readErr != nil {
		if errors.Is(readErr, persistence.ErrFormatUnsupported) {
			return nil, readErr
		}
		s.Delete(threadUUID)
		return nil, readErr
	}
	if committedEnd < len(data) {
		if repairedSize, repairErr := s.repairZstdTail(path, int64(committedEnd), recovered); repairErr == nil {
			s.recordSize(threadUUID, path, repairedSize)
		} else {
			s.Delete(threadUUID)
		}
		return entry, nil
	}
	s.recordSize(threadUUID, path, int64(len(data)))
	return entry, nil
}

func (s *Store) repairZstdTail(path string, committedEnd int64, recovered []persistence.SequencedEntry) (int64, error) {
	if err := os.Truncate(path, committedEnd); err != nil {
		return 0, err
	}
	if len(recovered) == 0 {
		return committedEnd, nil
	}
	var batch bytes.Buffer
	for _, msg := range recovered {
		line, err := encodeDiskRecord(s.codec, msg)
		if err != nil {
			return 0, err
		}
		batch.Write(line)
	}
	frame, err := CompressZstdFrame(batch.Bytes())
	if err != nil {
		return 0, err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 0, err
	}
	n, writeErr := file.Write(frame)
	var syncErr error
	if writeErr == nil && s.syncWrites {
		syncErr = file.Sync()
	}
	closeErr := file.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		_ = os.Truncate(path, committedEnd)
		return 0, firstErr(writeErr, syncErr, closeErr)
	}
	return committedEnd + int64(n), nil
}

func (s *Store) Stat(threadUUID string) (persistence.Snapshot, error) {
	if s == nil {
		return persistence.Snapshot{}, persistence.ErrNotFound
	}
	if s.isClosed() {
		return persistence.Snapshot{}, persistence.ErrHandleClosed
	}
	if err := s.checkOppositeArtifact(threadUUID); err != nil {
		return persistence.Snapshot{}, err
	}
	path := s.FilePath(threadUUID)
	return s.statPath(path, threadUUID)
}

func (s *Store) statPath(path, threadUUID string) (persistence.Snapshot, error) {
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return persistence.Snapshot{}, persistence.ErrNotFound
		}
		return persistence.Snapshot{}, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return persistence.Snapshot{}, err
	}
	var header diskHeaderLine
	if s.compression == CompressionZstd {
		frame, frameErr := readFirstZstdFrameFromFile(file, threadUUID, path)
		if frameErr != nil {
			return persistence.Snapshot{}, frameErr
		}
		header, err = readZstdHeaderLine(frame, threadUUID, path)
	} else {
		header, _, err = readHeaderLine(bufio.NewReaderSize(file, 8<<10), threadUUID, path)
	}
	if err != nil {
		return persistence.Snapshot{}, err
	}
	return persistence.Snapshot{
		SessionUUID:         header.SessionUUID,
		ThreadUUID:          header.ThreadUUID,
		Version:             header.Version,
		CheckpointSeq:       header.CheckpointSeq,
		CompactedThroughSeq: header.CompactedThroughSeq,
		SizeBytes:           info.Size(),
		Path:                path,
		ModTime:             info.ModTime(),
	}, nil
}

func (s *Store) List() ([]persistence.Snapshot, error) {
	if s == nil {
		return nil, nil
	}
	if s.isClosed() {
		return nil, persistence.ErrHandleClosed
	}
	suffix := LogSuffix(s.compression)
	oppSuffix := LogSuffix(oppositeCompression(s.compression))
	var snapshots []persistence.Snapshot
	err := filepath.WalkDir(s.root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return nil
		}
		name := entry.Name()
		if strings.Contains(name, ".tmp.") {
			return nil
		}
		if strings.HasSuffix(name, oppSuffix) {
			return fmt.Errorf("%w: root configured for compression %q, found %s artifact %s", persistence.ErrEncodingMismatch, s.compression, oppSuffix, name)
		}
		if !strings.HasSuffix(name, suffix) {
			return nil
		}
		encoded := strings.TrimSuffix(name, suffix)
		threadUUID, ok := DecodeThreadFilename(encoded)
		if !ok {
			return nil
		}
		snap, statErr := s.statPath(path, threadUUID)
		if statErr != nil {
			return nil
		}
		snapshots = append(snapshots, snap)
		return nil
	})
	return snapshots, err
}

func (s *Store) Rewrite(entry *persistence.ThreadEntry) error {
	if s == nil || entry == nil {
		return nil
	}
	if s.isClosed() {
		return persistence.ErrHandleClosed
	}
	if err := s.checkOppositeArtifact(entry.ThreadUUID); err != nil {
		return err
	}
	path := s.FilePath(entry.ThreadUUID)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	encoded := EncodeThreadFilename(entry.ThreadUUID)
	tmp, err := os.CreateTemp(dir, encoded+LogSuffix(s.compression)+".tmp.*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	var written int64
	var writeErr error
	if s.compression == CompressionZstd {
		written, writeErr = writeFullZstdDiskEntry(tmp, s.codec, entry)
	} else {
		written, writeErr = writeFullDiskEntry(tmp, s.codec, entry)
	}
	var syncErr error
	if writeErr == nil && s.syncWrites {
		syncErr = tmp.Sync()
	}
	closeErr := tmp.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		_ = os.Remove(tmpPath)
		return firstErr(writeErr, syncErr, closeErr)
	}
	if s.maxBytes > 0 && written > s.maxBytes {
		_ = os.Remove(tmpPath)
		s.Delete(entry.ThreadUUID)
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
	s.recordSize(entry.ThreadUUID, path, written)
	return nil
}

func (s *Store) Append(entry *persistence.ThreadEntry, delta []persistence.SequencedEntry) error {
	if s == nil || entry == nil || len(delta) == 0 {
		return nil
	}
	if s.isClosed() {
		return persistence.ErrHandleClosed
	}
	if err := s.checkOppositeArtifact(entry.ThreadUUID); err != nil {
		return err
	}
	path := s.FilePath(entry.ThreadUUID)
	info, err := os.Stat(path)
	if err != nil {
		return s.Rewrite(entry)
	}
	s.mu.Lock()
	recorded, hasRecorded := s.entries[entry.ThreadUUID]
	s.mu.Unlock()
	if !hasRecorded || info.Size() != recorded.size {
		return s.Rewrite(entry)
	}
	var buf bytes.Buffer
	for _, msg := range delta {
		line, encErr := encodeDiskRecord(s.codec, msg)
		if encErr != nil {
			return encErr
		}
		buf.Write(line)
	}
	payload := buf.Bytes()
	if s.compression == CompressionZstd {
		frame, compErr := CompressZstdFrame(payload)
		if compErr != nil {
			return compErr
		}
		payload = frame
	}
	if s.maxBytes > 0 && info.Size()+int64(len(payload)) > s.maxBytes {
		s.Delete(entry.ThreadUUID)
		return nil
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return s.Rewrite(entry)
	}
	n, writeErr := file.Write(payload)
	var syncErr error
	if writeErr == nil && s.syncWrites {
		syncErr = file.Sync()
	}
	closeErr := file.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		_ = os.Truncate(path, info.Size())
		return s.Rewrite(entry)
	}
	s.recordSize(entry.ThreadUUID, path, info.Size()+int64(n))
	return nil
}

func (s *Store) Touch(threadUUID string) {
	if s == nil || s.isClosed() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.entries[threadUUID]; ok {
		cur.updatedAt = time.Now()
		s.entries[threadUUID] = cur
	}
}

func (s *Store) Usage() (int, int64) {
	if s == nil {
		return 0, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries), s.totalBytes
}

func (s *Store) Delete(threadUUID string) {
	if s == nil {
		return
	}
	path := s.FilePath(threadUUID)
	_ = os.Remove(path)
	s.mu.Lock()
	defer s.mu.Unlock()
	if prev, ok := s.entries[threadUUID]; ok {
		s.totalBytes -= prev.size
		if s.totalBytes < 0 {
			s.totalBytes = 0
		}
		delete(s.entries, threadUUID)
	}
}

func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	lock := s.lock
	s.lock = nil
	s.mu.Unlock()
	return lock.release()
}

func (s *Store) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *Store) recordSize(threadUUID, path string, size int64) {
	if s.maxBytes > 0 && size > s.maxBytes {
		_ = os.Remove(path)
		s.mu.Lock()
		if prev, ok := s.entries[threadUUID]; ok {
			s.totalBytes -= prev.size
			if s.totalBytes < 0 {
				s.totalBytes = 0
			}
			delete(s.entries, threadUUID)
		}
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if prev, ok := s.entries[threadUUID]; ok {
		s.totalBytes -= prev.size
	}
	s.entries[threadUUID] = ledgerEntry{
		path:      path,
		size:      size,
		updatedAt: time.Now(),
	}
	s.totalBytes += size
	s.evictOverflowLocked(threadUUID)
}

func (s *Store) evictOverflowLocked(protectedThreadUUID string) {
	if s.totalBytes <= s.maxBytes && len(s.entries) == 0 {
		return
	}
	cutoff := time.Now().Add(-s.maxAge)
	for tid, item := range s.entries {
		if tid == protectedThreadUUID {
			continue
		}
		if item.updatedAt.Before(cutoff) {
			_ = os.Remove(item.path)
			s.totalBytes -= item.size
			delete(s.entries, tid)
		}
	}
	if s.totalBytes <= s.maxBytes {
		return
	}
	type candidate struct {
		threadUUID string
		entry      ledgerEntry
	}
	candidates := make([]candidate, 0, len(s.entries))
	for tid, item := range s.entries {
		if tid == protectedThreadUUID {
			continue
		}
		candidates = append(candidates, candidate{threadUUID: tid, entry: item})
	}
	slices.SortFunc(candidates, func(a, b candidate) int {
		return a.entry.updatedAt.Compare(b.entry.updatedAt)
	})
	for _, cand := range candidates {
		if s.totalBytes <= s.maxBytes {
			break
		}
		_ = os.Remove(cand.entry.path)
		s.totalBytes -= cand.entry.size
		delete(s.entries, cand.threadUUID)
	}
	if s.totalBytes < 0 {
		s.totalBytes = 0
	}
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return fmt.Errorf("unknown disk cache write failure")
}

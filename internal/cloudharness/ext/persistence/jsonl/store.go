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
	Root       string
	MaxBytes   int64
	MaxAge     time.Duration
	SyncWrites bool
	LockWrites bool
	Codec      persistence.MessageCodec
}

type ledgerEntry struct {
	path      string
	size      int64
	updatedAt time.Time
}

type Store struct {
	root       string
	maxBytes   int64
	maxAge     time.Duration
	syncWrites bool
	codec      persistence.MessageCodec
	lock       *dirLock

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
		root:       opts.Root,
		maxBytes:   maxBytes,
		maxAge:     maxAge,
		syncWrites: opts.SyncWrites,
		codec:      codec,
		lock:       lock,
		entries:    make(map[string]ledgerEntry),
	}
	store.scanExisting()
	return store, nil
}

func (s *Store) FilePath(threadUUID string) string {
	encoded := EncodeThreadFilename(threadUUID)
	return filepath.Join(s.root, bucketForEncoded(encoded), encoded+".jsonl")
}

func (s *Store) scanExisting() {
	cutoff := time.Now().Add(-s.maxAge)
	_ = filepath.WalkDir(s.root, func(path string, entry fs.DirEntry, err error) error {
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
		if info.ModTime().Before(cutoff) || (s.maxBytes > 0 && info.Size() > s.maxBytes) {
			_ = os.Remove(path)
			return nil
		}
		encoded := strings.TrimSuffix(name, ".jsonl")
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
	path := s.FilePath(threadUUID)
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

func (s *Store) Stat(threadUUID string) (persistence.Snapshot, error) {
	if s == nil {
		return persistence.Snapshot{}, persistence.ErrNotFound
	}
	if s.isClosed() {
		return persistence.Snapshot{}, persistence.ErrHandleClosed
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
	header, _, err := readHeaderLine(bufio.NewReaderSize(file, 8<<10), threadUUID, path)
	if err != nil {
		return persistence.Snapshot{}, err
	}
	return persistence.Snapshot{
		SessionUUID: header.SessionUUID,
		ThreadUUID:  header.ThreadUUID,
		Version:     header.Version,
		SummarySeq:  header.SummarySeq,
		SizeBytes:   info.Size(),
		Path:        path,
		ModTime:     info.ModTime(),
	}, nil
}

func (s *Store) List() ([]persistence.Snapshot, error) {
	if s == nil {
		return nil, nil
	}
	if s.isClosed() {
		return nil, persistence.ErrHandleClosed
	}
	var snapshots []persistence.Snapshot
	err := filepath.WalkDir(s.root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return nil
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".jsonl") || strings.Contains(name, ".tmp.") {
			return nil
		}
		encoded := strings.TrimSuffix(name, ".jsonl")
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
	path := s.FilePath(entry.ThreadUUID)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	encoded := EncodeThreadFilename(entry.ThreadUUID)
	tmp, err := os.CreateTemp(dir, encoded+".jsonl.tmp.*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	written, writeErr := writeFullDiskEntry(tmp, s.codec, entry)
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

func (s *Store) Append(entry *persistence.ThreadEntry, delta []persistence.SequencedMessage) error {
	if s == nil || entry == nil || len(delta) == 0 {
		return nil
	}
	if s.isClosed() {
		return persistence.ErrHandleClosed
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
	if s.maxBytes > 0 && info.Size()+int64(buf.Len()) > s.maxBytes {
		s.Delete(entry.ThreadUUID)
		return nil
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return s.Rewrite(entry)
	}
	n, writeErr := file.Write(buf.Bytes())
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

//go:build unix

package jsonl

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
)

const lockFilename = "store.lock"

type dirLock struct {
	file *os.File
}

func acquireDirLock(root string) (*dirLock, error) {
	lockPath := filepath.Join(root, lockFilename)
	for range 3 {
		file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, err
		}
		if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			_ = file.Close()
			if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
				return nil, persistence.ErrAlreadyOwned
			}
			return nil, err
		}
		heldInfo, heldErr := file.Stat()
		pathInfo, pathErr := os.Stat(lockPath)
		if heldErr == nil && pathErr == nil && sameFileInode(heldInfo, pathInfo) {
			return &dirLock{file: file}, nil
		}
		_ = file.Close()
	}
	return nil, persistence.ErrAlreadyOwned
}

func sameFileInode(left, right os.FileInfo) bool {
	ls, lok := left.Sys().(*syscall.Stat_t)
	rs, rok := right.Sys().(*syscall.Stat_t)
	if !lok || !rok {
		return os.SameFile(left, right)
	}
	return ls.Dev == rs.Dev && ls.Ino == rs.Ino
}

func (l *dirLock) release() error {
	if l == nil || l.file == nil {
		return nil
	}
	file := l.file
	l.file = nil
	_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	return file.Close()
}

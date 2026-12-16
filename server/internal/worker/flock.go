package worker

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

var ErrWriterLockHeld = errors.New("payments single-writer lock already held by another process")

// WriterLock holds an exclusive non-blocking OS file lock (flock LOCK_EX|LOCK_NB)
// guaranteeing at most one cmd/payments process writes wallet transactions at a time (C8).
type WriterLock struct {
	mu   sync.Mutex
	file *os.File
	path string
}

func AcquireWriterLock(lockPath string) (*WriterLock, error) {
	if lockPath == "" {
		lockPath = ".local/payments.lock"
	}
	lockPath = filepath.Clean(lockPath)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, fmt.Errorf("create lock dir: %w", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 G703 -- operator-configured payments single-writer lock path
	if err != nil {
		return nil, fmt.Errorf("open lock file %s: %w", lockPath, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrWriterLockHeld
		}
		return nil, fmt.Errorf("flock %s: %w", lockPath, err)
	}
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = fmt.Fprintf(f, "pid=%d\n", os.Getpid())
	return &WriterLock{file: f, path: lockPath}, nil
}

func (l *WriterLock) Release() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	err := l.file.Close()
	l.file = nil
	return err
}

package runtime

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const sandboxLockDir = ".locks"

func (m *Manager) lockPath(id string) string {
	return filepath.Join(m.root, sandboxLockDir, safeID(id)+".lock")
}

func (m *Manager) depCacheLockPath(cacheKey string) string {
	sum := sha256.Sum256([]byte(cacheKey))
	return filepath.Join(m.root, sandboxLockDir, fmt.Sprintf("dep-%x.lock", sum[:16]))
}

func (m *Manager) acquireLock(ctx context.Context, id string) (*os.File, error) {
	return m.acquireLockMode(ctx, id, false)
}

func (m *Manager) acquireSharedLock(ctx context.Context, id string) (*os.File, error) {
	return m.acquireLockMode(ctx, id, true)
}

func (m *Manager) acquireLockMode(ctx context.Context, id string, shared bool) (*os.File, error) {
	return m.acquirePathLock(ctx, m.lockPath(id), shared)
}

func (m *Manager) acquireDepCacheLock(ctx context.Context, cacheKey string, shared bool) (*os.File, error) {
	return m.acquirePathLock(ctx, m.depCacheLockPath(cacheKey), shared)
}

func (m *Manager) acquirePathLock(ctx context.Context, lockPath string, shared bool) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, err
	}
	var f *os.File
	closeFile := func() {
		if f != nil {
			_ = f.Close()
			f = nil
		}
	}
	defer closeFile()
	mode := syscall.LOCK_EX
	if shared {
		mode = syscall.LOCK_SH
	}
	for {
		if f == nil {
			var err error
			f, err = os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				return nil, err
			}
		}
		if err := flock(ctx, f, mode); err != nil {
			return nil, err
		}
		openedInfo, statErr := f.Stat()
		pathInfo, pathErr := os.Stat(lockPath)
		if statErr == nil && pathErr == nil && os.SameFile(openedInfo, pathInfo) {
			held := f
			f = nil
			return held, nil
		}
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		closeFile()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
}

func flockExclusive(ctx context.Context, f *os.File) error {
	return flock(ctx, f, syscall.LOCK_EX)
}

func flock(ctx context.Context, f *os.File, mode int) error {
	for {
		err := syscall.Flock(int(f.Fd()), mode|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EAGAIN {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func unlockFile(f *os.File) error {
	if f == nil {
		return nil
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return f.Close()
}

func (m *Manager) workspaceInUse(name string) bool {
	if m == nil || name == "" || name == sandboxLockDir {
		return false
	}
	path := m.lockPath(name)
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return true
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

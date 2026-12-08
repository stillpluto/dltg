package lock

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestFileLockAcquireAndRelease(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "state", "session.lock")

	l1, err := Acquire(lockPath)
	if err != nil {
		t.Fatalf("first Acquire failed: %v", err)
	}

	if _, err := Acquire(lockPath); !errors.Is(err, ErrAlreadyLocked) {
		t.Fatalf("expected ErrAlreadyLocked on second Acquire, got: %v", err)
	}

	if err := l1.Release(); err != nil {
		t.Fatalf("Release failed: %v", err)
	}
	// 幂等二次释放
	if err := l1.Release(); err != nil {
		t.Fatalf("second Release failed: %v", err)
	}

	l2, err := Acquire(lockPath)
	if err != nil {
		t.Fatalf("Acquire after Release failed: %v", err)
	}
	if err := l2.Release(); err != nil {
		t.Fatalf("l2 Release failed: %v", err)
	}
}

package fileutil

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A lock that cannot be removed is reported and stays whole. Without its
// lock.pid it would block everybody for an hour, also after this process.
func TestAcquirePIDLockChecked_FailedReleaseKeepsTheLock(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can rename inside a read-only-mode directory")
	}
	parent := t.TempDir()
	lockDir := filepath.Join(parent, "dot.lock")
	release, err := AcquirePIDLockChecked(lockDir, LockOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
	for _, mode := range []os.FileMode{0o555, 0} {
		if err := os.Chmod(parent, mode); err != nil {
			t.Fatal(err)
		}
		if err := release(); !errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), "end this process") {
			t.Errorf("mode %o: release = %v", mode, err)
		}
		if err := os.Chmod(parent, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := AcquirePIDLockChecked(lockDir, LockOptions{}); !errors.Is(err, ErrLockHeld) {
			t.Errorf("mode %o: second lock = %v", mode, err)
		}
		if data, err := os.ReadFile(filepath.Join(lockDir, "lock.pid")); err != nil || string(data) != strconv.Itoa(os.Getpid()) {
			t.Errorf("mode %o: lock.pid = %q, %v", mode, data, err)
		}
	}
	// With the access back it goes, and a second release finds nothing to do.
	for range 2 {
		if err := release(); err != nil {
			t.Error(err)
		}
	}
	if left, err := os.ReadDir(parent); err != nil || len(left) != 0 {
		t.Errorf("left behind: %v, %v", left, err)
	}
}

package fileutil

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// atStep runs act when an acquirer reaches step. Calls add up.
func atStep(t *testing.T, step string, act func() error) {
	t.Helper()
	previous := lockStep
	t.Cleanup(func() { lockStep = previous })
	lockStep = func(at string) {
		previous(at)
		if at != step {
			return
		}
		if err := act(); err != nil {
			t.Errorf("at %q: %v", step, err)
		}
	}
}

// loopPID makes every read of lock.pid fail with ELOOP. It stands for any
// failure that says nothing about the owner, such as no free descriptor.
func loopPID(lockDir string) error {
	pidFile := filepath.Join(lockDir, "lock.pid")
	if err := os.Remove(pidFile); err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.Symlink("lock.pid", pidFile)
}

func TestPreviewLock(t *testing.T) {
	t.Run("released before first check", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "sync.lock")
		release, err := AcquirePIDLock(dir, LockOptions{})
		if err != nil {
			t.Fatal(err)
		}
		atStep(t, "exists", func() error {
			release()
			return nil
		})
		done, err := AcquirePIDLock(dir, LockOptions{PreserveStale: true})
		if err != nil {
			t.Fatal(err)
		}
		defer done()
		pid, err := os.ReadFile(filepath.Join(dir, "lock.pid"))
		if err != nil || string(pid) != strconv.Itoa(os.Getpid()) {
			t.Fatalf("preview did not acquire the released lock: pid %q, err %v", pid, err)
		}
	})
	t.Run("new owner before second check", func(t *testing.T) {
		dir := deadLock(t)
		pid := filepath.Join(dir, "lock.pid")
		live := strconv.Itoa(os.Getpid())
		atStep(t, "judged", func() error { return os.WriteFile(pid, []byte(live), 0o644) })
		if _, err := AcquirePIDLock(dir, LockOptions{PreserveStale: true}); !errors.Is(err, ErrLockHeld) {
			t.Fatalf("want a live lock, got %v", err)
		}
		if got, err := os.ReadFile(pid); err != nil || string(got) != live {
			t.Fatalf("replacement owner changed: %q, %v", got, err)
		}
	})
	t.Run("read error during second check", func(t *testing.T) {
		dir := deadLock(t)
		atStep(t, "probed", func() error { return loopPID(dir) })
		_, err := AcquirePIDLock(dir, LockOptions{PreserveStale: true})
		if !errors.Is(err, syscall.ELOOP) || !errors.Is(err, ErrLockOwner) || errors.Is(err, ErrLockHeld) {
			t.Fatalf("want the read error, got %v", err)
		}
	})
}

func TestAcquirePIDLock_InitialReadError(t *testing.T) {
	dir := deadLock(t)
	if err := loopPID(dir); err != nil {
		t.Fatal(err)
	}
	if PIDLockIsHeld(dir) || PIDLockIsStale(dir) {
		t.Error("a failed PID read must leave the owner unknown")
	}
	release, err := AcquirePIDLock(dir, LockOptions{})
	if err == nil {
		release()
		t.Fatal("acquired a lock whose owner could not be checked")
	}
	if errors.Is(err, ErrLockHeld) || !errors.Is(err, syscall.ELOOP) {
		t.Errorf("want the read error, got %v", err)
	}
	if !strings.Contains(err.Error(), filepath.Join(dir, "lock.pid")) || !strings.Contains(err.Error(), "retry") {
		t.Errorf("missing PID path or recovery step: %v", err)
	}
}

// TestAcquirePIDLock_TakeoverReadErrorIsNotLockHeld: a lock.pid that cannot be
// read for a reason of this process or machine tells nothing about the owner.
// Read as a missing one it would make a young dead lock look held.
func TestAcquirePIDLock_TakeoverReadErrorIsNotLockHeld(t *testing.T) {
	for name, c := range map[string]struct {
		step string
		old  bool
	}{
		"first read, young lock": {step: "judged"},
		"first read, old lock":   {step: "judged", old: true},
		"second read":            {step: "probed"},
	} {
		t.Run(name, func(t *testing.T) {
			lockDir := deadLock(t)
			atStep(t, c.step, func() error {
				if err := loopPID(lockDir); err != nil || !c.old {
					return err
				}
				at := time.Now().Add(-2 * pidlessStaleAfter)
				return os.Chtimes(lockDir, at, at)
			})
			before, err := os.Stat(lockDir)
			if err != nil {
				t.Fatal(err)
			}
			release, err := AcquirePIDLock(lockDir, LockOptions{})
			if err == nil {
				release()
				t.Fatal("the lock was taken over without a judgement")
			}
			if errors.Is(err, ErrLockHeld) || !errors.Is(err, syscall.ELOOP) {
				t.Errorf("err = %v, want the read error and not ErrLockHeld", err)
			}
			if !errors.Is(err, ErrLockOwner) || !strings.Contains(err.Error(), "stale lock "+lockDir+":") ||
				!strings.Contains(err.Error(), "check that lock.pid is a readable file, then retry") {
				t.Errorf("err = %v, want the lock and the next step", err)
			}
			after, err := os.Stat(lockDir)
			if err != nil || !os.SameFile(before, after) {
				t.Errorf("the lock was replaced (stat: %v)", err)
			}
			if _, err := os.Lstat(filepath.Join(lockDir, "lock.pid")); err != nil {
				t.Errorf("the lock was changed: %v", err)
			}
		})
	}
}

// TestAcquirePIDLock_TakeoverReadErrorKeepsPermissionAndMissing: the failures
// that do describe the lock keep their meaning when only the takeover meets
// them.
func TestAcquirePIDLock_TakeoverReadErrorKeepsPermissionAndMissing(t *testing.T) {
	for name, act := range map[string]func(lockDir string) error{
		"missing": func(lockDir string) error { return os.Remove(filepath.Join(lockDir, "lock.pid")) },
		"no permission": func(lockDir string) error {
			return os.Chmod(filepath.Join(lockDir, "lock.pid"), 0)
		},
		"no directory": func(lockDir string) error {
			if err := os.RemoveAll(lockDir); err != nil {
				return err
			}
			return os.WriteFile(lockDir, nil, 0o644)
		},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "no permission" && os.Geteuid() == 0 {
				t.Skip("root reads every file")
			}
			lockDir := deadLock(t)
			atStep(t, "judged", func() error { return act(lockDir) })
			if _, err := AcquirePIDLock(lockDir, LockOptions{}); !errors.Is(err, ErrLockHeld) {
				t.Errorf("err = %v, want ErrLockHeld for a young lock", err)
			}
		})
	}
}

// TestAcquirePIDLock_TakeoverCreateErrorHasANextStep: the lock is gone and
// cannot be made again.
func TestAcquirePIDLock_TakeoverCreateErrorHasANextStep(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes in every directory")
	}
	lockDir := deadLock(t)
	parent := filepath.Dir(lockDir)
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
	// Gone before the second judgement, so that no rename comes first.
	atStep(t, "judged", func() error { return os.RemoveAll(lockDir) })
	atStep(t, "rejudged", func() error { return os.Chmod(parent, 0o555) })
	_, err := AcquirePIDLock(lockDir, LockOptions{})
	if err == nil || errors.Is(err, ErrLockHeld) || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("err = %v, want the permission error and not ErrLockHeld", err)
	}
	for _, want := range []string{lockDir, "free space", "write access on " + parent, "run the command again"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %q in it", err, want)
		}
	}
}

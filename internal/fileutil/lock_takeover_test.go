package fileutil

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// deadLock leaves a lock directory of a process that no longer exists.
func deadLock(t *testing.T) string {
	t.Helper()
	lockDir := filepath.Join(t.TempDir(), "sync.lock")
	if err := os.Mkdir(lockDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lockDir, "lock.pid"), []byte("99999999\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return lockDir
}

// TestAcquirePIDLock_StaleTakeoverHasOneHolder: nobody releases before every
// contender has its answer, so a second success is a second holder.
func TestAcquirePIDLock_StaleTakeoverHasOneHolder(t *testing.T) {
	for range 50 {
		lockDir := deadLock(t)
		const contenders = 16
		start := make(chan struct{})
		releases, errs := make([]func(), contenders), make([]error, contenders)
		var wg sync.WaitGroup
		for i := range contenders {
			wg.Go(func() {
				<-start
				releases[i], errs[i] = AcquirePIDLock(lockDir, LockOptions{})
			})
		}
		close(start)
		wg.Wait()
		holders := 0
		for i, err := range errs {
			switch {
			case err == nil:
				holders++
				defer releases[i]()
			case !errors.Is(err, ErrLockHeld):
				t.Errorf("contender err = %v, want ErrLockHeld", err)
			}
		}
		if holders != 1 {
			t.Fatalf("%d holders of one lock, want 1", holders)
		}
	}
}

// TestAcquirePIDLock_EmptyPIDCountsAsMissing: a dot version that wrote
// lock.pid in place could leave it empty for a moment.
func TestAcquirePIDLock_EmptyPIDCountsAsMissing(t *testing.T) {
	lockDir := filepath.Join(t.TempDir(), "sync.lock")
	if err := os.Mkdir(lockDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lockDir, "lock.pid"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := AcquirePIDLock(lockDir, LockOptions{}); !errors.Is(err, ErrLockHeld) {
		t.Fatalf("fresh lock with an empty lock.pid: err = %v, want ErrLockHeld", err)
	}
	old := time.Now().Add(-2 * pidlessStaleAfter)
	if err := os.Chtimes(lockDir, old, old); err != nil {
		t.Fatal(err)
	}
	release, err := AcquirePIDLock(lockDir, LockOptions{})
	if err != nil {
		t.Fatalf("lock with an empty lock.pid past the limit: %v", err)
	}
	release()
}

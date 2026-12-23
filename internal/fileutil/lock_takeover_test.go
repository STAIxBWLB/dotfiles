package fileutil

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// stopAt makes the first acquirer that reaches step wait. The test receives
// from reached when it is there and closes resume to let it go on.
func stopAt(t *testing.T, step string) (reached, resume chan struct{}) {
	t.Helper()
	reached, resume = make(chan struct{}), make(chan struct{})
	var once sync.Once
	previous := lockStep
	lockStep = func(at string) {
		if at != step {
			return
		}
		first := false
		once.Do(func() { first = true })
		if first {
			close(reached)
			<-resume
		}
	}
	t.Cleanup(func() { lockStep = previous })
	return reached, resume
}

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

// TestAcquirePIDLock_StaleTakeoverKeepsTheNewLock: a contender that judged the
// dead lock before another one took it over must not move the new lock away.
func TestAcquirePIDLock_StaleTakeoverKeepsTheNewLock(t *testing.T) {
	lockDir := deadLock(t)
	reached, resume := stopAt(t, "judged")
	late := make(chan error, 1)
	go func() {
		_, err := AcquirePIDLock(lockDir, LockOptions{Label: "probe"})
		late <- err
	}()
	<-reached

	release, err := AcquirePIDLock(lockDir, LockOptions{})
	if err != nil {
		t.Fatalf("take over the dead lock: %v", err)
	}
	defer release()
	held, err := os.Stat(lockDir)
	if err != nil {
		t.Fatal(err)
	}

	close(resume)
	if err := <-late; !errors.Is(err, ErrLockHeld) || !strings.HasPrefix(err.Error(), "probe (lock: ") {
		t.Errorf("late contender err = %v, want the normal refusal", err)
	}
	now, err := os.Stat(lockDir)
	if err != nil || !os.SameFile(held, now) {
		t.Errorf("the lock of the first contender was replaced (stat: %v)", err)
	}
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

// TestAcquirePIDLock_TakeoverLeavesALockThatCameBetween: owners release and
// first acquisitions come without the takeover flock. A lock that appears
// while the takeover still judges the previous one must stay.
func TestAcquirePIDLock_TakeoverLeavesALockThatCameBetween(t *testing.T) {
	for name, steps := range map[string]struct{ gone, acquired string }{
		"after the previous lock was seen to be gone":  {"judged", "rejudged"},
		"after the previous owner was seen to be dead": {"probed", "probed"},
	} {
		t.Run(name, func(t *testing.T) {
			lockDir := deadLock(t)
			previous := lockStep
			t.Cleanup(func() { lockStep = previous })
			var held os.FileInfo
			lockStep = func(at string) {
				if at == steps.gone {
					if err := os.RemoveAll(lockDir); err != nil {
						t.Error(err)
					}
				}
				if at == steps.acquired {
					release, err := AcquirePIDLock(lockDir, LockOptions{})
					if err != nil {
						t.Errorf("acquisition between: %v", err)
						return
					}
					t.Cleanup(release)
					if held, err = os.Stat(lockDir); err != nil {
						t.Error(err)
					}
				}
			}
			if _, err := AcquirePIDLock(lockDir, LockOptions{}); !errors.Is(err, ErrLockHeld) {
				t.Errorf("takeover err = %v, want ErrLockHeld", err)
			}
			now, err := os.Stat(lockDir)
			if err != nil || held == nil || !os.SameFile(held, now) {
				t.Errorf("the lock that came between was replaced (stat: %v)", err)
			}
		})
	}
}

// TestAcquirePIDLock_TakeoverOfAReleasedLock: a lock that is gone by the
// second judgement is free.
func TestAcquirePIDLock_TakeoverOfAReleasedLock(t *testing.T) {
	lockDir := deadLock(t)
	previous := lockStep
	t.Cleanup(func() { lockStep = previous })
	lockStep = func(at string) {
		if at == "judged" {
			if err := os.RemoveAll(lockDir); err != nil {
				t.Error(err)
			}
		}
	}
	release, err := AcquirePIDLock(lockDir, LockOptions{})
	if err != nil {
		t.Fatalf("lock that was released meanwhile: %v", err)
	}
	release()
}

// TestAcquirePIDLock_HeldBeforeThePIDIsInPlace: a lock whose owner has not
// recorded its process ID yet is held.
func TestAcquirePIDLock_HeldBeforeThePIDIsInPlace(t *testing.T) {
	lockDir := filepath.Join(t.TempDir(), "sync.lock")
	reached, resume := stopAt(t, "publish")
	type result struct {
		release func()
		err     error
	}
	first := make(chan result, 1)
	go func() {
		release, err := AcquirePIDLock(lockDir, LockOptions{})
		first <- result{release, err}
	}()
	<-reached
	if data, err := os.ReadFile(filepath.Join(lockDir, "lock.pid")); !os.IsNotExist(err) {
		t.Errorf("lock.pid = %q (%v) before the process ID is in place, want no file", data, err)
	}
	if _, err := AcquirePIDLock(lockDir, LockOptions{}); !errors.Is(err, ErrLockHeld) {
		t.Errorf("contender err = %v, want ErrLockHeld", err)
	}
	close(resume)
	got := <-first
	if got.err != nil {
		t.Fatalf("first acquisition: %v", got.err)
	}
	defer got.release()
	if PIDLockIsStale(lockDir) {
		t.Error("the lock of the first acquisition reads as stale")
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

// TestAcquirePIDLock_BusyTakeoverIsNotLockHeld: a takeover that cannot start
// is a failure, never contention, and leaves the stale lock alone.
func TestAcquirePIDLock_BusyTakeoverIsNotLockHeld(t *testing.T) {
	lockDir := deadLock(t)
	unlock, err := flockDir(filepath.Dir(lockDir), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	wait := lockTakeoverWait
	lockTakeoverWait = 30 * time.Millisecond
	t.Cleanup(func() { lockTakeoverWait = wait })

	_, err = AcquirePIDLock(lockDir, LockOptions{})
	if err == nil || errors.Is(err, ErrLockHeld) {
		t.Fatalf("err = %v, want a failure that is not ErrLockHeld", err)
	}
	if !strings.Contains(err.Error(), lockDir) || !strings.Contains(err.Error(), "run the command again") {
		t.Errorf("err = %v, want the lock and the next step", err)
	}
	if !PIDLockIsStale(lockDir) {
		t.Error("the stale lock was changed")
	}
}

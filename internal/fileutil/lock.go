package fileutil

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// pidlessStaleAfter bounds how long a lock directory without a readable
// lock.pid is honored before it is considered abandoned. It covers four
// cases with one conservative horizon:
//   - the brief window between os.Mkdir(lockDir) and writeLockPID in a live
//     acquirer (TOCTOU during acquisition),
//   - an empty lock.pid, which dot versions that wrote the file in place
//     leave for a moment in the same window,
//   - bare-directory locks created by pre-pid dot versions, which may belong
//     to a still-running legacy sync (must not be reclaimed after seconds),
//   - lock.pid files this user cannot read (e.g. left root-owned by a sudo
//     run), which previously blocked every future sync forever.
//
// ponytail: syncs longer than this horizon can still be raced by a reclaim;
// shrink only with a handshake that upgrades legacy locks in place.
const pidlessStaleAfter = time.Hour

// defaultLockLabel is the noun every refusal carried before locks had
// labels. LockOptions.Label falls back to it so the syncer's
// operator-visible wording does not move.
const defaultLockLabel = "another sync is running"

// ErrLockHeld marks a refusal caused by contention: the lock is held by
// someone else and the caller may reasonably back off. Match it with
// errors.Is. A failure to create the lock parent or to write the pid file
// deliberately does NOT carry it, so a caller that treats contention as a
// quiet no-op cannot swallow a real failure the same way.
var ErrLockHeld = errors.New("lock held")

// ErrStaleLock stops a preview from discarding an abandoned lock.
var ErrStaleLock = errors.New("only a real run can take over the stale lock")

// ErrLockOwner means a read failed before the owner could be determined.
var ErrLockOwner = errors.New("cannot check the lock owner")

// LockOptions tunes one AcquirePIDLock call. The zero value reclaims stale locks.
type LockOptions struct {
	// Label names the holder in the refusal message, in the repo's
	// labeled-error shape: name first, the observed value in parentheses.
	// The zero value falls back to "another sync is running".
	Label string

	// StaleAfter bounds how long a lock directory with no readable lock.pid
	// is honored before it is treated as abandoned. It governs pid-less
	// locks only: a lock whose pid points at a live process is held no
	// matter how short this is. The zero value falls back to the
	// package-level one-hour horizon.
	StaleAfter time.Duration

	// PreserveStale stops a preview before it can replace a stale lock.
	PreserveStale bool
}

// lockHeldError is the contention refusal. It unwraps to ErrLockHeld so a
// caller can classify it, while Error() keeps the exact wording the
// operator already knows.
type lockHeldError struct {
	label   string
	lockDir string
}

func (e *lockHeldError) Error() string { return fmt.Sprintf("%s (lock: %s)", e.label, e.lockDir) }
func (e *lockHeldError) Unwrap() error { return ErrLockHeld }

// lockStep lets a test act after Mkdir finds a lock ("exists"), after it
// judges a lock stale ("judged"), before it confirms that judgement ("probed"),
// after that judgement ("rejudged"), and before its own process ID is in place
// ("publish").
var lockStep = func(string) {}

// AcquirePIDLock creates a directory lock with a lock.pid file inside.
//
// The directory create (os.Mkdir) is the atomic gate: the process that
// creates lockDir owns the lock and immediately records its pid. On EEXIST,
// the existing lock is inspected against opts.StaleAfter — a lock whose pid
// points at a dead process (or whose pid file has been missing past that
// window) is reclaimed by one contender, see takeOverPIDLock.
//
// The returned release does not report a lock that it could not remove, see
// AcquirePIDLockChecked.
func AcquirePIDLock(lockDir string, opts LockOptions) (func(), error) {
	if err := acquirePIDLock(lockDir, opts); err != nil {
		return nil, err
	}
	return func() { _ = os.RemoveAll(lockDir) }, nil
}

// AcquirePIDLockChecked is AcquirePIDLock for a caller that must know when its
// lock stays behind. A release that fails leaves the lock whole, with its
// lock.pid: others are refused while this process lives, and the next acquirer
// takes the lock over once it has ended.
func AcquirePIDLockChecked(lockDir string, opts LockOptions) (func() error, error) {
	if err := acquirePIDLock(lockDir, opts); err != nil {
		return nil, err
	}
	// Only a failed release may be retried. Once the rename succeeds the
	// path can belong to another owner, even in this process.
	var mu sync.Mutex
	released := false
	return func() error {
		mu.Lock()
		defer mu.Unlock()
		if released {
			return nil
		}
		err := releasePIDLock(lockDir)
		released = err == nil
		return err
	}, nil
}

// releasePIDLock moves the lock aside in one step before it removes it.
// Removing it in place could delete lock.pid and then fail on the directory,
// and a lock without a process ID blocks everybody until it is old.
func releasePIDLock(lockDir string) error {
	// The stale takeover name may have been populated since acquisition.
	// Reserve a private destination that no future takeover will consult.
	parent := filepath.Dir(lockDir)
	staging, err := os.MkdirTemp(parent, ".lock-release-")
	if err == nil {
		defer func() { _ = os.Remove(staging) }()
		moved := filepath.Join(staging, "lock")
		err = os.Rename(lockDir, moved)
		if err == nil {
			// The lock is free. Remove only our PID file, even when the
			// directory can be searched and written but not listed.
			_ = os.Remove(filepath.Join(moved, "lock.pid"))
			_ = os.Remove(moved)
		}
	}
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("releasing lock %s: %w (restore write access on %s and end this process; the next run then takes the lock over)", lockDir, err, parent)
	}
	return nil
}

// lockTrash is where this process moves a stale lock during takeover.
func lockTrash(lockDir string) string {
	return fmt.Sprintf("%s.stale.%d", lockDir, os.Getpid())
}

func acquirePIDLock(lockDir string, opts LockOptions) error {
	label := opts.Label
	if label == "" {
		label = defaultLockLabel
	}
	if err := os.MkdirAll(filepath.Dir(lockDir), 0755); err != nil {
		return fmt.Errorf("preparing lock parent: %w", err)
	}
	if err := os.Mkdir(lockDir, 0755); err != nil {
		if !os.IsExist(err) {
			return fmt.Errorf("creating lock: %w", err)
		}
		lockStep("exists")
		stale, err := pidLockIsStale(lockDir, opts.StaleAfter)
		if err != nil {
			return err
		}
		if !stale {
			return &lockHeldError{label: label, lockDir: lockDir}
		}
		lockStep("judged")
		if !opts.PreserveStale {
			return takeOverPIDLock(lockDir, label, opts.StaleAfter)
		}
		// A release after Mkdir can look like a stale lock. A preview
		// never moves a lock aside, so only try an atomic create.
		stale, err = judgeLockInPlace(lockDir, opts.StaleAfter)
		if err != nil {
			return err
		}
		if stale {
			return fmt.Errorf("%w at %s", ErrStaleLock, lockDir)
		}
		return createPIDLock(lockDir, label)
	}
	return publishPIDLock(lockDir)
}

// lockTakeoverWait bounds the wait for another takeover in the same parent
// directory. A takeover is a few file operations.
var lockTakeoverWait = 5 * time.Second

// takeOverPIDLock replaces a lock that was judged stale. Takeovers under one
// parent directory run one at a time: the judgement and the rename are two
// steps, and a contender that acts on an old judgement would move away the
// lock a faster one has just created. So the lock is judged again here, under
// a flock on the parent. The flock needs no file of its own and ends with the
// process, so a dead holder blocks nobody.
func takeOverPIDLock(lockDir, label string, staleAfter time.Duration) error {
	unlock, err := flockDir(filepath.Dir(lockDir), lockTakeoverWait)
	if err != nil {
		return fmt.Errorf("reclaiming stale lock %s: %w (run the command again; if it still fails and no other dot process is running, remove that lock directory)", lockDir, err)
	}
	defer unlock()
	stale, err := judgeLockInPlace(lockDir, staleAfter)
	if err != nil {
		return fmt.Errorf("reclaiming stale lock %s: %w", lockDir, err)
	}
	lockStep("rejudged")
	if !stale {
		// Held again or gone. Mkdir decides which.
		return createPIDLock(lockDir, label)
	}
	// Rename the stale dir aside, so that lockDir is never half removed. This
	// is still the dir that was judged: other takeovers wait for the flock, a
	// first acquisition fails while it exists, and its owner is dead. The one
	// owner that can be alive has recorded no pid for longer than the limit,
	// see pidlessStaleAfter.
	trash := lockTrash(lockDir)
	// A leftover trash dir from an earlier run that shared this pid would
	// make the rename fail forever. It is ours by construction, so clear
	// it first rather than letting it wedge the reclaim.
	_ = os.RemoveAll(trash)
	if err := os.Rename(lockDir, trash); err != nil {
		// Only a vanished source is benign: somebody removed the stale lock, so
		// fall through and let Mkdir decide. Anything else — no write
		// permission on the parent, a read-only mount — is a real failure and
		// MUST surface. Ignoring it here would make Mkdir report EEXIST, which
		// classifies as ErrLockHeld, which a scheduled run swallows into exit
		// 0. A permission problem would then be an indefinite silent no-op.
		if !os.IsNotExist(err) {
			return fmt.Errorf("reclaiming stale lock %s: %w", lockDir, err)
		}
	} else {
		_ = os.RemoveAll(trash)
	}
	return createPIDLock(lockDir, label)
}

// createPIDLock takes the place of a reclaimed lock. A first acquisition does
// not take the flock and may come first; that is the ordinary refusal.
func createPIDLock(lockDir, label string) error {
	if err := os.Mkdir(lockDir, 0755); err != nil {
		if os.IsExist(err) {
			return &lockHeldError{label: label, lockDir: lockDir}
		}
		return fmt.Errorf("creating lock %s in place of a stale one: %w (check free space and write access on %s, then run the command again)", lockDir, err, filepath.Dir(lockDir))
	}
	return publishPIDLock(lockDir)
}

// staleLockInPlace is judgeLockInPlace for a caller that needs no reason: a
// lock without a judgement is not a stale one.
func staleLockInPlace(lockDir string, staleAfter time.Duration) bool {
	stale, err := judgeLockInPlace(lockDir, staleAfter)
	return err == nil && stale
}

// judgeLockInPlace reports whether lockDir exists and is stale, in a way that
// stays true while the caller holds the takeover flock. Releases and first
// acquisitions do not take that flock, so a lock can go and a new one appear
// between any two reads. An absent lock is therefore not a stale one, and each
// verdict is confirmed at the end:
//   - A dead process ID counts if lock.pid still holds it. Its owner was dead
//     already, and a dead owner releases nothing.
//   - A missing one counts if the directory was old before the read and is
//     unchanged after it. Its time changes with every entry, so nobody
//     recorded a process ID in it, and a lock created meanwhile is younger.
//
// A read that fails for a reason that is not the lock's, such as no free file
// descriptor, is an error: it tells nothing about the owner.
func judgeLockInPlace(lockDir string, staleAfter time.Duration) (bool, error) {
	before := lookAtLock(lockDir)
	if before.entry == nil {
		return false, nil
	}
	data, err := readLockPID(lockDir)
	if err != nil {
		return false, err
	}
	if len(data) == 0 {
		if before.target != nil && !olderThan(before.target, staleAfter) {
			return false, nil
		}
		lockStep("probed")
		after := lookAtLock(lockDir)
		return unchanged(before.entry, after.entry) && unchanged(before.target, after.target), nil
	}
	if !pidTextIsStale(data) {
		return false, nil
	}
	lockStep("probed")
	again, err := readLockPID(lockDir)
	return err == nil && bytes.Equal(data, again), err
}

// readLockPID returns the text of lock.pid, and none when the lock has no
// lock.pid that this user can read.
func readLockPID(lockDir string) ([]byte, error) {
	data, err := os.ReadFile(filepath.Join(lockDir, "lock.pid"))
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.ENOTDIR) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w (check that lock.pid is a readable file, then retry)", ErrLockOwner, err)
	}
	return data, nil
}

// lockLook is what is at the path of a lock at one moment. The two differ only
// for a link; a link without a target has none.
type lockLook struct{ entry, target os.FileInfo }

func lookAtLock(lockDir string) lockLook {
	var look lockLook
	look.entry, _ = os.Lstat(lockDir)
	look.target, _ = os.Stat(lockDir)
	return look
}

func unchanged(before, after os.FileInfo) bool {
	if before == nil || after == nil {
		return before == nil && after == nil
	}
	return os.SameFile(before, after) && before.ModTime().Equal(after.ModTime())
}

// flockDir takes an exclusive flock on dir and waits for it up to wait.
func flockDir(dir string, wait time.Duration) (func(), error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	for deadline := time.Now().Add(wait); ; time.Sleep(10 * time.Millisecond) {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		if busy := errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EINTR); !busy || time.Now().After(deadline) {
			_ = f.Close()
			if busy {
				return nil, fmt.Errorf("another process kept %s locked for %s: %w", dir, wait, err)
			}
			return nil, fmt.Errorf("locking %s: %w", dir, err)
		}
	}
}

// publishPIDLock records this process in the lock directory it has created.
func publishPIDLock(lockDir string) error {
	if err := writeLockPID(lockDir); err != nil {
		_ = os.RemoveAll(lockDir)
		return err
	}
	return nil
}

// PIDLockIsStale reports whether lockDir's lock.pid is malformed or points at
// a process that no longer exists, against the package-level horizon.
//
// A missing, empty or permission-denied lock.pid is honored until the lock
// directory has outlived pidlessStaleAfter. Other read errors leave the
// owner unknown: status reports no stale lock and acquisition returns the error.
func PIDLockIsStale(lockDir string) bool {
	stale, err := pidLockIsStale(lockDir, 0)
	return err == nil && stale
}

// PIDLockIsHeld is for status reports. When a read error leaves the owner
// unknown, both PIDLockIsHeld and PIDLockIsStale return false.
func PIDLockIsHeld(lockDir string) bool {
	stale, err := pidLockIsStale(lockDir, 0)
	return err == nil && !stale
}

// pidLockIsStale is PIDLockIsStale against a caller-supplied pid-less
// horizon. A zero staleAfter means the package default.
func pidLockIsStale(lockDir string, staleAfter time.Duration) (bool, error) {
	data, err := readLockPID(lockDir)
	if err != nil {
		return false, err
	}
	if len(data) == 0 {
		return lockDirOlderThan(lockDir, staleAfter), nil
	}
	return pidTextIsStale(data), nil
}

// pidTextIsStale reports whether the text of a lock.pid is malformed or names
// a process that no longer exists.
func pidTextIsStale(data []byte) bool {
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return true
	}
	return !processAlive(pid)
}

// processAlive reports whether pid names a live process. It distinguishes
// "no such process" (dead) from "exists but not signalable by us" (EPERM,
// e.g. a process owned by another user) so a lock held by a live process is
// never mistaken for stale.
func processAlive(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = proc.Signal(syscall.Signal(0))
	switch {
	case err == nil:
		return true
	case errors.Is(err, syscall.ESRCH), errors.Is(err, os.ErrProcessDone):
		return false
	default:
		// EPERM or any other error: the process exists (or its state is
		// unknown) — err on the side of leaving the lock held.
		return true
	}
}

// lockDirOlderThan reports whether lockDir's mtime is further in the past than
// d. A directory that cannot be stat'd is treated as older (nothing to protect).
func lockDirOlderThan(lockDir string, d time.Duration) bool {
	info, err := os.Stat(lockDir)
	if err != nil {
		return true
	}
	return olderThan(info, d)
}

// olderThan applies the pid-less horizon. Zero means the package default.
func olderThan(info os.FileInfo, d time.Duration) bool {
	if d <= 0 {
		d = pidlessStaleAfter
	}
	return time.Since(info.ModTime()) > d
}

// writeLockPID puts the process ID in place in one step, so that no reader
// sees an empty or partial lock.pid.
func writeLockPID(lockDir string) error {
	pidFile := filepath.Join(lockDir, "lock.pid")
	temp := pidFile + ".tmp"
	if err := os.WriteFile(temp, []byte(strconv.Itoa(os.Getpid())), 0644); err != nil {
		return fmt.Errorf("writing lock pid: %w", err)
	}
	lockStep("publish")
	if err := os.Rename(temp, pidFile); err != nil {
		return fmt.Errorf("writing lock pid: %w", err)
	}
	return nil
}

package syncer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// mirrorLockRuns runs each mirror command that takes the sync lock first. Each
// returns whether the run ended as busy and the error of the run.
var mirrorLockRuns = map[string]func(cfg *Config, dryRun bool) (bool, error){
	"push": func(cfg *Config, dryRun bool) (bool, error) {
		res, err := PushCommand(context.Background(), PushOptions{Config: cfg, Mode: ModeClean, DryRun: dryRun})
		return res != nil && res.Outcome == PushLockBusy && res.LockErr != nil, err
	},
	"pull": func(cfg *Config, dryRun bool) (bool, error) {
		res, err := PullCommand(context.Background(), PullCommandOptions{Config: cfg, Mode: ModeClean, DryRun: dryRun})
		return res != nil && res.Outcome == PullLockBusy && res.LockErr != nil, err
	},
	"intake": func(cfg *Config, dryRun bool) (bool, error) {
		res, err := IntakeCommand(context.Background(), IntakeCommandOptions{Config: cfg, DryRun: dryRun})
		return res != nil && res.Outcome == IntakeLockBusy && res.LockErr != nil, err
	},
	"fetch": func(cfg *Config, dryRun bool) (bool, error) {
		res, err := FetchCommand(context.Background(), FetchOptions{Config: cfg, Paths: []string{"notes"}, DryRun: dryRun})
		return res != nil && res.Outcome == FetchLockBusy && res.LockErr != nil, err
	},
	"conflicts prune": func(cfg *Config, dryRun bool) (bool, error) {
		res, err := ConflictsPrune(context.Background(), ConflictsPruneOptions{Config: cfg, Cutoff: time.Now(), DryRun: dryRun})
		return res != nil && res.Outcome == PruneLockBusy && res.LockErr != nil, err
	},
}

func TestMirrorCommands_LockAdvice(t *testing.T) {
	for name, run := range mirrorLockRuns {
		t.Run(name, func(t *testing.T) {
			f := newIntakeFixture(t)
			dir := f.cfg.LockDir
			writeTree(t, dir, map[string]string{"lock.pid": "99999999", "extra": "keep"})
			before := readTree(t, dir)
			busy, err := run(f.cfg, true)
			if busy || err == nil || !strings.Contains(err.Error(), "dot sync "+name) || strings.Contains(err.Error(), "folder you can write") {
				t.Errorf("wrong advice for %s: %v", name, err)
			}
			wantTree(t, "stale lock", readTree(t, dir), before)
			pid := filepath.Join(dir, "lock.pid")
			if err := os.Remove(pid); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("lock.pid", pid); err != nil {
				t.Fatal(err)
			}
			for _, dry := range []bool{true, false} {
				busy, err := run(f.cfg, dry)
				if busy || !errors.Is(err, syscall.ELOOP) || !strings.Contains(err.Error(), pid) ||
					!strings.Contains(err.Error(), "readable file") || strings.Contains(err.Error(), "folder you can write") {
					t.Errorf("dry=%v, expected only the PID read error and its remedy, got %v", dry, err)
				}
			}
		})
	}
}

// A lock that cannot be looked at or created is not a running sync: waiting
// does not end it, so the command fails and names the folder (#859).
func TestMirrorCommands_LockErrorThatIsNotAHeldLock(t *testing.T) {
	for name, run := range mirrorLockRuns {
		for _, dryRun := range []bool{true, false} {
			mode := "real run"
			if dryRun {
				mode = "preview"
			}
			t.Run(name+"/"+mode, func(t *testing.T) {
				f := newIntakeFixture(t)
				file := filepath.Join(f.root, "state")
				if err := os.WriteFile(file, nil, 0o644); err != nil {
					t.Fatal(err)
				}
				parent := filepath.Join(file, "locks")
				f.cfg.LockDir = filepath.Join(parent, "sync.lock")

				busy, err := run(f.cfg, dryRun)
				if busy {
					t.Error("the run ended as busy, so the command exits 0 without a sync running")
				}
				if err == nil {
					t.Fatal("the run returned no error for a lock folder below a file")
				}
				for _, want := range []string{parent, "retry"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("the error does not say %q: %v", want, err)
					}
				}
			})
		}
	}
}

// A lock that another run holds stays the busy outcome and no error.
func TestMirrorCommands_HeldLockIsStillBusy(t *testing.T) {
	for name, run := range mirrorLockRuns {
		for _, dryRun := range []bool{true, false} {
			mode := "real run"
			if dryRun {
				mode = "preview"
			}
			t.Run(name+"/"+mode, func(t *testing.T) {
				f := newIntakeFixture(t)
				release, err := AcquireLock(f.cfg.LockDir)
				if err != nil {
					t.Fatal(err)
				}
				defer release()

				busy, err := run(f.cfg, dryRun)
				if err != nil || !busy {
					t.Fatalf("beside a held lock: busy %v, err %v; want busy and no error", busy, err)
				}
			})
		}
	}
}

// A refused push is recorded under the lock. Only a held lock is no error:
// the run that holds it records its own outcome (#859).
func TestRecordPushRefusal_LockErrorThatIsNotAHeldLock(t *testing.T) {
	f := newIntakeFixture(t)
	why := errors.New("push refused: owner mismatch")

	release, err := AcquireLock(f.cfg.LockDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := RecordPushRefusal(f.cfg, why); err != nil {
		t.Errorf("beside a held lock: %v, want no error", err)
	}
	release()

	file := filepath.Join(f.root, "state")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(file, "locks")
	f.cfg.LockDir = filepath.Join(parent, "sync.lock")
	err = RecordPushRefusal(f.cfg, why)
	if err == nil || !strings.Contains(err.Error(), parent) {
		t.Errorf("a lock folder below a file: %v, want an error that names %s", err, parent)
	}
}

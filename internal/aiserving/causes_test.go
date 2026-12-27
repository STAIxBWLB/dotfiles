package aiserving_test

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/aiserving"
	"github.com/STAIxBWLB/dotfiles/internal/aiserving/servingtest"
)

// The journal directory loses its permissions, so the lock cannot be removed.
// The error says what helps, and the outcome of the switch stays visible. The
// lock is that of a live process until the process has ended.
func TestLockThatCannotBeRemovedIsReported(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root removes the lock without the permissions")
	}
	for name, mode := range map[string]os.FileMode{"no access": 0, "read only": 0500} {
		for when, state := range map[string]aiserving.EntryState{
			"during the function": aiserving.StateRecoveryRequired,
			"after a kept switch": aiserving.StateKept,
			"after a recovery":    aiserving.StateRestored,
		} {
			t.Run(name+" "+when, func(t *testing.T) {
				f := setup(t, side, true)
				set := func(mode os.FileMode) {
					if err := os.Chmod(f.rt.Dir, mode); err != nil {
						t.Error(err)
					}
				}
				t.Cleanup(func() { set(0700) })
				// The last write of the journal is done by then.
				settled := func() {
					if strings.Contains(f.journal(t), `"state": "`+string(state)+`"`) {
						set(mode)
					}
				}
				call := f.do
				owner := "end the process that ran the switch, then recover"
				switch when {
				case "during the function":
					f.change.Run = func(context.Context) error { set(mode); return nil }
				case "after a kept switch":
					f.rt = aiserving.OnSave(f.rt, settled)
				case "after a recovery":
					owner = "end the process that ran this recovery, then recover"
					f.After = func(int, servingtest.Received) { panic(errDied) }
					if !dies(func() { _, _ = f.do(t.Context()) }) {
						t.Fatal("the switch did not end")
					}
					f.After, f.rt = nil, aiserving.OnSave(f.rt, settled)
					call = func(context.Context) (aiserving.Result, error) { return f.recover() }
				}
				result, err := call(t.Context())
				if result.State != state {
					t.Errorf("result = %+v", result)
				}
				if !errors.Is(err, aiserving.ErrJournal) || !strings.Contains(err.Error(), owner) || strings.Contains(err.Error(), f.rt.Dir) {
					t.Errorf("error = %v", err)
				}

				// The permissions are back. This process still runs.
				set(0700)
				f.rt = aiserving.OnSave(f.rt, nil)
				pid := filepath.Join(f.rt.Dir, "serving.lock", "lock.pid")
				if data, err := os.ReadFile(pid); err != nil || string(data) != strconv.Itoa(os.Getpid()) {
					t.Fatalf("lock.pid = %q, %v", data, err)
				}
				sent := len(f.Received())
				if _, err := f.recover(); !errors.Is(err, aiserving.ErrLocked) || len(f.Received()) != sent {
					t.Errorf("recover beside the lock = %v", err)
				}
				// No process has this ID, as after the end of the one that did.
				if err := os.WriteFile(pid, []byte("999999999"), 0600); err != nil {
					t.Fatal(err)
				}
				want := state
				if want == aiserving.StateRecoveryRequired {
					want = aiserving.StateRestored
				}
				if result, err := f.recover(); err != nil || result.State != want {
					t.Errorf("recover = %+v, %v", result, err)
				}
				if want == aiserving.StateKept {
					f.kept(t)
				} else {
					f.asBefore(t)
				}
			})
		}
	}
}

func TestUnreadableLockDoesNotBlockRecovery(t *testing.T) {
	f := setup(t, side, true)
	f.change.Run = func(context.Context) error {
		return os.Chmod(filepath.Join(f.rt.Dir, "serving.lock"), 0300)
	}
	if result, err := f.do(t.Context()); err != nil || result.State != aiserving.StateKept {
		t.Fatal(result, err)
	}
	if result, err := f.recover(); err != nil || result.State != aiserving.StateKept {
		t.Fatal(result, err)
	}
}

// Without a generation left nothing can be started, so nothing is stopped.
func TestFakeWithoutAGenerationOffersNoLaunch(t *testing.T) {
	t.Parallel()
	last := func(below int) func(*host) {
		return onService("embed", func(s *service) {
			s.Generation = known("started-" + strconv.Itoa(math.MaxInt32-1-below))
		})
	}
	each(t, func(t *testing.T, mode string, keep bool) {
		f := setup(t, mode, keep, last(0))
		_, err := f.do(t.Context())
		if refusal, ok := errors.AsType[*aiserving.Refusal](err); !ok || refusal.Reason != aiserving.ReasonLaunch || len(f.Received()) != 0 {
			t.Errorf("error = %v, changes %q", err, f.changes())
		}
	})
	h, err := setup(t, side, true, last(1)).Inspect(t.Context(), "box")
	if err != nil || h.Launches["new"].Available != known(true) {
		t.Errorf("with one generation left: %+v, %v", h.Launches["new"], err)
	}
}

// spoilJournal makes every later write of the journal fail.
func (f *fixture) spoilJournal(t *testing.T) {
	if err := os.Chmod(filepath.Join(f.rt.Dir, "serving.json"), 0644); err != nil {
		t.Error(err)
	}
}

// The write after a failed change fails too. Both causes are reported.
func TestFailedWriteDoesNotHideTheFailedChange(t *testing.T) {
	t.Parallel()
	for name, effect := range map[string]bool{"effect": true, "no effect": false} {
		t.Run("switch, "+name, func(t *testing.T) {
			f := setup(t, exclusive, true)
			f.rt = aiserving.Runtime{Adapter: f.Runtime, Dir: f.rt.Dir, Clock: f.Clock}
			f.Fault = func(_ int, r servingtest.Received) servingtest.Fault {
				return servingtest.Fault{Hang: decision(r) == stopOld, NoEffect: !effect && decision(r) == stopOld}
			}
			f.After = func(_ int, r servingtest.Received) {
				if decision(r) == stopOld {
					f.spoilJournal(t)
				}
			}
			result, err := f.do(t.Context())
			failed, ok := errors.AsType[*aiserving.StepError](err)
			if !ok || failed.Step != aiserving.StepStopOld || !errors.Is(failed, aiserving.ErrLimit) || !errors.Is(failed, aiserving.ErrJournal) {
				t.Errorf("result = %+v, %v", result, err)
			}
			f.private(t, err)
		})
		// All calls of a restore share a limit. Its end is no cancellation.
		t.Run("restore, "+name, func(t *testing.T) {
			f := setup(t, side, false)
			f.rt = aiserving.Runtime{Adapter: f.Runtime, Dir: f.rt.Dir, Clock: f.Clock}
			f.change.Timing.Restore = 10 * time.Second
			f.Fault = func(_ int, r servingtest.Received) servingtest.Fault {
				late := r.Kind == aiserving.KindStop
				return servingtest.Fault{Hang: late, NoEffect: late && !effect}
			}
			f.After = func(_ int, r servingtest.Received) {
				if r.Kind == aiserving.KindStop {
					f.spoilJournal(t)
				}
			}
			result, _ := f.do(t.Context())
			// The first error is that of the stop, not of the last write.
			failed, ok := errors.AsType[*aiserving.StepError](result.Restore)
			if !ok || failed.Step != aiserving.StepStopNew || !errors.Is(failed, aiserving.ErrLimit) || !errors.Is(failed, aiserving.ErrJournal) || errors.Is(result.Restore, context.Canceled) {
				t.Errorf("result = %+v", result)
			}
		})
	}
}

// A call that used up its limit says whether it changed anything.
func TestLateStopSaysWhetherItTookEffect(t *testing.T) {
	t.Parallel()
	const missing, limit = "did not take effect", "the time limit has passed"
	for name, effect := range map[string]bool{"effect": true, "no effect": false} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, exclusive, true)
			f.Fault = func(_ int, r servingtest.Received) servingtest.Fault {
				late := decision(r) == stopOld
				return servingtest.Fault{Hang: late, NoEffect: late && !effect}
			}
			_, err := f.do(t.Context())
			if !errors.Is(err, aiserving.ErrLimit) || !strings.Contains(err.Error(), limit) || strings.Contains(err.Error(), missing) == effect {
				t.Errorf("error = %v", err)
			}
			f.asBefore(t)
		})
	}
	// Also in a restore, which has time left for the reading.
	f := setup(t, side, false)
	f.Fault = func(_ int, r servingtest.Received) servingtest.Fault {
		late := r.Kind == aiserving.KindStop
		return servingtest.Fault{Hang: late, NoEffect: late}
	}
	result, _ := f.do(t.Context())
	if err := result.Restore; !errors.Is(err, aiserving.ErrLimit) || !strings.Contains(err.Error(), missing) || errors.Is(err, context.Canceled) {
		t.Errorf("restore = %v", err)
	}
}

// Two limits end at the same time, in whatever order they were registered.
func TestFakeClockEndsEveryLimitThatIsDue(t *testing.T) {
	t.Parallel()
	for _, first := range []bool{true, false} {
		c := servingtest.NewClock()
		var mine, other context.Context
		var stopMine, stopOther context.CancelFunc
		if first {
			mine, stopMine = c.Limit(t.Context(), time.Second)
		}
		other, stopOther = c.Limit(t.Context(), time.Second)
		if !first {
			mine, stopMine = c.Limit(t.Context(), time.Second)
		}
		later, stopLater := c.Limit(t.Context(), 2*time.Second)
		start := c.Now()
		if err := c.Wait(mine, time.Hour); !errors.Is(err, context.Canceled) {
			t.Errorf("wait = %v", err)
		}
		if other.Err() == nil || later.Err() != nil || c.Limits() != 1 || c.Now().Sub(start) != time.Second {
			t.Errorf("mine first: %v, other = %v, later = %v, %d limits left after %s", first, other.Err(), later.Err(), c.Limits(), c.Now().Sub(start))
		}
		stopMine()
		stopOther()
		stopLater()
	}
}

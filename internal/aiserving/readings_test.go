package aiserving_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/aiserving"
	"github.com/STAIxBWLB/dotfiles/internal/aiserving/servingtest"
)

// spoilReplacement holds every condition of step 2 that an exclusive switch
// needs until the old instance is stopped, each once false and once unknown.
var spoilReplacement = map[string]func(*host){
	"no new launch":      func(h *host) { delete(h.Launches, "new") },
	"new launch gone":    onLaunch("new", func(l *aiserving.LaunchState) { l.Available = known(false) }),
	"new launch?":        onLaunch("new", func(l *aiserving.LaunchState) { l.Available = aiserving.Value[bool]{} }),
	"new revision?":      onLaunch("new", func(l *aiserving.LaunchState) { l.Revision = aiserving.Value[string]{} }),
	"new port taken":     onLaunch("new", func(l *aiserving.LaunchState) { l.Port = known(8001) }),
	"new port?":          onLaunch("new", func(l *aiserving.LaunchState) { l.Port = aiserving.Value[int]{} }),
	"new memory?":        onLaunch("new", func(l *aiserving.LaunchState) { l.Memory = nil }),
	"new device memory?": onLaunch("new", func(l *aiserving.LaunchState) { l.Memory["gpu-0"] = aiserving.Value[int64]{} }),
	"no device":          func(h *host) { delete(h.Devices, "gpu-0") },
	"device not allowed": onDevice(func(d *aiserving.DeviceState) { d.Allowed = known(false) }),
	"device allowed?":    onDevice(func(d *aiserving.DeviceState) { d.Allowed = aiserving.Value[bool]{} }),
	"device not healthy": onDevice(func(d *aiserving.DeviceState) { d.Healthy = known(false) }),
	"device healthy?":    onDevice(func(d *aiserving.DeviceState) { d.Healthy = aiserving.Value[bool]{} }),
	"memory":             onDevice(func(d *aiserving.DeviceState) { d.FreeBytes = known[int64](9) }),
	"free memory?":       onDevice(func(d *aiserving.DeviceState) { d.FreeBytes = aiserving.Value[int64]{} }),
	"held memory?":       onService("chat", func(s *service) { s.Memory = nil }),
	"held on device?":    onService("chat", func(s *service) { s.Memory = map[string]aiserving.Value[int64]{"gpu-0": {}} }),
	"old not healthy":    onService("chat", func(s *service) { s.Healthy = known(false) }),
	"old health?":        onService("chat", func(s *service) { s.Healthy = aiserving.Value[bool]{} }),
	"other revision":     onService("chat", func(s *service) { s.Revision = known("rev-other") }),
	"revision?":          onService("chat", func(s *service) { s.Revision = aiserving.Value[string]{} }),
	"other generation": onService("chat", func(s *service) {
		if get(s.Launch) == "old" { // Not the one that the switch starts.
			s.Generation = known("old-2")
		}
	}),
	"generation?":         onService("chat", func(s *service) { s.Generation = aiserving.Value[string]{} }),
	"state?":              onService("chat", func(s *service) { s.State = aiserving.Value[aiserving.RunState]{} }),
	"queued requests?":    onService("chat", func(s *service) { s.Queued = aiserving.Value[int64]{} }),
	"running requests?":   onService("chat", func(s *service) { s.Running = aiserving.Value[int64]{} }),
	"old launch gone":     onLaunch("old", func(l *aiserving.LaunchState) { l.Available = known(false) }),
	"old launch?":         onLaunch("old", func(l *aiserving.LaunchState) { l.Available = aiserving.Value[bool]{} }),
	"old revision?":       onLaunch("old", func(l *aiserving.LaunchState) { l.Revision = aiserving.Value[string]{} }),
	"neighbor not well":   onService("embed", func(s *service) { s.Healthy = known(false) }),
	"neighbor health?":    onService("embed", func(s *service) { s.Healthy = aiserving.Value[bool]{} }),
	"neighbor restarted":  onService("embed", func(s *service) { s.Generation = known("embed-2") }),
	"neighbor gen?":       onService("embed", func(s *service) { s.Generation = aiserving.Value[string]{} }),
	"neighbor stopped":    onService("embed", func(s *service) { s.State = known(aiserving.Stopped) }),
	"neighbor state?":     onService("embed", func(s *service) { s.State = aiserving.Value[aiserving.RunState]{} }),
	"neighbor port?":      onService("embed", func(s *service) { s.Port = aiserving.Value[int]{} }),
	"unplanned service":   addExtra(known(aiserving.Running)),
	"unplanned, stopped":  addExtra(known(aiserving.Stopped)),
	"unplanned, unknown?": addExtra(aiserving.Value[aiserving.RunState]{}),
}

// addExtra puts a service on the host that no call names.
func addExtra(state aiserving.Value[aiserving.RunState]) func(*host) {
	return func(h *host) {
		s := instance("extra-1", "embed", 9000, 0)
		s.State = state
		h.Services["extra"] = s
	}
}

// Every reading from the n-th on is bad. The old instance is then neither
// stopped nor made ready for it, whatever n is.
func TestNoBadReadingLetsAnExclusiveSwitchRetire(t *testing.T) {
	t.Parallel()
	for name, spoil := range spoilReplacement {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			from := 1
			if name == "neighbor restarted" || name == "neighbor stopped" {
				from = 2 // The first reading says how the neighbor was before.
			}
			for ; ; from++ {
				f := setup(t, exclusive, true)
				bad, hit := false, false
				f.OnInspect = func(n int, h *host) error {
					// The service gets idle only after a few readings.
					if n > 3 && n < 7 {
						onService("chat", func(s *service) { s.Running = known[int64](1) })(h)
					}
					if bad = n >= from; bad {
						hit = true
						spoil(h)
					}
					return nil
				}
				f.Before = func(_ int, r servingtest.Received) {
					if bad && r.Target == "old-1" && (r.Kind == aiserving.KindStop || r.Policy == aiserving.RestartNo) {
						t.Errorf("bad from reading %d: %s was sent", from, r)
					}
				}
				result, err := f.do(t.Context())
				if !hit {
					if err != nil || from < 9 {
						t.Errorf("%d readings, %v", from, err)
					}
					return
				}
				if from <= 2 && (err == nil || len(f.Received()) != 0) {
					t.Errorf("bad from reading %d: %v, changes %q", from, err, f.changes())
				}
				stopped := slices.Contains(f.changes(), "stop chat old-1")
				f.Before, f.OnInspect = nil, nil
				if result.State == aiserving.StateRecoveryRequired {
					if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored {
						t.Errorf("bad from reading %d: recover = %+v, %v", from, result, err)
					}
				}
				if result.State == aiserving.StateKept {
					// What a stop and a start need does not matter after them.
					if f.kept(t); !stopped {
						t.Errorf("bad from reading %d: kept without a stop", from)
					}
					continue
				}
				f.asBefore(t)
				if !stopped && get(f.Host().Services["chat"].Generation) != "old-1" {
					t.Errorf("bad from reading %d: the old instance was restarted: %q", from, f.changes())
				}
			}
		})
	}
}

// One bad reading while the service gets idle: the policy goes back and the old
// generation runs on.
func TestRefusalInTheIdleWaitKeepsTheOldGeneration(t *testing.T) {
	t.Parallel()
	for name, spoil := range spoilReplacement {
		t.Run(name, func(t *testing.T) {
			f := setup(t, exclusive, true)
			f.OnInspect = func(n int, h *host) error {
				if n == 4 { // step 2, before the policy, after it, idle
					spoil(h)
				}
				return nil
			}
			result, err := f.do(t.Context())
			if err == nil || result.State != aiserving.StateRestored || result.Ran {
				t.Errorf("result = %+v, %v", result, err)
			}
			if got := f.changes(); !slices.Equal(got, []string{"set-restart chat old-1 no", "set-restart chat old-1 always"}) {
				t.Errorf("changes = %q", got)
			}
		})
	}
}

// A service that no call names appears at some point after the first change and
// stays. The switch is never kept or restored with it there; it is not touched,
// and Recover settles the entry once it is gone.
func TestUnplannedServiceIsNoticed(t *testing.T) {
	t.Parallel()
	for state, add := range map[string]func(*host){
		"running": addExtra(known(aiserving.Running)),
		"stopped": addExtra(known(aiserving.Stopped)),
		"unknown": addExtra(aiserving.Value[aiserving.RunState]{}),
	} {
		t.Run(state, func(t *testing.T) {
			each(t, func(t *testing.T, mode string, keep bool) {
				settle := func(t *testing.T, f *fixture, result aiserving.Result, err error) {
					t.Helper()
					step, ok := errors.AsType[*aiserving.StepError](result.Restore)
					if err == nil || result.State != aiserving.StateRecoveryRequired || !ok || step.Step != aiserving.StepOthers {
						t.Errorf("result = %+v, %v", result, err)
					}
					f.asBefore(t) // The old instance is back all the same.
					sent := len(f.Received())
					if result, err := f.recover(); err == nil || result.State != aiserving.StateRecoveryRequired || len(f.Received()) != sent {
						t.Errorf("recover beside it = %+v, %v", result, err)
					}
					if get(f.Host().Services["extra"].Generation) != "extra-1" {
						t.Errorf("the unplanned service was touched: %q", f.changes())
					}
					f.Edit(func(h *host) { h.Services["extra"] = service{State: known(aiserving.Absent)} })
					if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored {
						t.Errorf("recover = %+v, %v", result, err)
					}
					f.asBefore(t)
				}
				// After each change of the switch and of its restore.
				for at := 1; ; at++ {
					f := setup(t, mode, keep)
					seen := false
					f.After = func(n int, _ servingtest.Received) {
						if n == at {
							seen = true
							f.Edit(add)
						}
					}
					result, err := f.do(t.Context())
					if !seen {
						break
					}
					settle(t, f, result, err)
				}
				t.Run("at the start", func(t *testing.T) {
					f := setup(t, mode, keep)
					f.After = func(_ int, r servingtest.Received) {
						if r.Target == "new" {
							f.Edit(add)
						}
					}
					result, err := f.do(t.Context())
					if result.Ran {
						t.Error("the function ran")
					}
					settle(t, f, result, err)
				})
				t.Run("during the function", func(t *testing.T) {
					f := setup(t, mode, keep)
					f.change.Run = func(ctx context.Context) error {
						f.Edit(add)
						<-ctx.Done() // The watch must end it.
						return ctx.Err()
					}
					result, err := f.do(t.Context())
					settle(t, f, result, err)
				})
				t.Run("as the function returns", func(t *testing.T) {
					f := setup(t, mode, keep)
					f.change.Run = func(context.Context) error { f.Edit(add); return nil }
					result, err := f.do(t.Context())
					settle(t, f, result, err)
				})
			})
		})
	}
}

// One reading alone shows the unplanned service. No change of the switch
// follows it directly, except those of the restore.
func TestNoReadingWithAnUnplannedServiceAllowsAChange(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, mode string, keep bool) {
		for at := 1; ; at++ {
			f := setup(t, mode, keep)
			bad, hit, last := false, false, 0
			f.OnInspect = func(n int, h *host) error {
				last = n
				if bad = n == at; bad {
					hit = true
					addExtra(known(aiserving.Running))(h)
				}
				return nil
			}
			f.Before = func(_ int, r servingtest.Received) {
				restores := r.Target == "old" || r.Policy == "always" || r.Kind == aiserving.KindStop && r.Target != "old-1"
				if bad && !restores {
					t.Errorf("reading %d allowed %s", at, r)
				}
			}
			result, err := f.do(t.Context())
			if !hit {
				return
			}
			if at == last && (err == nil || result.State.Settled()) {
				t.Errorf("the last reading %d settled the entry: %+v, %v", at, result, err)
			}
		}
	})
}

// A lock directory with something else in it is not an abandoned lock.
func TestLockDirectoryWithOtherContentsIsLeftAsItIs(t *testing.T) {
	t.Parallel()
	for name, put := range map[string]func(lock string) (string, error){
		"file": func(lock string) (string, error) {
			path := filepath.Join(lock, "note")
			return path, os.WriteFile(path, []byte("mine"), 0o600)
		},
		"file beside a dead process": func(lock string) (string, error) {
			path := filepath.Join(lock, "note")
			return path, errors.Join(os.WriteFile(path, []byte("mine"), 0o600), os.WriteFile(filepath.Join(lock, "lock.pid"), []byte("999999999"), 0o600))
		},
		"directory with the name of the temporary file": func(lock string) (string, error) {
			path := filepath.Join(lock, "lock.pid.tmp", "note")
			return path, errors.Join(os.Mkdir(filepath.Dir(path), 0o700), os.WriteFile(path, []byte("mine"), 0o600))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, side, true)
			lock := filepath.Join(f.rt.Dir, "serving.lock")
			if err := os.Mkdir(lock, 0o700); err != nil {
				t.Fatal(err)
			}
			path, err := put(lock)
			if err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-48 * time.Hour)
			if err := os.Chtimes(lock, old, old); err != nil {
				t.Fatal(err)
			}
			if _, err := f.recover(); !errors.Is(err, aiserving.ErrJournal) || !strings.Contains(err.Error(), "serving.lock") || strings.Contains(err.Error(), f.rt.Dir) {
				t.Errorf("error = %v", err)
			}
			if _, err := f.do(t.Context()); err == nil || len(f.Received()) != 0 {
				t.Errorf("switch: %v, %q", err, f.changes())
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != "mine" {
				t.Errorf("content = %q, %v", data, err)
			}
		})
	}
	// What a dead switch leaves is still taken over.
	t.Run("abandoned", func(t *testing.T) {
		f := setup(t, side, true)
		lock := filepath.Join(f.rt.Dir, "serving.lock")
		if err := errors.Join(os.Mkdir(lock, 0o700), os.WriteFile(filepath.Join(lock, "lock.pid"), []byte("999999999"), 0o600),
			os.WriteFile(filepath.Join(lock, "lock.pid.tmp"), nil, 0o600)); err != nil {
			t.Fatal(err)
		}
		if _, err := f.do(t.Context()); err != nil {
			t.Error(err)
		}
	})
}

// Every journal write after the intent of the start fails, and the service is
// restarted before the recovery. The file has no generation then, and the
// operation alone shows that the instance is ours. The hook is shared, so this test does not run beside others.
func TestRestartAfterFailedJournalWritesIsTakenForTheStart(t *testing.T) {
	f := setup(t, side, true)
	var repair func()
	f.After = func(_ int, r servingtest.Received) {
		if r.Kind == aiserving.KindStart && repair == nil {
			repair = aiserving.FailJournalWrites(errors.New(servingtest.Secret))
		}
	}
	result, err := f.do(t.Context())
	if repair == nil {
		t.Fatal("nothing was started")
	}
	repair()
	if err == nil || result.State != aiserving.StateRecoveryRequired || !slices.Equal(f.changes(), []string{"start chat-2 new"}) {
		t.Fatalf("result = %+v, %v, %q", result, err, f.changes())
	}
	f.Edit(onService("chat-2", func(s *service) { s.Generation = known("again-1") }))
	if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored {
		t.Errorf("recover = %+v, %v", result, err)
	}
	if got := f.changes(); !slices.Equal(got[1:], []string{"stop chat-2 again-1"}) {
		t.Errorf("changes = %q", got)
	}
	f.asBefore(t)
}

// The start hook may set the generation, which is then not given again.
func TestFakeCountsOnFromTheStartHook(t *testing.T) {
	t.Parallel()
	r := setup(t, fresh, true).Runtime
	r.OnStart = func(_ string, s *service) { s.Generation = known("started-2") }
	if err := errors.Join(r.Start(t.Context(), "chat", "new", "op"), r.Stop(t.Context(), "chat", "started-2", "op")); err != nil {
		t.Fatal(err)
	}
	r.OnStart = nil
	if err := r.Start(t.Context(), "chat", "new", "op"); err != nil || get(r.Host().Services["chat"].Generation) != "started-3" {
		t.Errorf("%v, %+v", err, r.Host().Services["chat"])
	}
}

// A neighbor with a number that cannot be counted on from does not matter.
func TestFakeIgnoresGenerationsOutOfRange(t *testing.T) {
	t.Parallel()
	for _, far := range []string{"started-9223372036854775807", "started-99999999999999999999"} {
		r := setup(t, fresh, true, onService("embed", func(s *service) { s.Generation = known(far) })).Runtime
		seen := map[string]bool{far: true}
		for range 3 {
			if err := r.Start(t.Context(), "chat", "new", "op"); err != nil {
				t.Fatal(err)
			}
			generation := get(r.Host().Services["chat"].Generation)
			if seen[generation] {
				t.Errorf("%s was given twice", generation)
			}
			seen[generation] = true
			if err := r.Stop(t.Context(), "chat", generation, "op"); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// The last number that the fake counts on from has no next one.
func TestFakeRunsOutOfGenerations(t *testing.T) {
	t.Parallel()
	r := setup(t, fresh, true, onService("embed", func(s *service) { s.Generation = known("started-2147483645") })).Runtime
	if err := r.Start(t.Context(), "chat", "new", "op"); err != nil {
		t.Fatal(err)
	}
	last := get(r.Host().Services["chat"].Generation)
	if err := r.Stop(t.Context(), "chat", last, "op"); err != nil {
		t.Fatal(err)
	}
	r = servingtest.New(r.Host())
	if err := r.Start(t.Context(), "chat", "new", "op"); err == nil {
		t.Errorf("%s, then %s", last, get(r.Host().Services["chat"].Generation))
	}
}

func TestFakeKeepsInvalidMemoryUnknown(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*host){
		"free": onDevice(func(d *aiserving.DeviceState) { d.FreeBytes = known[int64](-1) }),
		"held": onService("chat", func(s *service) { s.Memory = map[string]aiserving.Value[int64]{"gpu-0": known[int64](-1)} }),
	} {
		r := setup(t, side, true, edit).Runtime
		if err := r.Stop(t.Context(), "chat", "old-1", "op"); err != nil {
			t.Fatal(err)
		}
		if free, ok := r.Host().Devices["gpu-0"].FreeBytes.Get(); ok {
			t.Errorf("%s: %d free bytes", name, free)
		}
	}
}

func TestDeviceNamesOfAServiceAreChecked(t *testing.T) {
	t.Parallel()
	f := setup(t, side, true, onService("embed", func(s *service) {
		s.Memory = map[string]aiserving.Value[int64]{"192.0.2.7": known[int64](1)}
	}))
	if _, err := f.do(t.Context()); err == nil || strings.Contains(err.Error(), "192.0.2.7") || f.journal(t) != "" || len(f.Received()) != 0 {
		t.Errorf("%v, %q", err, f.changes())
	}
}

// A limit that was canceled does not hold the clock up any more.
func TestFakeClockForgetsCanceledLimits(t *testing.T) {
	t.Parallel()
	c := servingtest.NewClock()
	for range 3 {
		_, cancel := c.Limit(t.Context(), time.Second)
		cancel()
	}
	if n := c.Limits(); n != 0 {
		t.Errorf("%d limits are left", n)
	}
}

// A fake that starts from the host of another one gives no generation again,
// also when its instance is stopped by then.
func TestFakeNeverReusesAGeneration(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	r := setup(t, fresh, true).Runtime
	for range 3 {
		for range 2 {
			if err := r.Start(t.Context(), "chat", "new", "op"); err != nil {
				t.Fatal(err)
			}
			generation := get(r.Host().Services["chat"].Generation)
			if seen[generation] {
				t.Errorf("%s was given twice", generation)
			}
			seen[generation] = true
			if err := r.Stop(t.Context(), "chat", generation, "op"); err != nil {
				t.Fatal(err)
			}
		}
		r = servingtest.New(r.Host())
	}
}

func TestEndedContextNamesTheNextStep(t *testing.T) {
	t.Parallel()
	check := func(t *testing.T, err, want error) {
		t.Helper()
		if !errors.Is(err, want) || !strings.Contains(err.Error(), "recover the host with a new context") {
			t.Errorf("error = %v", err)
		}
	}
	f := setup(t, side, true)
	ctx, cancel := context.WithCancel(t.Context())
	f.change.Run = func(context.Context) error { cancel(); return nil }
	_, err := f.do(ctx)
	check(t, err, context.Canceled)

	f = setup(t, exclusive, true)
	f.After = func(int, servingtest.Received) { panic(errDied) }
	if !dies(func() { _, _ = f.do(t.Context()) }) {
		t.Fatal("the switch did not end")
	}
	f.After = nil
	over, stop := context.WithDeadline(t.Context(), time.Unix(0, 0))
	defer stop()
	result, err := aiserving.Recover(over, f.rt, "box", timing)
	check(t, err, context.DeadlineExceeded)
	if result.State.Settled() || len(f.Received()) != 1 {
		t.Errorf("result = %+v, changes %q", result, f.changes())
	}
}

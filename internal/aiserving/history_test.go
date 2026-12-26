package aiserving_test

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/aiserving"
	"github.com/STAIxBWLB/dotfiles/internal/aiserving/servingtest"
)

// readsBack checks that the journal on disk is one that a recovery accepts.
func (f *fixture) readsBack(t *testing.T) {
	t.Helper()
	if err := aiserving.ReadBack(f.rt.Dir); err != nil {
		t.Errorf("the journal is refused: %s", f.journal(t))
	}
}

// Each condition breaks on the host itself at each reading, and stays. Only the
// instance from before and one with an operation of the switch are ever stopped
// or changed, and only the generation that the last reading shows. Every entry
// that comes out of it is written. setup reads each write back.
func TestLastingChangesOfTheHost(t *testing.T) {
	t.Parallel()
	for name, row := range conditions() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			each(t, func(t *testing.T, mode string, keep bool) {
				for at := 1; ; at++ {
					f := setup(t, mode, keep)
					hit := false
					var last host
					f.OnInspect = func(n int, h *host) error {
						if n == at {
							hit = true
							f.Edit(row.spoil)
							*h = f.Host()
						}
						last = *h
						return nil
					}
					f.Before = func(_ int, r servingtest.Received) {
						if r.Kind == aiserving.KindStart {
							return
						}
						s := last.Services[r.Service]
						ours := r.Target == "old-1" || slices.ContainsFunc(f.Received(), func(sent servingtest.Received) bool {
							return sent.Kind == aiserving.KindStart && sent.Op == get(s.Op)
						})
						if !ours || get(s.Generation) != r.Target {
							t.Errorf("reading %d: %s was sent", at, r)
						}
					}
					check := func(result aiserving.Result, err error) {
						t.Helper()
						if errors.Is(err, aiserving.ErrJournal) {
							t.Errorf("reading %d: %+v, %v", at, result, err)
						}
					}
					check(f.do(t.Context()))
					if !hit {
						return
					}
					check(f.recover())
				}
			})
		})
	}
}

// The stopped generation is there again before the new launch is started, in the
// reading that would allow the start or after it, and it stays. The restore finds the state from before and settles the entry.
func TestOldGenerationThatReturnsIsRestored(t *testing.T) {
	t.Parallel()
	for _, from := range []string{"reading", "start"} {
		f := setup(t, exclusive, true)
		old := f.Host().Services["chat"]
		old.Restart = known(aiserving.RestartNo)
		back := func() {
			f.Edit(func(h *host) {
				h.Services["chat"] = old
				onDevice(func(d *aiserving.DeviceState) { d.FreeBytes = known(get(d.FreeBytes) - 60) })(h)
			})
		}
		after := 0 // readings since the stop, the first of which shows it
		f.OnInspect = func(_ int, h *host) error {
			if from == "reading" && len(f.Received()) == 2 {
				if after++; after == 2 {
					back()
					*h = f.Host()
				}
			}
			return nil
		}
		f.Before = func(_ int, r servingtest.Received) {
			if from == "start" && r.Kind == aiserving.KindStart {
				back()
			}
		}
		result, err := f.do(t.Context())
		if err == nil || result.State != aiserving.StateRestored || slices.Contains(f.changes(), "start chat old") {
			t.Errorf("from %s: %+v, %v, %q", from, result, err, f.changes())
		}
		f.readsBack(t)
		f.asBefore(t)
		if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored {
			t.Errorf("from %s: recover = %+v, %v", from, result, err)
		}
	}
}

// An entry that the reader would refuse is not written.
func TestEntryThatDoesNotFitIsNotWritten(t *testing.T) {
	t.Parallel()
	f := setup(t, side, true)
	if _, err := f.do(t.Context()); err != nil {
		t.Fatal(err)
	}
	before := f.journal(t)
	err := aiserving.SaveUnfitEntry(f.rt.Dir, "box")
	if !errors.Is(err, aiserving.ErrJournal) || !strings.Contains(err.Error(), "does not fit") || !strings.Contains(err.Error(), "recover") {
		t.Errorf("error = %v", err)
	}
	if f.journal(t) != before {
		t.Errorf("journal = %s", f.journal(t))
	}
	f.readsBack(t)
}

func TestCredentialAfterASeparatorIsNoName(t *testing.T) {
	t.Parallel()
	for _, credential := range []string{"sk-0123456789abcdef", "ghp_0123456789abcdef", "github_pat_0123456789abcdef", "xoxb-0123456789abcdef", "AKIA0123456789ABCDEF"} {
		for _, separator := range []string{".", "_", ":", "-"} {
			text := "x" + separator + credential
			f := setup(t, side, true)
			f.change.Launch = text
			if _, err := f.do(t.Context()); err == nil || strings.Contains(err.Error(), credential) || f.journal(t) != "" {
				t.Errorf("launch %s: %v", text, err)
			}
			f = setup(t, side, true)
			f.change.Host = text
			if _, err := f.do(t.Context()); err == nil || strings.Contains(err.Error(), credential) || f.journal(t) != "" {
				t.Errorf("host %s: %v", text, err)
			}
			f = setup(t, side, true, onService("chat", func(s *service) { s.Launch = known(text) }))
			if _, err := f.do(t.Context()); err == nil || strings.Contains(err.Error(), credential) || f.journal(t) != "" {
				t.Errorf("read %s: %v", text, err)
			}
		}
	}
	for _, name := range []string{"disk-cache-optimized-large", "task-runner-for-long-jobs", "a.disk-cache-optimized-large"} {
		f := setup(t, side, true)
		f.Edit(func(h *host) { h.Launches[name] = h.Launches["new"] })
		f.change.Host, f.change.Launch = name, name
		if _, err := f.do(t.Context()); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A function that ends without returning did not succeed.
func TestFunctionThatDoesNotReturnHasFailed(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, mode string, keep bool) {
		f := setup(t, mode, keep)
		f.change.Run = func(context.Context) error {
			runtime.Goexit()
			return nil
		}
		result, err := f.do(t.Context())
		step, ok := errors.AsType[*aiserving.StepError](err)
		if !ok || step.Step != aiserving.StepFunction || !result.Ran || result.Function == nil || result.State != aiserving.StateRestored {
			t.Errorf("%+v, %v", result, err)
		}
		f.asBefore(t)
	})
}

func TestFakeSurvivesAPanicInTheStartHook(t *testing.T) {
	t.Parallel()
	f := setup(t, fresh, true)
	f.OnStart = func(string, *service) { panic(errDied) }
	if !dies(func() { _, _ = f.do(t.Context()) }) {
		t.Fatal("the switch did not end")
	}
	f.OnStart = nil
	if get(f.Host().Services["chat"].State) == aiserving.Running {
		t.Error("the instance runs")
	}
	if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored {
		t.Errorf("recover = %+v, %v", result, err)
	}
}

func TestFakeCountsOnFromAnEditedHost(t *testing.T) {
	t.Parallel()
	first := setup(t, fresh, true)
	if _, err := first.do(t.Context()); err != nil {
		t.Fatal(err)
	}
	f := setup(t, exclusive, false)
	f.Edit(func(h *host) { *h = first.Host() })
	f.before = f.Host()
	f.change.Seen = "started-1"
	f.change.Launch = "old"
	if result, err := f.do(t.Context()); err != nil || result.State != aiserving.StateRestored {
		t.Fatalf("%+v, %v, %q", result, err, f.changes())
	}
	if got := f.changes(); !slices.Contains(got, "stop chat started-2") || get(f.Host().Services["chat"].Generation) != "started-3" {
		t.Errorf("changes = %q", got)
	}
	// Also when the edited instance is gone by the time of the start.
	g := setup(t, fresh, true)
	g.Edit(func(h *host) { h.Services["chat"] = instance("started-7", "old", 8000, 0) })
	g.Edit(func(h *host) { h.Services["chat"] = service{State: known(aiserving.Stopped)} })
	if err := g.Start(t.Context(), "chat", "new", "op"); err != nil || get(g.Host().Services["chat"].Generation) != "started-8" {
		t.Errorf("%v, %+v", err, g.Host().Services["chat"])
	}
}

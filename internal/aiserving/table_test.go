package aiserving_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/aiserving"
	"github.com/STAIxBWLB/dotfiles/internal/aiserving/servingtest"
)

// The decisions of a switch and its restore: what one reading can allow.
const (
	policyNo   = "policy no"   // on the old instance
	stopOld    = "stop old"    //
	startNew   = "start new"   //
	call       = "call"        // of the function
	goOn       = "go on"       // after the function, seen by the watch
	policyKeep = "policy keep" // on the new instance
	settleKept = "kept"        //
	stopNew    = "stop new"    // from here on the restore
	startOld   = "start old"   //
	policyOld  = "policy old"  //
	settleBack = "restored"    //
)

var letters = map[string]string{side: "s", exclusive: "x", fresh: "f"}

func decision(r servingtest.Received) string {
	switch {
	case r.Policy == aiserving.RestartNo:
		return policyNo
	case r.Policy == "unless-stopped":
		return policyKeep
	case r.Kind == aiserving.KindRestart:
		return policyOld
	case r.Kind == aiserving.KindStop && r.Target == "old-1":
		return stopOld
	case r.Kind == aiserving.KindStop:
		return stopNew
	case r.Target == "old":
		return startOld
	}
	return startNew
}

// needs says which decisions need a condition, with the modes in which they do:
// s is side-by-side, x exclusive, f a start.
type needs map[string]string

func onLaunched(launch string, edit func(*service)) func(*host) {
	return func(h *host) {
		for _, name := range []string{"chat", "chat-2"} {
			if s, ok := h.Services[name]; ok && get(s.State) == aiserving.Running && get(s.Launch) == launch {
				onService(name, edit)(h)
			}
		}
	}
}

// whenFree puts a service under a name of the switch where nothing runs.
func whenFree(name string, s service) func(*host) {
	return func(h *host) {
		if get(h.Services[name].State) != aiserving.Running {
			h.Services[name] = s
		}
	}
}

// condition is something that is false or unknown in a reading, with the
// decisions that need it.
type condition struct {
	spoil func(*host)
	needs needs
}

func conditions() map[string]condition {
	type (
		launchState = aiserving.LaunchState
		deviceState = aiserving.DeviceState
	)
	var (
		noBool  aiserving.Value[bool]
		noText  aiserving.Value[string]
		noInt   aiserving.Value[int64]
		noPort  aiserving.Value[int]
		noState aiserving.Value[aiserving.RunState]

		toStart     = needs{policyNo: "x", stopOld: "x", startNew: "sxf"}
		device      = needs{policyNo: "sx", stopOld: "sx", startNew: "sxf", call: "sxf", goOn: "sxf", policyKeep: "sxf", settleKept: "sxf"}
		others      = needs{policyNo: "sx", stopOld: "sx", startNew: "sxf", call: "sxf", goOn: "sxf", policyKeep: "sxf", settleKept: "sxf", settleBack: "sxf"}
		oldHealth   = needs{policyNo: "sx", stopOld: "sx", startNew: "s", call: "s", goOn: "s", settleBack: "sx"}
		toRetire    = needs{policyNo: "sx", stopOld: "sx"}
		toBringBack = needs{policyNo: "sx", stopOld: "sx", startOld: "x"}
		newHealth   = needs{call: "sxf", goOn: "sxf", policyNo: "s", stopOld: "s", policyKeep: "sxf", settleKept: "sxf"}
		newKnown    = needs{call: "sxf", goOn: "sxf", policyNo: "s", stopOld: "s", policyKeep: "sxf", settleKept: "sxf", stopNew: "sxf"}
		oldName     = needs{startNew: "xf", policyKeep: "s", settleKept: "s", startOld: "x", settleBack: "f"}
	)
	foreign := func(edit func(*service)) service {
		s := instance("foreign-1", "old", 9000, 0)
		s.Op = known("somebody")
		if edit != nil {
			edit(&s)
		}
		return s
	}
	return map[string]condition{
		"no new launch":      {spoilReplacement["no new launch"], toStart},
		"new launch gone":    {spoilReplacement["new launch gone"], toStart},
		"new launch?":        {spoilReplacement["new launch?"], toStart},
		"new revision?":      {spoilReplacement["new revision?"], toStart},
		"new port taken":     {spoilReplacement["new port taken"], toStart},
		"new port?":          {spoilReplacement["new port?"], toStart},
		"new memory?":        {spoilReplacement["new memory?"], toStart},
		"new device memory?": {spoilReplacement["new device memory?"], toStart},
		"port of old":        {onLaunch("new", func(l *launchState) { l.Port = known(8000) }), needs{startNew: "s"}},
		"old port?":          {onLaunched("old", func(s *service) { s.Port = noPort }), needs{startNew: "s"}},
		"memory":             {onDevice(func(d *deviceState) { d.FreeBytes = known[int64](9) }), toStart},
		"free memory?":       {onDevice(func(d *deviceState) { d.FreeBytes = noInt }), toStart},
		"held memory?":       {onLaunched("old", func(s *service) { s.Memory = nil }), needs{policyNo: "x", stopOld: "x"}},
		"neighbor port?":     {spoilReplacement["neighbor port?"], toStart},

		"no device":          {spoilReplacement["no device"], device},
		"device not allowed": {spoilReplacement["device not allowed"], device},
		"device allowed?":    {spoilReplacement["device allowed?"], device},
		"device not healthy": {spoilReplacement["device not healthy"], device},
		"device healthy?":    {spoilReplacement["device healthy?"], device},

		"neighbor not well":     {spoilReplacement["neighbor not well"], others},
		"neighbor health?":      {spoilReplacement["neighbor health?"], others},
		"neighbor restarted":    {spoilReplacement["neighbor restarted"], others},
		"neighbor generation?":  {spoilReplacement["neighbor gen?"], others},
		"neighbor stopped":      {spoilReplacement["neighbor stopped"], others},
		"neighbor state?":       {spoilReplacement["neighbor state?"], others},
		"unplanned, running":    {spoilReplacement["unplanned service"], others},
		"unplanned, stopped":    {spoilReplacement["unplanned, stopped"], others},
		"unplanned, state?":     {spoilReplacement["unplanned, unknown?"], others},
		"old not healthy":       {onLaunched("old", func(s *service) { s.Healthy = known(false) }), oldHealth},
		"old health?":           {onLaunched("old", func(s *service) { s.Healthy = noBool }), oldHealth},
		"old restarted":         {onLaunched("old", func(s *service) { s.Generation = known("old-2") }), oldHealth},
		"old generation?":       {onLaunched("old", func(s *service) { s.Generation = noText }), oldHealth},
		"old state?":            {onLaunched("old", func(s *service) { s.State = noState }), oldHealth},
		"old stopped":           {onLaunched("old", func(s *service) { s.State = known(aiserving.Stopped) }), needs{policyNo: "sx", stopOld: "sx", startNew: "s", call: "s", goOn: "s", settleBack: "sx"}},
		"other live revision":   {onLaunched("old", func(s *service) { s.Revision = known("rev-other") }), toRetire},
		"live revision?":        {onLaunched("old", func(s *service) { s.Revision = noText }), toRetire},
		"running requests?":     {onLaunched("old", func(s *service) { s.Running = noInt }), toRetire},
		"queued requests?":      {onLaunched("old", func(s *service) { s.Queued = noInt }), toRetire},
		"running requests":      {onLaunched("old", func(s *service) { s.Running = known[int64](1) }), needs{stopOld: "sx"}},
		"queued requests":       {onLaunched("old", func(s *service) { s.Queued = known[int64](1) }), needs{stopOld: "sx"}},
		"no old launch":         {func(h *host) { delete(h.Launches, "old") }, toBringBack},
		"old launch gone":       {spoilReplacement["old launch gone"], toBringBack},
		"old launch?":           {spoilReplacement["old launch?"], toBringBack},
		"old launch revision?":  {spoilReplacement["old revision?"], toBringBack},
		"old policy changed":    {onLaunched("old", func(s *service) { s.Restart = known("on-failure") }), needs{policyNo: "sx", settleBack: "sx"}},
		"old policy?":           {onLaunched("old", func(s *service) { s.Restart = noText }), needs{policyNo: "sx", policyOld: "x", settleBack: "sx"}},
		"old operation?":        {onLaunched("old", func(s *service) { s.Op = noText }), needs{policyOld: "x"}},
		"new not healthy":       {onLaunched("new", func(s *service) { s.Healthy = known(false) }), newHealth},
		"new health?":           {onLaunched("new", func(s *service) { s.Healthy = noBool }), newHealth},
		"new restarted":         {onLaunched("new", func(s *service) { s.Generation = known("again-1") }), newHealth},
		"new generation?":       {onLaunched("new", func(s *service) { s.Generation = noText }), newKnown},
		"new state?":            {onLaunched("new", func(s *service) { s.State = noState }), newKnown},
		"new operation?":        {onLaunched("new", func(s *service) { s.Op = noText }), needs{policyNo: "s", stopOld: "s", policyKeep: "sxf", stopNew: "sxf"}},
		"new policy changed":    {onLaunched("new", func(s *service) { s.Restart = known("on-failure") }), needs{policyKeep: "sxf", settleKept: "sxf"}},
		"new policy?":           {onLaunched("new", func(s *service) { s.Restart = noText }), needs{policyKeep: "sxf", settleKept: "sxf"}},
		"old name taken":        {whenFree("chat", foreign(nil)), oldName},
		"old name, operation?":  {whenFree("chat", foreign(func(s *service) { s.Op = noText })), oldName},
		"old name, generation?": {whenFree("chat", foreign(func(s *service) { s.Generation = noText })), oldName},
		"old name, state?":      {whenFree("chat", foreign(func(s *service) { s.State = noState })), oldName},
		"old one is back":       {whenFree("chat", instance("old-1", "old", 8000, 0)), oldName},
		"second name taken":     {whenFree("chat-2", foreign(nil)), needs{startNew: "s"}},
		"second name, state?":   {whenFree("chat-2", foreign(func(s *service) { s.State = noState })), needs{startNew: "s", settleBack: "s"}},
	}
}

// Each condition is broken in one reading, which may then not allow what needs
// it.
func TestEachReadingNeedsItsConditions(t *testing.T) {
	t.Parallel()
	// The modes in which a decision is made. The test below checks it.
	made := needs{policyNo: "sx", stopOld: "sx", startNew: "sxf", call: "sxf", goOn: "sxf", policyKeep: "sxf", settleKept: "sxf",
		stopNew: "sxf", startOld: "x", policyOld: "x", settleBack: "sxf"}
	t.Run("the decisions are made", func(t *testing.T) {
		seen := needs{}
		each(t, func(t *testing.T, mode string, keep bool) {
			f := setup(t, mode, keep)
			f.Before = func(_ int, r servingtest.Received) { seen[decision(r)] += letters[mode] }
			if _, err := f.do(t.Context()); err != nil {
				t.Error(err)
			}
		})
		for what, in := range made {
			for _, letter := range in {
				if changes := what != call && what != goOn && what != settleKept && what != settleBack; changes != strings.ContainsRune(seen[what], letter) {
					t.Errorf("%q in mode %c: %v", what, letter, !changes)
				}
			}
		}
	})
	for name, row := range conditions() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for what, in := range row.needs {
				for _, letter := range in {
					if !strings.ContainsRune(made[what], letter) {
						t.Errorf("%q is not made in mode %c", what, letter)
					}
				}
			}
			each(t, func(t *testing.T, mode string, keep bool) {
				letter := letters[mode]
				needed := func(what string) bool { return strings.Contains(row.needs[what], letter) }
				for at := 1; ; at++ {
					f := setup(t, mode, keep)
					bad, hit := false, false
					wrong := func(what string) {
						if needed(what) {
							t.Errorf("reading %d allowed %q", at, what)
						}
					}
					// The reading after the probe allows the call, and those up to
					// the next change allow to go on. The function itself runs
					// beside them and tells nothing about the order.
					looks, first, look := 0, false, false
					f.OnProbe = func(launch string, _ *aiserving.Answer) error {
						if launch == "new" {
							looks = 1
						}
						return nil
					}
					f.OnInspect = func(n int, h *host) error {
						if bad = n == at; bad {
							hit = true
							first, look = looks == 1, looks > 1
							row.spoil(h)
						}
						if looks > 0 {
							looks++
						}
						return nil
					}
					f.Before = func(_ int, r servingtest.Received) {
						what := decision(r)
						if bad {
							wrong(what)
						}
						if look && slices.Contains([]string{policyNo, stopOld, policyKeep}, what) {
							wrong(goOn)
						}
						looks, look = 0, false
					}
					result, _ := f.do(t.Context())
					if !hit {
						return
					}
					if first && result.Ran {
						wrong(call)
					}
					if bad && result.State == aiserving.StateKept {
						wrong(settleKept)
					}
					if bad && result.State == aiserving.StateRestored {
						wrong(settleBack)
					}
				}
			})
		})
	}
}

// The name of the old instance is taken after its stop, from the n-th reading
// on. The new instance never gets the lasting policy then.
func TestOldNameTakenBeforeTheKeepPolicy(t *testing.T) {
	t.Parallel()
	unknown := instance("foreign-1", "old", 9000, 0)
	unknown.Op = aiserving.Value[string]{}
	foreign := instance("foreign-1", "old", 9000, 0)
	foreign.Op = known("somebody")
	for name, s := range map[string]service{"foreign": foreign, "unknown": unknown} {
		t.Run(name, func(t *testing.T) {
			for from := 1; ; from++ {
				f := setup(t, side, true)
				after, taken, lasting := 0, false, false
				f.OnInspect = func(_ int, h *host) error {
					if len(f.Received()) >= 3 && !lasting {
						if after++; after == from {
							taken = true
							f.Edit(func(h *host) { h.Services["chat"] = s })
							h.Services["chat"] = s
						}
					}
					return nil
				}
				f.Before = func(_ int, r servingtest.Received) {
					if decision(r) == policyKeep {
						lasting = true
						if taken {
							t.Errorf("from reading %d after the stop: %s was sent", from, r)
						}
					}
				}
				result, err := f.do(t.Context())
				if !taken {
					if from < 3 {
						t.Errorf("%d readings", from)
					}
					return
				}
				if err == nil || result.State != aiserving.StateRecoveryRequired || get(f.Host().Services["chat-2"].Restart) != aiserving.RestartNo {
					t.Errorf("from reading %d: %+v, %v, %+v", from, result, err, f.Host().Services["chat-2"])
				}
				if got := f.Host().Services["chat"]; get(got.Generation) != "foreign-1" {
					t.Errorf("chat = %+v", got)
				}
			}
		})
	}
}

// tellingClock reports each question for the time. A journal write asks first.
type tellingClock struct {
	aiserving.Clock
	asked func()
}

func (c tellingClock) Now() time.Time {
	c.asked()
	return c.Clock.Now()
}

// Canceled after the last reading, before the write that settles the entry as
// kept: the state from before comes back. Its writes go on after that.
func TestCancelBeforeTheKeptWrite(t *testing.T) {
	t.Parallel()
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			f := setup(t, mode, true)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			armed, canceled, writes := false, false, 0
			f.rt.Clock = tellingClock{f.rt.Clock, func() {
				if armed && !canceled {
					canceled = true
					cancel()
				}
			}}
			f.rt = aiserving.OnSave(f.rt, func() {
				if canceled {
					writes++
				}
				last := f.Received()
				armed = len(last) > 0 && decision(last[len(last)-1]) == policyKeep
			})
			result, err := f.do(ctx)
			step, ok := errors.AsType[*aiserving.StepError](err)
			if !canceled || !ok || step.Step != aiserving.StepKeep || !errors.Is(err, context.Canceled) || result.State != aiserving.StateRestored || result.Restore != nil {
				t.Errorf("canceled = %v, result = %+v, %v", canceled, result, err)
			}
			if writes < 3 || strings.Contains(f.journal(t), `"kept"`) {
				t.Errorf("%d writes after it, journal %s", writes, f.journal(t))
			}
			f.asBefore(t)
		})
	}
}

// Canceled at each write of a restore: all of them still succeed.
func TestCancelDuringTheRestoreWrites(t *testing.T) {
	t.Parallel()
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			for at := 1; ; at++ {
				f := setup(t, mode, false)
				ctx, cancel := context.WithCancel(t.Context())
				count := 0
				f.rt.Clock = tellingClock{f.rt.Clock, func() {
					if strings.Contains(f.journal(t), `"restoring"`) {
						if count++; count == at {
							cancel()
						}
					}
				}}
				result, err := f.do(ctx)
				cancel()
				if result.State != aiserving.StateRestored || err != nil {
					t.Errorf("question %d: %+v, %v", at, result, err)
				}
				f.asBefore(t)
				if count < at {
					return
				}
			}
		})
	}
}

// The lock helper removes the directory to which it moves an abandoned lock.
func TestLeftoverOfATakeover(t *testing.T) {
	t.Parallel()
	name := fmt.Sprintf("serving.lock.stale.%d", os.Getpid())
	abandoned := func(t *testing.T, f *fixture) {
		t.Helper()
		lock := filepath.Join(f.rt.Dir, "serving.lock")
		if err := errors.Join(os.Mkdir(lock, 0o700), os.WriteFile(filepath.Join(lock, "lock.pid"), []byte("999999999"), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	for kind, put := range map[string]func(path string) (string, error){
		"directory": func(path string) (string, error) {
			note := filepath.Join(path, "note")
			return note, errors.Join(os.Mkdir(path, 0o700), os.WriteFile(note, []byte("mine"), 0o600))
		},
		"file": func(path string) (string, error) { return path, os.WriteFile(path, []byte("mine"), 0o600) },
	} {
		t.Run(kind, func(t *testing.T) {
			f := setup(t, side, true)
			abandoned(t, f)
			note, err := put(filepath.Join(f.rt.Dir, name))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.recover(); !errors.Is(err, aiserving.ErrJournal) || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "Move it away") || strings.Contains(err.Error(), f.rt.Dir) {
				t.Errorf("error = %v", err)
			}
			if data, err := os.ReadFile(note); err != nil || string(data) != "mine" {
				t.Errorf("content = %q, %v", data, err)
			}
		})
	}
	t.Run("genuine", func(t *testing.T) {
		f := setup(t, side, true)
		abandoned(t, f)
		left := filepath.Join(f.rt.Dir, name)
		if err := errors.Join(os.Mkdir(left, 0o700), os.WriteFile(filepath.Join(left, "lock.pid"), []byte("999999999"), 0o600)); err != nil {
			t.Fatal(err)
		}
		if _, err := f.do(t.Context()); err != nil {
			t.Error(err)
		}
		if _, err := os.Lstat(left); !os.IsNotExist(err) {
			t.Errorf("the leftover is still there: %v", err)
		}
	})
}

// A hook of the fake may look at it, and what it changes on the host counts.
func TestFakeStartHookMayUseTheFake(t *testing.T) {
	t.Parallel()
	f := setup(t, fresh, true)
	f.OnStart = func(string, *service) {
		if len(f.Received()) != 1 || get(f.Host().Services["chat"].State) != aiserving.Stopped {
			t.Errorf("in the hook: %q, %+v", f.changes(), f.Host())
		}
	}
	if err := f.Start(t.Context(), "chat", "new", "op"); err != nil || get(f.Host().Services["chat"].Launch) != "new" {
		t.Errorf("start: %v, %+v", err, f.Host())
	}
	for name, edit := range map[string]func(*host){
		"name taken":  func(h *host) { h.Services["chat"] = instance("foreign-1", "old", 9000, 0) },
		"launch gone": onLaunch("new", func(l *aiserving.LaunchState) { l.Available = known(false) }),
	} {
		f := setup(t, fresh, true)
		f.OnStart = func(string, *service) { f.Edit(edit) }
		if err := f.Start(t.Context(), "chat", "new", "op"); err == nil || get(f.Host().Services["chat"].Launch) == "new" {
			t.Errorf("%s: %v, %+v", name, err, f.Host().Services["chat"])
		}
	}
}

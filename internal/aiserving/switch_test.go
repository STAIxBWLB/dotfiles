package aiserving_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/aiserving"
	"github.com/STAIxBWLB/dotfiles/internal/aiserving/servingtest"
)

type (
	host    = aiserving.HostState
	service = aiserving.ServiceState
)

func known[T any](v T) aiserving.Value[T] { return aiserving.Known(v) }

func get[T any](v aiserving.Value[T]) T {
	value, _ := v.Get()
	return value
}

const (
	side      = "side-by-side"
	exclusive = "exclusive"
	fresh     = "start" // the service does not run before
)

var modes = []string{side, exclusive, fresh}

var timing = aiserving.Timing{Idle: 30 * time.Second, Healthy: 60 * time.Second, Probe: 5 * time.Second, Restore: 300 * time.Second, Interval: time.Second}

func instance(generation, launch string, port int, bytes int64) service {
	return service{
		State: known(aiserving.Running), Generation: known(generation), Op: known(""), Launch: known(launch), Revision: known("rev-" + launch),
		Port: known(port), Memory: map[string]aiserving.Value[int64]{"gpu-0": known(bytes)}, Restart: known("always"),
		Healthy: known(true), Running: known[int64](0), Queued: known[int64](0),
	}
}

func launch(name string, port int, bytes int64) aiserving.LaunchState {
	return aiserving.LaunchState{Available: known(true), Revision: known("rev-" + name), Port: known(port), Memory: map[string]aiserving.Value[int64]{"gpu-0": known(bytes)}}
}

// fixture is a host with the services chat and embed, and a change of chat.
type fixture struct {
	*servingtest.Runtime
	rt     aiserving.Runtime
	change aiserving.Change
	before host
	ran    atomic.Int32
}

func setup(t *testing.T, mode string, keep bool, edits ...func(*host)) *fixture {
	t.Helper()
	h := host{
		Devices:  map[string]aiserving.DeviceState{"gpu-0": {TotalBytes: known[int64](200), FreeBytes: known[int64](100), Allowed: known(true), Healthy: known(true)}},
		Services: map[string]service{"chat": instance("old-1", "old", 8000, 60), "embed": instance("embed-1", "embed", 8001, 40)},
		Launches: map[string]aiserving.LaunchState{"old": launch("old", 8000, 60), "new": launch("new", 8002, 70), "embed": launch("embed", 8001, 40)},
	}
	f := &fixture{change: aiserving.Change{
		Host: "box", Service: "chat", Seen: "old-1", Launch: "new", Transition: aiserving.Transition(mode), Second: "chat-2",
		Others: []string{"embed"}, Keep: keep, Restart: "unless-stopped", Timing: timing,
	}}
	if mode == fresh {
		h.Services["chat"] = service{State: known(aiserving.Stopped)}
		f.change.Seen, f.change.Transition = "", aiserving.Exclusive
	}
	for _, edit := range edits {
		edit(&h)
	}
	f.change.Run = func(context.Context) error {
		f.ran.Add(1)
		return nil
	}
	f.Runtime = servingtest.New(h)
	dir := filepath.Join(t.TempDir(), "journal")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	f.rt = aiserving.OnSave(aiserving.Runtime{Adapter: f.Runtime, Dir: dir, Clock: f.Clock}, nil)
	f.before = f.Host()
	return f
}

func (f *fixture) do(ctx context.Context) (aiserving.Result, error) {
	return aiserving.Switch(ctx, f.rt, f.change)
}

func (f *fixture) recover() (aiserving.Result, error) {
	return aiserving.Recover(context.Background(), f.rt, "box", timing)
}

func (f *fixture) journal(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.rt.Dir, "serving.json"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

func (f *fixture) changes() []string {
	var out []string
	for _, r := range f.Received() {
		out = append(out, r.String())
	}
	return out
}

// asBefore compares the host with the one before the switch, without the
// generation of a restarted service.
func (f *fixture) asBefore(t *testing.T) {
	t.Helper()
	now := f.Host()
	if !reflect.DeepEqual(now.Services["embed"], f.before.Services["embed"]) || !reflect.DeepEqual(now.Devices, f.before.Devices) {
		t.Errorf("embed or a device differs: %+v", now)
	}
	if get(now.Services["chat-2"].State) == aiserving.Running {
		t.Error("the second service still runs")
	}
	got, want := now.Services["chat"], f.before.Services["chat"]
	if get(got.State) != get(want.State) || got.Launch != want.Launch || got.Revision != want.Revision || got.Restart != want.Restart || got.Healthy != want.Healthy {
		t.Errorf("chat = %+v, want %+v", got, want)
	}
}

// kept checks that the new instance alone is in place.
func (f *fixture) kept(t *testing.T) {
	t.Helper()
	name, now := "chat", f.Host()
	if f.change.Transition == aiserving.SideBySide {
		name = "chat-2"
		if get(now.Services["chat"].State) == aiserving.Running {
			t.Error("the old instance still runs")
		}
	}
	if s := now.Services[name]; get(s.Launch) != "new" || get(s.Restart) != "unless-stopped" {
		t.Errorf("%s = %+v", name, s)
	}
	if !reflect.DeepEqual(now.Services["embed"], f.before.Services["embed"]) {
		t.Errorf("embed = %+v", now.Services["embed"])
	}
}

// once checks that no change was received twice.
func (f *fixture) once(t *testing.T) {
	t.Helper()
	seen := map[string]bool{}
	for _, r := range f.Received() {
		if seen[r.Op] || seen[r.String()] || r.Op == "" {
			t.Errorf("received twice: %s in %q", r, f.changes())
		}
		seen[r.Op], seen[r.String()] = true, true
	}
}

// private checks that nothing of the adapter's error text is kept or shown.
func (f *fixture) private(t *testing.T, errs ...error) {
	t.Helper()
	text := f.journal(t) + fmt.Sprint(errs)
	for _, part := range []string{"secret", "192.0.2.7", "api-key", "http"} {
		if strings.Contains(text, part) {
			t.Errorf("%q is in %s", part, text)
		}
	}
}

func each(t *testing.T, test func(t *testing.T, mode string, keep bool)) {
	for _, mode := range modes {
		for _, keep := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/keep=%v", mode, keep), func(t *testing.T) { test(t, mode, keep) })
		}
	}
}

func TestChangesArriveInOrder(t *testing.T) {
	t.Parallel()
	retire := []string{"set-restart chat old-1 no", "stop chat old-1"}
	want := map[string][]string{
		side + "/true":       {"start chat-2 new", retire[0], retire[1], "set-restart chat-2 started-1 unless-stopped"},
		side + "/false":      {"start chat-2 new", "stop chat-2 started-1"},
		exclusive + "/true":  {retire[0], retire[1], "start chat new", "set-restart chat started-1 unless-stopped"},
		exclusive + "/false": {retire[0], retire[1], "start chat new", "stop chat started-1", "start chat old", "set-restart chat started-2 always"},
		fresh + "/true":      {"start chat new", "set-restart chat started-1 unless-stopped"},
		fresh + "/false":     {"start chat new", "stop chat started-1"},
	}
	each(t, func(t *testing.T, mode string, keep bool) {
		f := setup(t, mode, keep)
		result, err := f.do(t.Context())
		if err != nil || !result.Ran || f.ran.Load() != 1 || result.Function != nil || result.Restore != nil {
			t.Fatalf("result = %+v, %v", result, err)
		}
		if got := f.changes(); !slices.Equal(got, want[fmt.Sprintf("%s/%v", mode, keep)]) {
			t.Errorf("changes = %q", got)
		}
		if keep {
			f.kept(t)
		} else {
			f.asBefore(t)
		}
		if state := map[bool]aiserving.EntryState{true: aiserving.StateKept, false: aiserving.StateRestored}[keep]; result.State != state {
			t.Errorf("state = %s", result.State)
		}
		sent := len(f.Received())
		if result, err := f.recover(); err != nil || !result.State.Settled() || len(f.Received()) != sent {
			t.Errorf("recover = %+v, %v", result, err)
		}
	})
}

// edits of one service, device or launch.
func onService(name string, edit func(*service)) func(*host) {
	return func(h *host) { s := h.Services[name]; edit(&s); h.Services[name] = s }
}

func onDevice(edit func(*aiserving.DeviceState)) func(*host) {
	return func(h *host) { d := h.Devices["gpu-0"]; edit(&d); h.Devices["gpu-0"] = d }
}

func onLaunch(name string, edit func(*aiserving.LaunchState)) func(*host) {
	return func(h *host) { l := h.Launches[name]; edit(&l); h.Launches[name] = l }
}

func TestRefusalsReceiveNoChange(t *testing.T) {
	t.Parallel()
	var (
		noInt    aiserving.Value[int64]
		noBool   aiserving.Value[bool]
		noText   aiserving.Value[string]
		noPort   aiserving.Value[int]
		noState  aiserving.Value[aiserving.RunState]
		all      = modes
		replaces = []string{side, exclusive}
	)
	type refusal struct {
		reason aiserving.Reason
		modes  []string
		edit   func(*host)
	}
	for name, tc := range map[string]refusal{
		"other generation":     {aiserving.ReasonChanged, replaces, onService("chat", func(s *service) { s.Generation = known("old-2") })},
		"stopped since":        {aiserving.ReasonChanged, replaces, onService("chat", func(s *service) { s.State = known(aiserving.Stopped) })},
		"runs since":           {aiserving.ReasonChanged, []string{fresh}, func(h *host) { h.Services["chat"] = instance("x", "old", 8000, 1) }},
		"unnamed service":      {aiserving.ReasonChanged, all, func(h *host) { h.Services["other"] = instance("x", "old", 9000, 1) }},
		"second name taken":    {aiserving.ReasonChanged, []string{side}, func(h *host) { h.Services["chat-2"] = instance("x", "old", 9000, 1) }},
		"no launch":            {aiserving.ReasonLaunch, all, func(h *host) { delete(h.Launches, "new") }},
		"launch gone":          {aiserving.ReasonLaunch, all, onLaunch("new", func(l *aiserving.LaunchState) { l.Available = known(false) })},
		"no old launch":        {aiserving.ReasonLaunch, replaces, func(h *host) { delete(h.Launches, "old") }},
		"old launch gone":      {aiserving.ReasonLaunch, replaces, onLaunch("old", func(l *aiserving.LaunchState) { l.Available = known(false) })},
		"no device":            {aiserving.ReasonDevice, all, func(h *host) { delete(h.Devices, "gpu-0") }},
		"device not allowed":   {aiserving.ReasonDevice, all, onDevice(func(d *aiserving.DeviceState) { d.Allowed = known(false) })},
		"device not healthy":   {aiserving.ReasonDevice, all, onDevice(func(d *aiserving.DeviceState) { d.Healthy = known(false) })},
		"memory":               {aiserving.ReasonMemory, all, onDevice(func(d *aiserving.DeviceState) { d.FreeBytes = known[int64](9) })},
		"memory not added":     {aiserving.ReasonMemory, []string{side, fresh}, onDevice(func(d *aiserving.DeviceState) { d.FreeBytes = known[int64](10) })},
		"port of neighbor":     {aiserving.ReasonPort, all, onLaunch("new", func(l *aiserving.LaunchState) { l.Port = known(8001) })},
		"port of old":          {aiserving.ReasonPort, []string{side}, onLaunch("new", func(l *aiserving.LaunchState) { l.Port = known(8000) })},
		"running requests":     {aiserving.ReasonBusy, []string{exclusive}, onService("chat", func(s *service) { s.Running = known[int64](1) })},
		"queued requests":      {aiserving.ReasonBusy, []string{exclusive}, onService("chat", func(s *service) { s.Queued = known[int64](1) })},
		"old not healthy":      {aiserving.ReasonUnhealthy, replaces, onService("chat", func(s *service) { s.Healthy = known(false) })},
		"neighbor not well":    {aiserving.ReasonUnhealthy, all, onService("embed", func(s *service) { s.Healthy = known(false) })},
		"state?":               {aiserving.ReasonUnknown, all, onService("chat", func(s *service) { s.State = noState })},
		"generation?":          {aiserving.ReasonUnknown, replaces, onService("chat", func(s *service) { s.Generation = noText })},
		"launch?":              {aiserving.ReasonUnknown, replaces, onService("chat", func(s *service) { s.Launch = noText })},
		"restart?":             {aiserving.ReasonUnknown, replaces, onService("chat", func(s *service) { s.Restart = noText })},
		"health?":              {aiserving.ReasonUnknown, replaces, onService("chat", func(s *service) { s.Healthy = noBool })},
		"running?":             {aiserving.ReasonUnknown, []string{exclusive}, onService("chat", func(s *service) { s.Running = noInt })},
		"queued?":              {aiserving.ReasonUnknown, []string{exclusive}, onService("chat", func(s *service) { s.Queued = noInt })},
		"held memory?":         {aiserving.ReasonUnknown, []string{exclusive}, onService("chat", func(s *service) { s.Memory = nil })},
		"held on device?":      {aiserving.ReasonUnknown, []string{exclusive}, onService("chat", func(s *service) { s.Memory["gpu-0"] = noInt })},
		"old port?":            {aiserving.ReasonUnknown, []string{side}, onService("chat", func(s *service) { s.Port = noPort })},
		"second state?":        {aiserving.ReasonUnknown, []string{side}, func(h *host) { h.Services["chat-2"] = service{} }},
		"neighbor state?":      {aiserving.ReasonUnknown, all, onService("embed", func(s *service) { s.State = noState })},
		"neighbor gen?":        {aiserving.ReasonUnknown, all, onService("embed", func(s *service) { s.Generation = noText })},
		"neighbor health?":     {aiserving.ReasonUnknown, all, onService("embed", func(s *service) { s.Healthy = noBool })},
		"neighbor port?":       {aiserving.ReasonUnknown, all, onService("embed", func(s *service) { s.Port = noPort })},
		"available?":           {aiserving.ReasonUnknown, all, onLaunch("new", func(l *aiserving.LaunchState) { l.Available = noBool })},
		"revision?":            {aiserving.ReasonUnknown, all, onLaunch("new", func(l *aiserving.LaunchState) { l.Revision = noText })},
		"launch port?":         {aiserving.ReasonUnknown, all, onLaunch("new", func(l *aiserving.LaunchState) { l.Port = noPort })},
		"launch port < 0":      {aiserving.ReasonUnknown, all, onLaunch("new", func(l *aiserving.LaunchState) { l.Port = known(-1) })},
		"launch port > 65535":  {aiserving.ReasonUnknown, all, onLaunch("new", func(l *aiserving.LaunchState) { l.Port = known(65536) })},
		"old port > 65535":     {aiserving.ReasonUnknown, []string{side}, onService("chat", func(s *service) { s.Port = known(65536) })},
		"neighbor port < 0":    {aiserving.ReasonUnknown, all, onService("embed", func(s *service) { s.Port = known(-1) })},
		"launch memory?":       {aiserving.ReasonUnknown, all, onLaunch("new", func(l *aiserving.LaunchState) { l.Memory = nil })},
		"memory on device?":    {aiserving.ReasonUnknown, all, onLaunch("new", func(l *aiserving.LaunchState) { l.Memory["gpu-0"] = noInt })},
		"old available?":       {aiserving.ReasonUnknown, replaces, onLaunch("old", func(l *aiserving.LaunchState) { l.Available = noBool })},
		"other live revision":  {aiserving.ReasonLaunch, replaces, onService("chat", func(s *service) { s.Revision = known("rev-other") })},
		"live revision?":       {aiserving.ReasonUnknown, replaces, onService("chat", func(s *service) { s.Revision = noText })},
		"old revision?":        {aiserving.ReasonUnknown, replaces, onLaunch("old", func(l *aiserving.LaunchState) { l.Revision = noText })},
		"free memory?":         {aiserving.ReasonUnknown, all, onDevice(func(d *aiserving.DeviceState) { d.FreeBytes = noInt })},
		"device allowed?":      {aiserving.ReasonUnknown, all, onDevice(func(d *aiserving.DeviceState) { d.Allowed = noBool })},
		"device healthy?":      {aiserving.ReasonUnknown, all, onDevice(func(d *aiserving.DeviceState) { d.Healthy = noBool })},
		"negative free memory": {aiserving.ReasonUnknown, all, onDevice(func(d *aiserving.DeviceState) { d.FreeBytes = known[int64](-1) })},
	} {
		for _, mode := range tc.modes {
			t.Run(name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				f := setup(t, mode, true, tc.edit)
				_, err := f.do(t.Context())
				var refusal *aiserving.Refusal
				if !errors.As(err, &refusal) || refusal.Reason != tc.reason {
					t.Errorf("error = %v, want %s", err, tc.reason)
				}
				if len(f.Received()) != 0 || f.ran.Load() != 0 || f.journal(t) != "" {
					t.Errorf("changes = %q, journal = %s", f.changes(), f.journal(t))
				}
			})
		}
	}
	t.Run("exclusive adds the held memory", func(t *testing.T) {
		f := setup(t, exclusive, true, onDevice(func(d *aiserving.DeviceState) { d.FreeBytes = known[int64](10) }))
		if _, err := f.do(t.Context()); err != nil {
			t.Error(err)
		}
	})
	t.Run("failed reading", func(t *testing.T) {
		f := setup(t, side, true)
		f.OnInspect = func(int, *host) error { return errors.New(servingtest.Secret) }
		_, err := f.do(t.Context())
		if err == nil || len(f.Received()) != 0 {
			t.Errorf("error = %v", err)
		}
		f.private(t, err)
	})
	t.Run("names with an address", func(t *testing.T) {
		for _, edit := range []func(*host){
			onService("chat", func(s *service) { s.Launch = known(servingtest.Secret) }),
			func(h *host) { h.Services[servingtest.Secret] = service{} },
			func(h *host) { h.Devices[servingtest.Secret] = aiserving.DeviceState{} },
			func(h *host) { h.Launches[servingtest.Secret] = aiserving.LaunchState{} },
			onLaunch("new", func(l *aiserving.LaunchState) { l.Memory[servingtest.Secret] = known[int64](1) }),
		} {
			f := setup(t, side, true, edit)
			_, err := f.do(t.Context())
			if err == nil || len(f.Received()) != 0 {
				t.Errorf("error = %v", err)
			}
			f.private(t, err)
		}
	})
}

// The host changes between the first checks and the start.
func TestChecksAreRepeatedBeforeTheStart(t *testing.T) {
	t.Parallel()
	for reason, edit := range map[aiserving.Reason]func(*host){
		aiserving.ReasonMemory:    onDevice(func(d *aiserving.DeviceState) { d.FreeBytes = known[int64](1) }),
		aiserving.ReasonDevice:    onDevice(func(d *aiserving.DeviceState) { d.Healthy = known(false) }),
		aiserving.ReasonPort:      onService("embed", func(s *service) { s.Port = known(8002) }),
		aiserving.ReasonUnhealthy: onService("embed", func(s *service) { s.Healthy = known(false) }),
		aiserving.ReasonUnknown:   onDevice(func(d *aiserving.DeviceState) { d.FreeBytes = aiserving.Value[int64]{} }),
		aiserving.ReasonLaunch:    onLaunch("new", func(l *aiserving.LaunchState) { l.Available = known(false) }),
		aiserving.ReasonChanged:   func(h *host) { h.Services["other"] = instance("x", "old", 9000, 1) },
	} {
		for _, mode := range modes {
			t.Run(string(reason)+"/"+mode, func(t *testing.T) {
				f := setup(t, mode, true)
				f.OnInspect = func(n int, h *host) error {
					// Only the readings of step 5, not those of the restore.
					if mode == exclusive && len(f.Received()) == 2 || mode != exclusive && n == 2 {
						edit(h)
					}
					return nil
				}
				result, err := f.do(t.Context())
				var refusal *aiserving.Refusal
				if !errors.As(err, &refusal) || refusal.Reason != reason || result.Ran || result.State != aiserving.StateRestored {
					t.Errorf("result = %+v, %v", result, err)
				}
				for _, r := range f.Received() {
					if r.Target == "new" {
						t.Error("the launch was started")
					}
				}
				f.asBefore(t)
			})
		}
	}
}

func TestInvalidCallsReceiveNoChange(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*aiserving.Change){
		"host":          func(c *aiserving.Change) { c.Host = "http://x" },
		"same service":  func(c *aiserving.Change) { c.Second = "chat" },
		"twice":         func(c *aiserving.Change) { c.Others = []string{"embed", "embed"} },
		"no second":     func(c *aiserving.Change) { c.Second = "" },
		"launch":        func(c *aiserving.Change) { c.Launch = "--x y" },
		"no policy":     func(c *aiserving.Change) { c.Restart = "" },
		"transition":    func(c *aiserving.Change) { c.Transition = "" },
		"no function":   func(c *aiserving.Change) { c.Run = nil },
		"no time limit": func(c *aiserving.Change) { c.Timing.Restore = 0 },
	} {
		f := setup(t, side, true)
		edit(&f.change)
		if _, err := f.do(t.Context()); err == nil || len(f.Received()) != 0 || f.journal(t) != "" {
			t.Errorf("%s: %v", name, err)
		}
	}
	f := setup(t, side, true)
	if _, err := aiserving.Recover(t.Context(), f.rt, "Box", timing); err == nil {
		t.Error("recovery of an invalid host label")
	}
}

// The function runs until the watch cancels it.
func TestWatchCancelsTheFunction(t *testing.T) {
	t.Parallel()
	newName := map[string]string{side: "chat-2", exclusive: "chat", fresh: "chat"}
	type cause struct {
		modes []string
		edit  func(mode string) func(*host)
	}
	same := func(edit func(*host)) func(string) func(*host) { return func(string) func(*host) { return edit } }
	onNew := func(edit func(*service)) func(string) func(*host) {
		return func(mode string) func(*host) { return onService(newName[mode], edit) }
	}
	causes := map[string]cause{
		"new unhealthy":          {modes, onNew(func(s *service) { s.Healthy = known(false) })},
		"new health unknown":     {modes, onNew(func(s *service) { s.Healthy = aiserving.Value[bool]{} })},
		"new stopped":            {modes, onNew(func(s *service) { *s = service{State: known(aiserving.Stopped)} })},
		"new replaced":           {modes, onNew(func(s *service) { s.Generation = known("other-1") })},
		"old replaced":           {[]string{side}, same(onService("chat", func(s *service) { s.Generation = known("other-1") }))},
		"old unhealthy":          {[]string{side}, same(onService("chat", func(s *service) { s.Healthy = known(false) }))},
		"neighbor unhealthy":     {modes, same(onService("embed", func(s *service) { s.Healthy = known(false) }))},
		"neighbor restarted":     {modes, same(onService("embed", func(s *service) { s.Generation = known("embed-2") }))},
		"neighbor state unknown": {modes, same(onService("embed", func(s *service) { s.State = aiserving.Value[aiserving.RunState]{} }))},
		"device gone":            {modes, same(func(h *host) { delete(h.Devices, "gpu-0") })},
		"device not allowed":     {modes, same(onDevice(func(d *aiserving.DeviceState) { d.Allowed = known(false) }))},
		"device unhealthy":       {modes, same(onDevice(func(d *aiserving.DeviceState) { d.Healthy = known(false) }))},
		"device health unknown":  {modes, same(onDevice(func(d *aiserving.DeviceState) { d.Healthy = aiserving.Value[bool]{} }))},
		"failed reading":         {modes, nil},
	}
	for name, tc := range causes {
		for _, mode := range tc.modes {
			t.Run(name+"/"+mode, func(t *testing.T) {
				f := setup(t, mode, true)
				var broken atomic.Bool
				f.OnInspect = func(_ int, h *host) error {
					// One bad reading is enough, and the host is well again for
					// the restore.
					if !broken.CompareAndSwap(true, false) {
						return nil
					}
					if tc.edit == nil {
						return errors.New(servingtest.Secret)
					}
					tc.edit(mode)(h)
					return nil
				}
				f.change.Run = func(ctx context.Context) error {
					broken.Store(true)
					<-ctx.Done()
					return nil
				}
				result, err := f.do(t.Context())
				var step *aiserving.StepError
				if !errors.As(err, &step) || step.Step != aiserving.StepWatch || !result.Ran || result.Function != nil || result.State != aiserving.StateRestored {
					t.Errorf("result = %+v, %v", result, err)
				}
				f.asBefore(t)
				f.once(t)
				f.private(t, err)
			})
		}
	}
	t.Run("seen after the function", func(t *testing.T) {
		f := setup(t, exclusive, true)
		f.change.Run = func(context.Context) error {
			f.Edit(onService("embed", func(s *service) { s.Healthy = known(false) }))
			return nil
		}
		result, err := f.do(t.Context())
		// The neighbor is still not healthy, so the restore reports it too.
		var step *aiserving.StepError
		if !errors.As(err, &step) || step.Step != aiserving.StepWatch || result.Restore == nil || result.State != aiserving.StateRecoveryRequired {
			t.Errorf("result = %+v, %v", result, err)
		}
		f.Edit(onService("embed", func(s *service) { s.Healthy = known(true) }))
		if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored {
			t.Errorf("recover = %+v, %v", result, err)
		}
		f.asBefore(t)
	})
}

func TestFunctionErrorIsReturnedApart(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, mode string, keep bool) {
		f := setup(t, mode, keep)
		mine := errors.New(servingtest.Secret)
		f.change.Run = func(context.Context) error { return mine }
		result, err := f.do(t.Context())
		if err == nil || !errors.Is(result.Function, mine) || result.Restore != nil || result.State != aiserving.StateRestored {
			t.Errorf("result = %+v, %v", result, err)
		}
		f.asBefore(t)
		f.private(t, err)
	})
}

func TestProbeMustVerifyTheRevision(t *testing.T) {
	t.Parallel()
	for name, answer := range map[string]func(*aiserving.Answer) error{
		"other revision":   func(a *aiserving.Answer) error { a.Revision = known("rev-x"); return nil },
		"revision unknown": func(a *aiserving.Answer) error { a.Revision = aiserving.Value[string]{}; return nil },
		"fallback":         func(a *aiserving.Answer) error { a.Fallback = known(true); return nil },
		"fallback unknown": func(a *aiserving.Answer) error { a.Fallback = aiserving.Value[bool]{}; return nil },
		"cached":           func(a *aiserving.Answer) error { a.CachedTokens = known[int64](1); return nil },
		"cached unknown":   func(a *aiserving.Answer) error { a.CachedTokens = aiserving.Value[int64]{}; return nil },
		"error":            func(*aiserving.Answer) error { return errors.New(servingtest.Secret) },
	} {
		for _, mode := range modes {
			t.Run(name+"/"+mode, func(t *testing.T) {
				f := setup(t, mode, true)
				f.OnProbe = func(launch string, a *aiserving.Answer) error {
					if launch == "new" {
						return answer(a)
					}
					return nil
				}
				result, err := f.do(t.Context())
				if err == nil || result.Ran || f.ran.Load() != 0 || result.State != aiserving.StateRestored {
					t.Errorf("result = %+v, %v", result, err)
				}
				f.asBefore(t)
				f.private(t, err)
			})
		}
		t.Run(name+"/old instance", func(t *testing.T) {
			f := setup(t, exclusive, false)
			f.OnProbe = func(launch string, a *aiserving.Answer) error {
				if launch == "old" {
					return answer(a)
				}
				return nil
			}
			result, err := f.do(t.Context())
			if err == nil || result.Function != nil || !result.Ran || result.Restore == nil || result.State != aiserving.StateRecoveryRequired {
				t.Errorf("result = %+v, %v", result, err)
			}
			f.private(t, err)
		})
	}
}

// settle brings the host back when the restore failed, and checks the result.
func (f *fixture) settle(t *testing.T, result aiserving.Result, err error) {
	t.Helper()
	f.private(t, err)
	if err == nil {
		if result.State == aiserving.StateKept {
			f.kept(t)
			return
		}
		f.asBefore(t)
		return
	}
	if result.State == aiserving.StateRecoveryRequired {
		if result.Restore == nil || !strings.Contains(f.journal(t), `"failed_step": "`) {
			t.Errorf("a failed restore was not reported: %+v, %s", result, f.journal(t))
		}
		sent := len(f.Received())
		if _, err := f.do(context.Background()); !errors.Is(err, aiserving.ErrUnsettled) || len(f.Received()) != sent {
			t.Errorf("the next switch: %v", err)
		}
		f.Fault, f.OnInspect = nil, nil
		if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored {
			t.Errorf("recover = %+v, %v", result, err)
		}
	}
	f.asBefore(t)
}

func TestEachChangeWithAnError(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, mode string, keep bool) {
		for name, fault := range map[string]servingtest.Fault{
			"error, effect":    {Error: true},
			"error, no effect": {Error: true, NoEffect: true},
			"no effect":        {NoEffect: true},
			"hang, effect":     {Hang: true},
			"hang, no effect":  {Hang: true, NoEffect: true},
		} {
			for at := 1; ; at++ {
				f := setup(t, mode, keep)
				what := ""
				f.Fault = func(n int, r servingtest.Received) servingtest.Fault {
					if n != at {
						return servingtest.Fault{}
					}
					what = decision(r)
					return fault
				}
				result, err := f.do(t.Context())
				if what == "" {
					break
				}
				t.Run(fmt.Sprintf("%s/%d", name, at), func(t *testing.T) {
					f.once(t)
					// A change that is done counts, but not in the switch itself
					// when its call used up the limit.
					if good := !fault.NoEffect && (!fault.Hang || !isForward(what)); good != (err == nil) {
						t.Errorf("%s: %+v, %v", what, result, err)
					}
					f.settle(t, result, err)
				})
			}
		}
	})
}

func TestEachReadingFails(t *testing.T) {
	each(t, func(t *testing.T, mode string, keep bool) {
		for name, spoil := range map[string]func(*host) error{
			"error": func(*host) error { return errors.New(servingtest.Secret) },
			"unknown": func(h *host) error {
				for name := range h.Services {
					h.Services[name] = service{}
				}
				return nil
			},
		} {
			for at := 1; ; at++ {
				f := setup(t, mode, keep)
				hit := false
				f.OnInspect = func(n int, h *host) error {
					if n != at {
						return nil
					}
					hit = true
					return spoil(h)
				}
				result, err := f.do(t.Context())
				if !hit {
					break
				}
				t.Run(fmt.Sprintf("%s/%d", name, at), func(t *testing.T) {
					if err == nil {
						t.Errorf("result = %+v", result)
					}
					f.settle(t, result, err)
					f.once(t)
				})
			}
		}
	})
}

// watchedClock reports each time limit that is made.
type watchedClock struct {
	aiserving.Clock
	limit func(time.Duration)
}

func (c watchedClock) Limit(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	c.limit(d)
	return c.Clock.Limit(ctx, d)
}

func TestCancelAtEachPoint(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, mode string, keep bool) {
		for _, where := range []string{"reading", "journal", "change"} {
			for at := 1; ; at++ {
				f := setup(t, mode, keep)
				ctx, cancel := context.WithCancel(t.Context())
				// The restore has a time limit of its own, which nothing else has.
				restoring := false
				f.rt.Clock = watchedClock{f.rt.Clock, func(d time.Duration) { restoring = restoring || d == timing.Restore }}
				// late: the cancellation comes after the last journal write of a
				// kept switch, or while the state from before is restored anyway.
				// Only then the switch ends without an error.
				count, hit, late := 0, false, false
				point := func() {
					if count++; count == at {
						hit = true
						late = restoring || strings.Contains(f.journal(t), `"state": "kept"`)
						cancel()
					}
				}
				switch where {
				case "reading":
					f.OnInspect = func(int, *host) error { point(); return nil }
				case "journal":
					f.rt = aiserving.OnSave(f.rt, point)
				case "change":
					f.After = func(int, servingtest.Received) { point() }
				}
				result, err := f.do(ctx)
				cancel()
				if !hit {
					break
				}
				t.Run(fmt.Sprintf("%s/%d", where, at), func(t *testing.T) {
					f.once(t)
					if result.State == aiserving.StateRecoveryRequired || err != nil && !errors.Is(err, context.Canceled) {
						t.Errorf("result = %+v, %v", result, err)
					}
					if late != (err == nil) || !late && result.State == aiserving.StateKept {
						t.Errorf("late = %v, but %+v, %v", late, result, err)
					}
					f.settle(t, result, err)
				})
			}
		}
	})
}

func TestCanceledFunctionIsAwaited(t *testing.T) {
	t.Parallel()
	f := setup(t, exclusive, true)
	ctx, cancel := context.WithCancel(t.Context())
	var returned atomic.Bool
	f.change.Run = func(ctx context.Context) error {
		cancel()
		<-ctx.Done()
		for range 10_000 {
			runtime.Gosched() // A switch that does not wait would go on now.
		}
		returned.Store(true)
		return ctx.Err()
	}
	f.Before = func(_ int, r servingtest.Received) {
		if r.Target == "started-1" && !returned.Load() {
			t.Error("the restore began before the function returned")
		}
	}
	result, err := f.do(ctx)
	if !errors.Is(err, context.Canceled) || !returned.Load() || result.State != aiserving.StateRestored {
		t.Errorf("result = %+v, %v", result, err)
	}
	f.asBefore(t)
}

// isForward reports whether a decision is a change of the switch, not of its
// restore.
func isForward(what string) bool {
	return slices.Contains([]string{policyNo, stopOld, startNew, policyKeep}, what)
}

// A call takes effect but returns only when its limit has ended. That ends the
// switch, whichever change it is. In a restore the effect is what counts.
func TestCallThatOutlivesItsLimitIsNotKept(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, mode string, keep bool) {
		for at := 1; ; at++ {
			f := setup(t, mode, keep)
			what := ""
			f.Fault = func(n int, r servingtest.Received) servingtest.Fault {
				if n == at {
					what = decision(r)
				}
				return servingtest.Fault{Hang: n == at}
			}
			result, err := f.do(t.Context())
			if what == "" {
				return
			}
			forward := isForward(what)
			if result.State != aiserving.StateRestored || errors.Is(err, aiserving.ErrLimit) != forward || !forward && err != nil {
				t.Errorf("%s: %+v, %v, %q", what, result, err, f.changes())
			}
			if before := what == startNew || mode == exclusive && what != policyKeep; forward && before && result.Ran {
				t.Errorf("%s: the function ran", what)
			}
			f.asBefore(t)
			f.once(t)
		}
	})
}

// Only the reading after a stop is slow. The stop itself was in time.
func TestSlowReadingAfterAChangeIsNoLimit(t *testing.T) {
	t.Parallel()
	f := setup(t, exclusive, true)
	f.change.Timing.Idle = 3 * time.Second
	slow := false
	f.OnInspect = func(int, *host) error {
		if !slow && slices.Contains(f.changes(), "stop chat old-1") {
			slow = true
			return f.Clock.Wait(context.Background(), 4*time.Second)
		}
		return nil
	}
	if result, err := f.do(t.Context()); err != nil || !slow || result.State != aiserving.StateKept {
		t.Errorf("%+v, %v", result, err)
	}
}

// The reading right after a change is slower than what is left of the limit. Its
// time is not taken from the wait that follows.
func TestSlowReadingLeavesTheWaitItsTime(t *testing.T) {
	t.Parallel()
	for _, after := range []string{startNew, policyNo} {
		t.Run("after "+after, func(t *testing.T) {
			each(t, func(t *testing.T, mode string, keep bool) {
				f := setup(t, mode, keep)
				f.change.Timing.Idle, f.change.Timing.Healthy = 3*time.Second, 3*time.Second
				sent, slow := false, false
				f.After = func(_ int, r servingtest.Received) { sent = sent || decision(r) == after }
				f.OnInspect = func(int, *host) error {
					if sent && !slow {
						slow = true
						return f.Clock.Wait(context.Background(), 4*time.Second)
					}
					return nil
				}
				want := aiserving.StateRestored
				if keep {
					want = aiserving.StateKept
				}
				if result, err := f.do(t.Context()); err != nil || !result.Ran || result.State != want {
					t.Errorf("%+v, %v, %q", result, err, f.changes())
				}
				if made := after == startNew || mode == exclusive || mode == side && keep; made != slow {
					t.Errorf("slow reading = %v", slow)
				}
			})
		})
	}
}

// The call takes 2 of 3 seconds and the reading after it 4. What the wait waits
// for never comes, so it ends after the second that is left.
func TestWaitGetsOnlyWhatTheCallLeft(t *testing.T) {
	t.Parallel()
	for after, spoil := range map[string]func(*service){
		startNew: func(s *service) { s.Healthy = known(false) },
		policyNo: func(s *service) { s.Queued = known[int64](1) },
	} {
		t.Run("after "+after, func(t *testing.T) {
			each(t, func(t *testing.T, mode string, keep bool) {
				if after == policyNo && (mode == fresh || mode == side && !keep) {
					return // No old instance is stopped.
				}
				f := setup(t, mode, keep)
				f.change.Timing.Idle, f.change.Timing.Healthy = 3*time.Second, 3*time.Second
				var begun, next time.Time
				slow := false
				f.Before = func(_ int, r servingtest.Received) {
					switch {
					case decision(r) == after:
						begun = f.Clock.Now()
					case !begun.IsZero() && next.IsZero():
						next = f.Clock.Now()
					}
				}
				f.After = func(_ int, r servingtest.Received) {
					if decision(r) == after {
						f.Edit(onService(r.Service, spoil))
						_ = f.Clock.Wait(context.Background(), 2*time.Second)
					}
				}
				f.OnInspect = func(int, *host) error {
					if !begun.IsZero() && !slow {
						slow = true
						return f.Clock.Wait(context.Background(), 4*time.Second)
					}
					return nil
				}
				step := map[string]aiserving.Step{startNew: aiserving.StepHealthy, policyNo: aiserving.StepIdle}[after]
				_, err := f.do(t.Context())
				failed, ok := errors.AsType[*aiserving.StepError](err)
				if !ok || failed.Step != step || !errors.Is(failed, aiserving.ErrLimit) {
					t.Errorf("error = %v", err)
				}
				if took := next.Sub(begun); took != 7*time.Second {
					t.Errorf("the restore began after %s", took)
				}
			})
		})
	}
}

// What a failed change reports: the cause, and the limit when the call used it
// up. A slow reading alone is no limit.
func TestFailedChangeNamesItsCause(t *testing.T) {
	t.Parallel()
	foreign := instance("foreign-1", "old", 9000, 0)
	foreign.Op = known("somebody")
	late, lateNoEffect := servingtest.Fault{Hang: true}, servingtest.Fault{Hang: true, NoEffect: true}
	for name, row := range map[string]struct {
		fault   servingtest.Fault
		after   func(f *fixture, cancel func())
		reading func(f *fixture, h *host) error
		text    string
		limit   bool
	}{
		"no effect, slow reading": {
			fault:   servingtest.Fault{NoEffect: true},
			reading: func(f *fixture, _ *host) error { return f.Clock.Wait(context.Background(), 4*time.Second) },
			text:    "did not take effect",
		},
		"no effect, late": {fault: lateNoEffect, text: "time limit", limit: true},
		"effect, late":    {fault: late, text: "time limit", limit: true},
		"reading failed, late": {
			fault: late, reading: func(*fixture, *host) error { return errors.New(servingtest.Secret) },
			text: "usable answer", limit: true,
		},
		"reading failed": {
			reading: func(*fixture, *host) error { return errors.New(servingtest.Secret) },
			text:    "usable answer",
		},
		"foreign, late": {
			fault: late, after: func(f *fixture, _ func()) { f.Edit(func(h *host) { h.Services["chat"] = foreign }) },
			text: "not part of this switch", limit: true,
		},
		"uncertain, late": {
			fault: late, reading: func(_ *fixture, h *host) error {
				onService("chat", func(s *service) { s.State = aiserving.Value[aiserving.RunState]{} })(h)
				return nil
			},
			text: "not certain", limit: true,
		},
		"canceled": {after: func(_ *fixture, cancel func()) { cancel() }, text: "context canceled"},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, exclusive, true)
			f.change.Timing.Idle = 3 * time.Second
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stopped, read := false, false
			f.Fault = func(_ int, r servingtest.Received) servingtest.Fault {
				if decision(r) != stopOld {
					return servingtest.Fault{}
				}
				return row.fault
			}
			f.After = func(_ int, r servingtest.Received) {
				if decision(r) == stopOld {
					stopped = true
					if row.after != nil {
						row.after(f, cancel)
					}
				}
			}
			f.OnInspect = func(_ int, h *host) error {
				if stopped && !read {
					read = true
					if row.reading != nil {
						return row.reading(f, h)
					}
				}
				return nil
			}
			_, err := f.do(ctx)
			failed, ok := errors.AsType[*aiserving.StepError](err)
			if !ok || failed.Step != aiserving.StepStopOld || !strings.Contains(failed.Error(), row.text) || errors.Is(failed, aiserving.ErrLimit) != row.limit {
				t.Errorf("error = %v", err)
			}
			f.private(t, err)
		})
	}
}

func TestTimeLimits(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		mode  string
		step  aiserving.Step
		spoil func(f *fixture)
	}{
		"idle": {side, aiserving.StepIdle, func(f *fixture) {
			f.Edit(onService("chat", func(s *service) { s.Queued = known[int64](1) }))
		}},
		"healthy": {side, aiserving.StepHealthy, func(f *fixture) {
			f.OnStart = func(_ string, s *service) { s.Healthy = aiserving.Value[bool]{} }
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, tc.mode, true)
			tc.spoil(f)
			start := f.Clock.Now()
			result, err := f.do(t.Context())
			var step *aiserving.StepError
			if !errors.As(err, &step) || step.Step != tc.step || !errors.Is(err, aiserving.ErrLimit) || result.State != aiserving.StateRestored {
				t.Errorf("result = %+v, %v", result, err)
			}
			if took := f.Clock.Now().Sub(start); took > timing.Healthy+timing.Idle {
				t.Errorf("took %s", took)
			}
			if s := f.Host().Services["chat"]; get(s.Generation) != "old-1" || get(s.Restart) != "always" {
				t.Errorf("chat = %+v", s)
			}
		})
	}
}

// The function succeeds and the old instance does not come back in time.
func TestFailedRestoreIsReported(t *testing.T) {
	t.Parallel()
	f := setup(t, exclusive, false)
	f.OnStart = func(launch string, s *service) { s.Healthy = known(launch == "new") }
	var start time.Time
	f.Before = func(_ int, r servingtest.Received) {
		if r.String() == "stop chat started-1" { // the first change of the restore
			start = f.Clock.Now()
		}
	}
	result, err := f.do(t.Context())
	if err == nil || !result.Ran || result.Function != nil || !errors.Is(result.Restore, aiserving.ErrLimit) || result.State != aiserving.StateRecoveryRequired {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if took := f.Clock.Now().Sub(start); took > timing.Restore {
		t.Errorf("took %s", took)
	}
	sent := len(f.Received())
	if _, err := f.recover(); err == nil || len(f.Received()) != sent {
		t.Errorf("recover of a sick instance: %v, %q", err, f.changes())
	}
	f.Edit(onService("chat", func(s *service) { s.Healthy = known(true) }))
	f.settle(t, result, err)
	f.once(t)
}

var errDied = errors.New("the process has ended")

// dies runs a call that ends with a panic at some point, as a dead process
// would: nothing after that point runs.
func dies(call func()) (died bool) {
	defer func() {
		if r := recover(); r != nil {
			if r != any(errDied) {
				panic(r)
			}
			died = true
		}
	}()
	call()
	return false
}

func TestProcessEndsAtEachPoint(t *testing.T) {
	t.Parallel()
	each(t, func(t *testing.T, mode string, keep bool) {
		for _, where := range []string{"before the change", "after the change", "after the journal entry"} {
			for at := 1; ; at++ {
				f := setup(t, mode, keep)
				count := 0
				point := func() {
					if count++; count == at {
						panic(errDied)
					}
				}
				working := f.rt
				switch where {
				case "before the change":
					f.Before = func(int, servingtest.Received) { point() }
				case "after the change":
					f.After = func(int, servingtest.Received) { point() }
				default:
					f.rt = aiserving.OnSave(f.rt, point)
				}
				if !dies(func() { _, _ = f.do(t.Context()) }) {
					break
				}
				f.rt, f.Before, f.After = working, nil, nil
				t.Run(fmt.Sprintf("%s/%d", where, at), func(t *testing.T) {
					result, err := f.recover()
					if err != nil || !result.State.Settled() {
						t.Fatalf("recover = %+v, %v", result, err)
					}
					if result.State == aiserving.StateKept {
						f.kept(t)
					} else {
						f.asBefore(t)
					}
					f.once(t)
					now, sent, journal := f.Host(), len(f.Received()), f.journal(t)
					if again, err := f.recover(); err != nil || again.State != result.State || len(f.Received()) != sent ||
						!reflect.DeepEqual(now, f.Host()) || journal != f.journal(t) {
						t.Errorf("second recover = %+v, %v", again, err)
					}
				})
			}
		}
	})
}

func TestForeignInstanceIsNotTouched(t *testing.T) {
	t.Parallel()
	foreign := instance("foreign-1", "old", 9000, 0)
	foreign.Op = known("somebody")
	for _, unknownOp := range []bool{false, true} {
		f := setup(t, exclusive, true)
		f.After = func(n int, _ servingtest.Received) {
			if n == 2 {
				panic(errDied)
			}
		}
		if !dies(func() { _, _ = f.do(t.Context()) }) {
			t.Fatal("the switch did not end")
		}
		other := foreign
		if unknownOp {
			other.Op = aiserving.Value[string]{}
		}
		f.Edit(func(h *host) { h.Services["chat"] = other })
		sent, now := len(f.Received()), f.Host()
		for range 2 {
			result, err := f.recover()
			if err == nil || result.State != aiserving.StateRecoveryRequired || len(f.Received()) != sent || !reflect.DeepEqual(now, f.Host()) {
				t.Errorf("recover = %+v, %v, %q", result, err, f.changes())
			}
		}
	}
	t.Run("under the second name, not certain", func(t *testing.T) {
		f := setup(t, side, true)
		f.After = func(int, servingtest.Received) { panic(errDied) }
		if !dies(func() { _, _ = f.do(t.Context()) }) {
			t.Fatal("the switch did not end")
		}
		f.Edit(onService("chat-2", func(s *service) { s.Op = aiserving.Value[string]{} }))
		if result, err := f.recover(); err == nil || result.State != aiserving.StateRecoveryRequired || len(f.Received()) != 1 {
			t.Errorf("recover = %+v, %v, %q", result, err, f.changes())
		}
	})
	t.Run("under the second name", func(t *testing.T) {
		foreign := instance("foreign-1", "new", 9000, 0) // It would pass the probe.
		foreign.Op = known("somebody")
		f := setup(t, side, true)
		f.Before = func(n int, _ servingtest.Received) {
			if n == 1 {
				f.Edit(func(h *host) { h.Services["chat-2"] = foreign })
			}
		}
		result, err := f.do(t.Context())
		if err == nil || result.Ran || result.State != aiserving.StateRestored || !slices.Equal(f.changes(), []string{"start chat-2 new"}) {
			t.Errorf("result = %+v, %v, %q", result, err, f.changes())
		}
		if s := f.Host().Services["chat-2"]; get(s.Generation) != "foreign-1" {
			t.Errorf("chat-2 = %+v", s)
		}
	})
}

// An instance with an operation of the entry counts as ours after a restart by
// somebody else. The switch notices the other generation, and the restore stops
// exactly the one that runs.
func TestRestartWithTheOperationCountsAsOurs(t *testing.T) {
	t.Parallel()
	restart := func(name string) func(*host) {
		return onService(name, func(s *service) { s.Generation = known("again-1") })
	}
	each(t, func(t *testing.T, mode string, keep bool) {
		name := map[string]string{side: "chat-2", exclusive: "chat", fresh: "chat"}[mode]
		f := setup(t, mode, keep)
		f.change.Run = func(context.Context) error { f.Edit(restart(name)); return nil }
		result, err := f.do(t.Context())
		step, ok := errors.AsType[*aiserving.StepError](err)
		if !ok || step.Step != aiserving.StepWatch || result.State != aiserving.StateRestored || !slices.Contains(f.changes(), "stop "+name+" again-1") {
			t.Errorf("result = %+v, %v, %q", result, err, f.changes())
		}
		f.asBefore(t)
	})
	t.Run("the one that a restore started", func(t *testing.T) {
		f := setup(t, exclusive, false)
		f.OnProbe = func(launch string, _ *aiserving.Answer) error {
			if launch == "old" {
				return errors.New(servingtest.Secret)
			}
			return nil
		}
		if result, err := f.do(t.Context()); err == nil || result.State != aiserving.StateRecoveryRequired {
			t.Fatalf("result = %+v, %v, %q", result, err, f.changes())
		}
		f.OnProbe = nil
		sent := len(f.Received())
		f.Edit(onService("chat", func(s *service) { s.Generation, s.Restart = known("again-1"), known("no") }))
		if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored {
			t.Errorf("recover = %+v, %v", result, err)
		}
		if got := f.changes()[sent:]; !slices.Equal(got, []string{"set-restart chat again-1 always"}) {
			t.Errorf("changes = %q", got)
		}
		f.asBefore(t)
	})
	t.Run("started again after its stop", func(t *testing.T) {
		f := setup(t, exclusive, false)
		var ours service
		stopped, readings := false, 0
		f.Before = func(_ int, r servingtest.Received) {
			if r.String() == "stop chat started-1" {
				ours, stopped = f.Host().Services["chat"], true
			}
		}
		f.OnInspect = func(_ int, h *host) error {
			if stopped {
				if readings++; readings == 2 { // The first one shows the stop.
					f.Edit(func(h *host) {
						ours.Generation = known("again-1")
						h.Services["chat"] = ours
						onDevice(func(d *aiserving.DeviceState) { d.FreeBytes = known(get(d.FreeBytes) - 70) })(h)
					})
					*h = f.Host()
				}
			}
			return nil
		}
		if result, err := f.do(t.Context()); err == nil || result.State != aiserving.StateRecoveryRequired || slices.Contains(f.changes(), "start chat old") {
			t.Fatalf("result = %+v, %v, %q", result, err, f.changes())
		}
		if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored || !slices.Contains(f.changes(), "stop chat again-1") {
			t.Errorf("recover = %+v, %v, %q", result, err, f.changes())
		}
		f.asBefore(t)
	})
}

// While the operation or the generation of the new instance is unknown, a
// recovery changes nothing. It settles the entry once both are known.
func TestUnknownOperationOrGenerationAllowsNoChange(t *testing.T) {
	t.Parallel()
	for field, hide := range map[string]func(*service){
		"operation":  func(s *service) { s.Op = aiserving.Value[string]{} },
		"generation": func(s *service) { s.Generation = aiserving.Value[string]{} },
	} {
		for _, mode := range modes {
			t.Run(field+"/"+mode, func(t *testing.T) {
				f := setup(t, mode, false)
				f.After = func(_ int, r servingtest.Received) {
					if r.Kind == aiserving.KindStart {
						panic(errDied)
					}
				}
				if !dies(func() { _, _ = f.do(t.Context()) }) {
					t.Fatal("the switch did not end")
				}
				f.After = nil
				f.OnInspect = func(_ int, h *host) error { onLaunched("new", hide)(h); return nil }
				sent, now := len(f.Received()), f.Host()
				for range 2 {
					if result, err := f.recover(); err == nil || result.State != aiserving.StateRecoveryRequired || len(f.Received()) != sent || !reflect.DeepEqual(now, f.Host()) {
						t.Errorf("recover = %+v, %v, %q", result, err, f.changes())
					}
				}
				f.OnInspect = nil
				if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored {
					t.Errorf("recover = %+v, %v", result, err)
				}
				f.asBefore(t)
			})
		}
	}
}

// The idle limit also holds for the restart policy that the old instance gets
// first.
func TestIdleLimitHoldsForThePolicy(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{side, exclusive} {
		short := func(t *testing.T) *fixture {
			f := setup(t, mode, true)
			f.change.Timing.Idle, f.change.Timing.Probe = time.Second, time.Minute
			return f
		}
		check := func(t *testing.T, f *fixture) {
			t.Helper()
			result, err := f.do(t.Context())
			step, ok := errors.AsType[*aiserving.StepError](err)
			if !ok || step.Step != aiserving.StepIdle || !errors.Is(err, aiserving.ErrLimit) || result.State != aiserving.StateRestored {
				t.Errorf("result = %+v, %v, %q", result, err, f.changes())
			}
			f.asBefore(t)
		}
		t.Run(mode+"/slow reading", func(t *testing.T) {
			f := short(t)
			f.OnInspect = func(int, *host) error { return f.Clock.Wait(context.Background(), 2*time.Second) }
			check(t, f)
			for _, c := range f.changes() {
				if strings.HasPrefix(c, "set-restart") {
					t.Errorf("changes = %q", f.changes())
				}
			}
		})
		t.Run(mode+"/hanging change", func(t *testing.T) {
			f := short(t)
			var off, back time.Time
			f.Before = func(_ int, r servingtest.Received) {
				if r.Kind == aiserving.KindRestart && r.Policy == aiserving.RestartNo {
					off = f.Clock.Now()
				} else if r.Kind == aiserving.KindRestart {
					back = f.Clock.Now()
				}
			}
			f.Fault = func(_ int, r servingtest.Received) servingtest.Fault {
				return servingtest.Fault{Hang: r.Kind == aiserving.KindRestart && r.Policy == aiserving.RestartNo}
			}
			check(t, f)
			if off.IsZero() || back.Sub(off) > 2*time.Second {
				t.Errorf("the policy was off from %s to %s", off, back)
			}
		})
	}
}

// The policy is confirmed once and lost before the last reading.
func TestLostRestartPolicyIsNotKept(t *testing.T) {
	t.Parallel()
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			f := setup(t, mode, true)
			name, readings, set := "chat", 0, false
			if mode == side {
				name = "chat-2"
			}
			f.After = func(_ int, r servingtest.Received) {
				set = set || r.Kind == aiserving.KindRestart && r.Policy == "unless-stopped"
			}
			f.OnInspect = func(_ int, h *host) error {
				if !set {
					return nil
				}
				if readings++; readings == 2 {
					lost := onService(name, func(s *service) { s.Restart = known("no") })
					f.Edit(lost)
					lost(h)
				}
				return nil
			}
			result, err := f.do(t.Context())
			if step, ok := errors.AsType[*aiserving.StepError](err); !ok || step.Step != aiserving.StepKeep || result.State != aiserving.StateRestored {
				t.Errorf("result = %+v, %v, %q", result, err, f.changes())
			}
			f.asBefore(t)
		})
	}
}

// The name of the old instance is taken again while the new one gets its
// restart policy, the last change of a side-by-side switch.
func TestOldNameTakenAgainIsNotKept(t *testing.T) {
	t.Parallel()
	taken := func(t *testing.T, s service) (*fixture, aiserving.Result, error) {
		t.Helper()
		f := setup(t, side, true)
		f.After = func(_ int, r servingtest.Received) {
			if r.Kind == aiserving.KindRestart && r.Service == "chat-2" {
				f.Edit(func(h *host) {
					h.Services["chat"] = s
					onDevice(func(d *aiserving.DeviceState) { d.FreeBytes = known(get(d.FreeBytes) - get(s.Memory["gpu-0"])) })(h)
				})
			}
		}
		result, err := f.do(t.Context())
		if step, ok := errors.AsType[*aiserving.StepError](err); !ok || step.Step != aiserving.StepKeep {
			t.Errorf("result = %+v, %v", result, err)
		}
		return f, result, err
	}
	t.Run("by a foreign instance", func(t *testing.T) {
		foreign := instance("foreign-1", "old", 9000, 0)
		foreign.Op = known("somebody")
		f, result, err := taken(t, foreign)
		if result.State != aiserving.StateRecoveryRequired || !strings.Contains(fmt.Sprint(err), "not part of this switch") {
			t.Errorf("result = %+v, %v", result, err)
		}
		if s := f.Host().Services["chat"]; !reflect.DeepEqual(s, foreign) {
			t.Errorf("chat = %+v", s)
		}
		if got := f.changes(); len(got) != 4 {
			t.Errorf("changes = %q", got)
		}
	})
	// Started again by the runtime: the same launch, but another generation.
	t.Run("by the old launch", func(t *testing.T) {
		again := instance("old-2", "old", 8000, 60)
		f, result, err := taken(t, again)
		if result.State != aiserving.StateRecoveryRequired || len(f.changes()) != 4 || !reflect.DeepEqual(f.Host().Services["chat"], again) {
			t.Errorf("result = %+v, %v, %q", result, err, f.changes())
		}
	})
	t.Run("by one that is not certain", func(t *testing.T) {
		unknown := instance("foreign-1", "old", 9000, 0)
		unknown.Op = aiserving.Value[string]{}
		f, result, err := taken(t, unknown)
		if result.State != aiserving.StateRecoveryRequired || len(f.changes()) != 4 {
			t.Errorf("result = %+v, %v, %q", result, err, f.changes())
		}
	})
}

// Canceled while the intent is written: the change is not sent.
// The old instance is gone, and somebody takes its name while the restore stops
// the new one under the second name.
func TestNameTakenDuringTheRestoreGetsNoStart(t *testing.T) {
	t.Parallel()
	foreign := instance("foreign-1", "old", 9000, 0)
	foreign.Op = known("somebody")
	unknown := foreign
	unknown.Op = aiserving.Value[string]{}
	for name, tc := range map[string]struct {
		now  service
		text string
	}{
		"foreign": {foreign, "not part of this switch"},
		"unknown": {unknown, "unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, side, true)
			f.change.Run = func(context.Context) error {
				f.Edit(onService("chat", func(s *service) { *s = service{State: known(aiserving.Stopped)} }))
				return nil
			}
			f.After = func(_ int, r servingtest.Received) {
				if r.Kind == aiserving.KindStop {
					f.Edit(func(h *host) { h.Services["chat"] = tc.now })
				}
			}
			want := []string{"start chat-2 new", "stop chat-2 started-1"}
			result, err := f.do(t.Context())
			step, ok := errors.AsType[*aiserving.StepError](result.Restore)
			if !ok || step.Step != aiserving.StepStartOld || !strings.Contains(fmt.Sprint(err), tc.text) || result.State != aiserving.StateRecoveryRequired {
				t.Errorf("result = %+v, %v", result, err)
			}
			for range 2 {
				if result, err := f.recover(); err == nil || result.State != aiserving.StateRecoveryRequired {
					t.Errorf("recover = %+v, %v", result, err)
				}
			}
			if !slices.Equal(f.changes(), want) || !reflect.DeepEqual(f.Host().Services["chat"], tc.now) {
				t.Errorf("changes = %q, chat = %+v", f.changes(), f.Host().Services["chat"])
			}
		})
	}
}

// A single bad reading at any point between the end of the function and the
// first change of the keep step must keep that change from being sent.
func TestKeepStepBeginsWithASteadyReading(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(mode string) func(*host){
		"neighbor": func(string) func(*host) { return onService("embed", func(s *service) { s.Healthy = known(false) }) },
		"device":   func(string) func(*host) { return onDevice(func(d *aiserving.DeviceState) { d.Healthy = known(false) }) },
		"new instance": func(mode string) func(*host) {
			if mode == side {
				return onService("chat-2", func(s *service) { s.Healthy = known(false) })
			}
			return onService("chat", func(s *service) { s.Healthy = known(false) })
		},
	} {
		for _, mode := range modes {
			t.Run(name+"/"+mode, func(t *testing.T) {
				for at := 1; ; at++ {
					f := setup(t, mode, true)
					var returned atomic.Bool
					f.change.Run = func(context.Context) error { returned.Store(true); return nil }
					first := map[string]int{side: 1, exclusive: 3, fresh: 1}[mode] // the changes up to the start
					readings, early := 0, false
					f.OnInspect = func(_ int, h *host) error {
						if !returned.Load() {
							return nil
						}
						if readings++; readings == at {
							early = len(f.Received()) == first
							edit(mode)(h)
						}
						return nil
					}
					result, err := f.do(t.Context())
					if !early {
						if at < 3 {
							t.Errorf("only %d readings before the first change", at-1)
						}
						return
					}
					if err == nil || result.State != aiserving.StateRestored {
						t.Errorf("reading %d: result = %+v, %v", at, result, err)
					}
					for _, c := range f.changes()[first:] {
						if c == "set-restart chat old-1 no" || strings.HasSuffix(c, " unless-stopped") {
							t.Errorf("reading %d: changes = %q", at, f.changes())
						}
					}
					f.asBefore(t)
				}
			})
		}
	}
}

func TestIdleWaitWatchesTheInstances(t *testing.T) {
	t.Parallel()
	busy := onService("chat", func(s *service) { s.Queued = known[int64](1) })
	for name, tc := range map[string]struct {
		mode  string
		edit  func(*host)
		state aiserving.EntryState
		want  []string
	}{
		"old instance replaced": {exclusive, onService("chat", func(s *service) { s.Generation, s.Queued = known("other-1"), known[int64](0) }),
			aiserving.StateRecoveryRequired, []string{"set-restart chat old-1 no"}},
		"new instance fails": {side, func(h *host) {
			onService("chat-2", func(s *service) { s.Healthy = known(false) })(h)
			onService("chat", func(s *service) { s.Queued = known[int64](0) })(h)
		}, aiserving.StateRestored, []string{"start chat-2 new", "set-restart chat old-1 no", "stop chat-2 started-1", "set-restart chat old-1 always"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, tc.mode, true)
			f.After = func(_ int, r servingtest.Received) {
				if r.Policy == aiserving.RestartNo {
					f.Edit(busy) // An exclusive switch refuses a busy service at first.
				}
			}
			waited := 0
			f.OnInspect = func(_ int, h *host) error {
				// The first reading after the change shows what became of it, the
				// second one begins the wait.
				if last := f.changes(); len(last) > 0 && last[len(last)-1] == "set-restart chat old-1 no" {
					if waited++; waited == 3 {
						f.Edit(tc.edit)
						tc.edit(h)
					}
				}
				return nil
			}
			result, err := f.do(t.Context())
			step, ok := errors.AsType[*aiserving.StepError](err)
			if !ok || step.Step != aiserving.StepIdle || errors.Is(err, aiserving.ErrLimit) || result.State != tc.state || !slices.Equal(f.changes(), tc.want) {
				t.Errorf("result = %+v, %v, %q", result, err, f.changes())
			}
		})
	}
}

func TestOldNameTakenBeforeTheStart(t *testing.T) {
	t.Parallel()
	foreign := instance("foreign-1", "old", 9000, 0)
	foreign.Op = known("somebody")
	f := setup(t, exclusive, true)
	after := 0
	f.OnInspect = func(_ int, h *host) error {
		// The first reading after the stop still shows the free name.
		if len(f.Received()) == 2 {
			if after++; after == 2 {
				take := func(h *host) { h.Services["chat"] = foreign }
				f.Edit(take)
				take(h)
			}
		}
		return nil
	}
	result, err := f.do(t.Context())
	step, ok := errors.AsType[*aiserving.StepError](err)
	if !ok || step.Step != aiserving.StepCheck || result.Ran || result.State != aiserving.StateRecoveryRequired {
		t.Errorf("result = %+v, %v", result, err)
	}
	if len(f.Received()) != 2 || !reflect.DeepEqual(f.Host().Services["chat"], foreign) {
		t.Errorf("changes = %q, chat = %+v", f.changes(), f.Host().Services["chat"])
	}
}

func TestCanceledIntentIsNotSent(t *testing.T) {
	each(t, func(t *testing.T, mode string, keep bool) {
		for at := 2; ; at += 2 { // Write 1 is the entry, then two per change.
			f := setup(t, mode, keep)
			ctx, cancel := context.WithCancel(t.Context())
			count, sent, restoring := 0, 0, false
			f.rt = aiserving.OnSave(f.rt, func() {
				if count++; count == at {
					sent, restoring = len(f.Received()), strings.Contains(f.journal(t), `"restoring"`)
					cancel()
				}
			})
			want := ""
			f.Before = func(n int, r servingtest.Received) {
				if count == at && want == "" && n == sent+1 {
					want = r.String()
				}
			}
			result, err := f.do(ctx)
			cancel()
			if count < at || restoring || result.State == aiserving.StateKept {
				return // No forward change is left; the last write is the kept entry.
			}
			if want != "" || !errors.Is(err, context.Canceled) || result.State != aiserving.StateRestored {
				t.Errorf("write %d: %q was sent, result = %+v, %v", at, want, result, err)
			}
			if text := f.journal(t); !strings.Contains(text, `"seen": "before"`) {
				t.Errorf("write %d: the journal does not say that the change was not done: %s", at, text)
			}
			f.asBefore(t)
		}
	})
}

// A restore sets the restart policy from before the switch, whatever it is by
// then, and only on the instance it names.
func TestRestoreSetsThePolicyFromBefore(t *testing.T) {
	for _, policy := range []string{"on-failure", "no", "always"} {
		edit := onService("chat", func(s *service) { s.Restart = known(policy) })
		for _, mode := range []string{side, exclusive} {
			for _, keep := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/keep=%v", policy, mode, keep), func(t *testing.T) {
					f := setup(t, mode, keep)
					// The old instance runs in both modes when its first change
					// comes, or the new one starts beside it.
					f.After = func(int, servingtest.Received) { panic(errDied) }
					if !dies(func() { _, _ = f.do(t.Context()) }) {
						t.Fatal("the switch did not end")
					}
					f.After = nil
					f.Edit(edit)
					sent := len(f.Received())
					if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored {
						t.Fatalf("recover = %+v, %v, %q", result, err, f.changes())
					}
					f.asBefore(t)
					set := slices.Contains(f.changes()[sent:], "set-restart chat old-1 always")
					if get(f.Host().Services["chat"].Generation) != "old-1" || set != (policy != "always") {
						t.Errorf("changes = %q", f.changes())
					}
					sent = len(f.Received())
					if _, err := f.recover(); err != nil || len(f.Received()) != sent {
						t.Errorf("second recover: %v, %q", err, f.changes())
					}
				})
			}
		}
		t.Run(policy+"/during the function", func(t *testing.T) {
			f := setup(t, side, false)
			f.change.Run = func(context.Context) error {
				f.Edit(edit)
				return nil
			}
			if result, err := f.do(t.Context()); err != nil || result.State != aiserving.StateRestored {
				t.Errorf("result = %+v, %v, %q", result, err, f.changes())
			}
			f.asBefore(t)
		})
	}
	t.Run("before the old instance is stopped", func(t *testing.T) {
		f := setup(t, side, true)
		f.change.Run = func(context.Context) error {
			f.Edit(onService("chat", func(s *service) { s.Restart = known("on-failure") }))
			return nil
		}
		// The switch does not go on from a policy it did not expect.
		if result, err := f.do(t.Context()); err == nil || result.Restore != nil || result.State != aiserving.StateRestored {
			t.Errorf("result = %+v, %v, %q", result, err, f.changes())
		}
		f.asBefore(t)
	})
	t.Run("unknown", func(t *testing.T) {
		f := setup(t, side, false)
		f.change.Run = func(context.Context) error {
			f.Edit(onService("chat", func(s *service) { s.Restart = aiserving.Value[string]{} }))
			return nil
		}
		result, err := f.do(t.Context())
		if err == nil || result.State != aiserving.StateRecoveryRequired || slices.Contains(f.changes(), "set-restart chat old-1 always") {
			t.Errorf("result = %+v, %v, %q", result, err, f.changes())
		}
	})
}

// What the start did to the rest of the host is seen before the function runs.
func TestHarmOfTheStartKeepsTheFunctionFromRunning(t *testing.T) {
	for name, harm := range map[string]func(*host){
		"neighbor": onService("embed", func(s *service) { s.Healthy = known(false) }),
		"device":   onDevice(func(d *aiserving.DeviceState) { d.Allowed = known(false) }),
	} {
		each(t, func(t *testing.T, mode string, keep bool) {
			f := setup(t, mode, keep)
			f.After = func(_ int, r servingtest.Received) {
				if r.Kind == aiserving.KindStart && r.Target == "new" {
					f.Edit(harm)
				}
			}
			result, err := f.do(t.Context())
			var step *aiserving.StepError
			if !errors.As(err, &step) || step.Step != aiserving.StepWatch || result.Ran || f.ran.Load() != 0 {
				t.Errorf("%s: result = %+v, %v", name, result, err)
			}
		})
	}
}

// spoilOld are the readings after which a restore could not bring the old
// instance back.
var spoilOld = map[string]func(*host){
	"no launch":           func(h *host) { delete(h.Launches, "old") },
	"not available":       onLaunch("old", func(l *aiserving.LaunchState) { l.Available = known(false) }),
	"available?":          onLaunch("old", func(l *aiserving.LaunchState) { l.Available = aiserving.Value[bool]{} }),
	"revision?":           onLaunch("old", func(l *aiserving.LaunchState) { l.Revision = aiserving.Value[string]{} }),
	"live revision?":      onService("chat", func(s *service) { s.Revision = aiserving.Value[string]{} }),
	"other live revision": onService("chat", func(s *service) { s.Revision = known("rev-other") }),
}

// One bad reading at any point: the change that follows it is never one that
// takes the old instance down or starts the old launch.
func TestNoReadingWithoutTheOldLaunchAllowsAChange(t *testing.T) {
	t.Parallel()
	for name, spoil := range spoilOld {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, mode string, keep bool) {
				if mode == fresh {
					return
				}
				for at := 1; ; at++ {
					f := setup(t, mode, keep)
					readings, bad, hit := 0, false, false
					f.OnInspect = func(_ int, h *host) error {
						readings++
						if bad = readings == at; bad {
							hit = true
							spoil(h)
						}
						return nil
					}
					f.Before = func(_ int, r servingtest.Received) {
						retires := r.Target == "old-1" && (r.Kind == aiserving.KindStop || r.Policy == aiserving.RestartNo)
						starts := r.Target == "old" && !strings.Contains(name, "live")
						if bad && (retires || starts) {
							t.Errorf("reading %d allowed %s", at, r)
						}
					}
					result, err := f.do(t.Context())
					if !hit {
						break
					}
					f.Before, f.OnInspect = nil, nil
					if result.State == "" { // Refused in step 2.
						if err == nil || len(f.Received()) != 0 {
							t.Errorf("reading %d: %v, changes %q", at, err, f.changes())
						}
						continue
					}
					if !result.State.Settled() {
						if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored {
							t.Errorf("reading %d: recover = %+v, %v", at, result, err)
						}
					}
					if result.State == aiserving.StateKept {
						f.kept(t)
					} else {
						f.asBefore(t)
					}
				}
			})
		})
	}
}

// The process ended after the stop of the old instance, and the runtime cannot
// say whether the old launch can be started.
func TestRecoverStartsOnlyAnAvailableLaunch(t *testing.T) {
	t.Parallel()
	for name, spoil := range spoilOld {
		if strings.Contains(name, "live") {
			continue // Nothing runs any more.
		}
		t.Run(name, func(t *testing.T) {
			f := setup(t, exclusive, true)
			f.After = func(_ int, r servingtest.Received) {
				if r.Kind == aiserving.KindStop {
					panic(errDied)
				}
			}
			if !dies(func() { _, _ = f.do(t.Context()) }) {
				t.Fatal("the switch did not end")
			}
			f.After = nil
			f.OnInspect = func(_ int, h *host) error { spoil(h); return nil }
			sent := f.changes()
			for range 2 {
				result, err := f.recover()
				step, ok := errors.AsType[*aiserving.StepError](err)
				if !ok || step.Step != aiserving.StepStartOld || result.State != aiserving.StateRecoveryRequired || !slices.Equal(f.changes(), sent) {
					t.Errorf("recover = %+v, %v, changes %q", result, err, f.changes())
				}
			}
			f.OnInspect = nil
			if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored {
				t.Errorf("recover = %+v, %v", result, err)
			}
			f.asBefore(t)
		})
	}
}

func TestOldLaunchThatIsGoneIsNotRestored(t *testing.T) {
	f := setup(t, exclusive, false)
	available := func(v bool) func(*host) {
		return func(h *host) {
			l := h.Launches["old"]
			l.Available = known(v)
			h.Launches["old"] = l
		}
	}
	f.change.Run = func(context.Context) error {
		f.Edit(available(false))
		return nil
	}
	if result, err := f.do(t.Context()); err == nil || result.State != aiserving.StateRecoveryRequired {
		t.Fatalf("result = %+v, %v", result, err)
	}
	f.Edit(available(true))
	if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored {
		t.Errorf("recover = %+v, %v", result, err)
	}
	f.asBefore(t)
}

// A call of the restore that hangs leaves time for the rest of it.
func TestHangingRestoreCallsAreCutShort(t *testing.T) {
	for _, mode := range modes {
		f := setup(t, mode, false)
		hung := 0
		f.Fault = func(_ int, r servingtest.Received) servingtest.Fault {
			hang := f.ran.Load() > 0 && (r.Kind == aiserving.KindStop || r.Kind == aiserving.KindStart)
			if hang {
				hung++
			}
			return servingtest.Fault{Hang: hang}
		}
		result, err := f.do(t.Context())
		if want := map[string]int{side: 1, exclusive: 2, fresh: 1}[mode]; err != nil || result.State != aiserving.StateRestored || hung != want {
			t.Errorf("%s: result = %+v, %v, %d calls hung", mode, result, err, hung)
		}
		f.asBefore(t)
	}
}

func TestLongLimitEndsAHangingStart(t *testing.T) {
	f := setup(t, side, false)
	f.change.Timing.Healthy = 5000 * time.Hour
	f.Fault = func(n int, _ servingtest.Received) servingtest.Fault {
		return servingtest.Fault{Hang: n == 1, NoEffect: n == 1}
	}
	if result, err := f.do(t.Context()); !errors.Is(err, aiserving.ErrLimit) || result.State != aiserving.StateRestored {
		t.Errorf("result = %+v, %v", result, err)
	}
}

func TestStartOnAnEmptyHost(t *testing.T) {
	for _, keep := range []bool{true, false} {
		f := setup(t, fresh, keep, func(h *host) { h.Services = nil })
		f.change.Others = nil
		result, err := f.do(t.Context())
		if err != nil || !result.Ran || !result.State.Settled() {
			t.Errorf("keep=%v: result = %+v, %v", keep, result, err)
		}
		if running := get(f.Host().Services["chat"].State) == aiserving.Running; running != keep {
			t.Errorf("keep=%v: running = %v", keep, running)
		}
	}
}

func TestStepErrorNamesTheNextStep(t *testing.T) {
	fallback := func(f *fixture) {
		f.OnProbe = func(_ string, a *aiserving.Answer) error { a.Fallback = known(true); return nil }
	}
	for want, edit := range map[string]func(*fixture){
		"Check the revision": fallback,
		"Check that it is":   func(f *fixture) { f.OnInspect = func(int, *host) error { return errors.New(servingtest.Secret) } },
		"Check the runtime": func(f *fixture) {
			f.Fault = func(n int, _ servingtest.Received) servingtest.Fault { return servingtest.Fault{NoEffect: n == 1} }
		},
		"allow more time": func(f *fixture) {
			f.Fault = func(n int, _ servingtest.Received) servingtest.Fault {
				return servingtest.Fault{NoEffect: n == 1, Hang: n == 1}
			}
		},
		"See the function": func(f *fixture) { f.change.Run = func(context.Context) error { return errors.New(servingtest.Secret) } },
	} {
		f := setup(t, side, true)
		edit(f)
		_, err := f.do(t.Context())
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want %q", err, want)
		}
		f.private(t, err)
	}
}

func TestAddressesAndCredentialsAreNoNames(t *testing.T) {
	for _, address := range []string{"192.0.2.7", "192.0.2.7:8000", "2001:db8::7", "fe80::1",
		"192.000.002.007", "192.0.2.07:8000", "0192.0.2.7", "192.0.2.7:99999", "192.0.2.7:", "2001:db8::7:99999", "2001:db8::192.0.2.007",
		"sk-0123456789abcdef", "ghp_0123456789abcdef", "github_pat_0123456789abcdef", "xoxb-0123456789abcdef", "AKIA0123456789ABCDEF"} {
		for name, edit := range map[string]func(*aiserving.Change){
			"host":    func(c *aiserving.Change) { c.Host = address },
			"service": func(c *aiserving.Change) { c.Others = append(c.Others, address) },
			"launch":  func(c *aiserving.Change) { c.Launch = address },
			"seen":    func(c *aiserving.Change) { c.Seen = address },
			"policy":  func(c *aiserving.Change) { c.Restart = address },
		} {
			f := setup(t, side, true)
			edit(&f.change)
			_, err := f.do(t.Context())
			if err == nil || strings.Contains(err.Error(), address) || f.journal(t) != "" || len(f.Received()) != 0 {
				t.Errorf("%s %s: %v", name, address, err)
			}
		}
		f := setup(t, side, true, onService("chat", func(s *service) { s.Launch = known(address) }))
		if _, err := f.do(t.Context()); err == nil || strings.Contains(err.Error(), address) || f.journal(t) != "" || len(f.Received()) != 0 {
			t.Errorf("read %s: %v", address, err)
		}
	}
	for _, id := range []string{"sha256:0123456789abcdef", "llama-3.1-8b.q4", "1.2.3", "vllm:8000", "2026-01-01T00:00:00Z", "1.02.3", "build.001:2", "192.0.2.700"} {
		f := setup(t, side, true)
		f.Edit(func(h *host) { h.Launches[id] = h.Launches["new"] })
		f.change.Launch = id
		if _, err := f.do(t.Context()); err != nil {
			t.Errorf("%s: %v", id, err)
		}
	}
}

func TestLabelRefusalNamesTheRule(t *testing.T) {
	t.Parallel()
	f := setup(t, side, true)
	_, recovering := aiserving.Recover(t.Context(), f.rt, "-box", timing)
	f.change.Second = "-chat"
	_, switching := f.do(t.Context())
	for _, err := range []error{recovering, switching} {
		if err == nil || !strings.Contains(err.Error(), "begin with a letter or digit") {
			t.Errorf("error = %v", err)
		}
	}
}

func TestRefusalNamesFieldAndNextStep(t *testing.T) {
	for want, edit := range map[string]func(*host){
		"unknown: queued requests of chat. ":                           onService("chat", func(s *service) { s.Queued = aiserving.Value[int64]{} }),
		"unknown: restart policy of chat. ":                            onService("chat", func(s *service) { s.Restart = aiserving.Value[string]{} }),
		"launch: revision of chat. The service runs another revision ": onService("chat", func(s *service) { s.Revision = known("x") }),
		"memory: free memory of gpu-0. Free ":                          onDevice(func(d *aiserving.DeviceState) { d.FreeBytes = known[int64](1) }),
	} {
		_, err := setup(t, exclusive, true, edit).do(t.Context())
		if err == nil || !strings.HasPrefix(err.Error(), want) || !strings.Contains(err.Error(), " retry") && !strings.Contains(err.Error(), "choose") {
			t.Errorf("error = %v, want %s", err, want)
		}
	}
}

// The fake starts from the host that another run left.
func TestFakeContinuesFromAnotherHost(t *testing.T) {
	first := setup(t, exclusive, true)
	if _, err := first.do(t.Context()); err != nil {
		t.Fatal(err)
	}
	f := setup(t, exclusive, false, func(h *host) {
		*h = first.Host()
		h.Devices["gpu-1"] = aiserving.DeviceState{Allowed: known(true), Healthy: known(true), FreeBytes: known[int64](90)}
		h.Devices["gpu-0"] = aiserving.DeviceState{Allowed: known(true), Healthy: known(true)}
		other := launch("other", 8003, 0)
		other.Memory = map[string]aiserving.Value[int64]{"gpu-1": known[int64](10)}
		h.Launches["other"] = other
	})
	f.change.Seen, f.change.Launch = "started-1", "other"
	if result, err := f.do(t.Context()); err != nil || result.State != aiserving.StateRestored {
		t.Fatalf("result = %+v, %v, %q", result, err, f.changes())
	}
	f.asBefore(t)
	if s := f.Host().Services["chat"]; get(s.Generation) == "started-1" || get(s.Launch) != "new" {
		t.Errorf("chat = %+v", s)
	}
}

// An instance without a memory map may hold any device, so its end leaves the
// free memory of every device unknown. An empty map holds none.
func TestFakeStopWithoutMemoryMap(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		memory map[string]aiserving.Value[int64]
		known  bool
	}{"unknown": {nil, false}, "empty": {map[string]aiserving.Value[int64]{}, true}} {
		f := setup(t, side, true, onService("chat", func(s *service) { s.Memory = c.memory }), func(h *host) {
			h.Devices["gpu-1"] = h.Devices["gpu-0"]
		})
		if err := f.Stop(t.Context(), "chat", "old-1", "op"); err != nil {
			t.Fatal(err)
		}
		for device, d := range f.Host().Devices {
			if free, ok := d.FreeBytes.Get(); ok != c.known || ok && free != 100 {
				t.Errorf("%s map: %s has %d free, known %v", name, device, free, ok)
			}
		}
	}
}

func TestTwoSwitchesAtOnce(t *testing.T) {
	t.Parallel()
	f := setup(t, side, true)
	f.change.Run = func(context.Context) error {
		sent := len(f.Received())
		second := f.change
		second.Host = "other-box"
		_, err := aiserving.Switch(context.Background(), f.rt, second)
		_, recoverErr := f.recover()
		if !errors.Is(err, aiserving.ErrLocked) || !errors.Is(recoverErr, aiserving.ErrLocked) || len(f.Received()) != sent {
			t.Errorf("second switch: %v, recover: %v", err, recoverErr)
		}
		return nil
	}
	if _, err := f.do(t.Context()); err != nil {
		t.Error(err)
	}
}

func TestSystemClock(t *testing.T) {
	t.Parallel()
	clock := aiserving.SystemClock{}
	ended, cancel := clock.Limit(t.Context(), -time.Second)
	defer cancel()
	if err := clock.Wait(ended, time.Hour); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("wait = %v", err)
	}
	if err := clock.Wait(t.Context(), 0); err != nil || clock.Now().IsZero() {
		t.Errorf("wait = %v", err)
	}
}

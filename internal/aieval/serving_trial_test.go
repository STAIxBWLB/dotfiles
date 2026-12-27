package aieval

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	osexec "os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/aiserving"
	"github.com/STAIxBWLB/dotfiles/internal/aiserving/servingtest"
)

// These tests run a trial as the function of a serving switch that always
// restores the state from before. The runtime is the fake of servingtest, and
// a local test server stands for the candidate.

const servingTrialID = "run-serving"

var servingModes = []aiserving.Transition{aiserving.SideBySide, aiserving.Exclusive}

func servingInstance(generation, launch string, port int, bytes int64) aiserving.ServiceState {
	return aiserving.ServiceState{
		State: aiserving.Known(aiserving.Running), Generation: aiserving.Known(generation), Op: aiserving.Known(""),
		Launch: aiserving.Known(launch), Revision: aiserving.Known("rev-" + launch), Port: aiserving.Known(port),
		Memory: map[string]aiserving.Value[int64]{"gpu-0": aiserving.Known(bytes)}, Restart: aiserving.Known("always"),
		Healthy: aiserving.Known(true), Running: aiserving.Known[int64](0), Queued: aiserving.Known[int64](0),
	}
}

func servingLaunch(name string, port int, bytes int64) aiserving.LaunchState {
	return aiserving.LaunchState{
		Available: aiserving.Known(true), Revision: aiserving.Known("rev-" + name), Port: aiserving.Known(port),
		Memory: map[string]aiserving.Value[int64]{"gpu-0": aiserving.Known(bytes)},
	}
}

// candidateServer answers the requests of a trial.
type candidateServer struct {
	*httptest.Server
	sent atomic.Int32
	on   atomic.Pointer[func(n int32, r *http.Request) string]
}

// answer sets the function that names the model of the n-th reply. It may block.
func (c *candidateServer) answer(on func(n int32, r *http.Request) string) { c.on.Store(&on) }

func newCandidateServer(t *testing.T) *candidateServer {
	t.Helper()
	c := &candidateServer{}
	c.answer(func(int32, *http.Request) string { return "served-model" })
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The server sees that a client went away only after it read the body.
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, chatReplyJSON((*c.on.Load())(c.sent.Add(1), r), "ok", "stop", -1, -1))
	}))
	t.Cleanup(c.Close)
	return c
}

// servingTrial is a host with the services chat and embed, a switch of chat to
// the launch new, and a trial of three cases as the function of that switch.
type servingTrial struct {
	*servingtest.Runtime
	server *candidateServer
	rt     aiserving.Runtime
	change aiserving.Change
	before aiserving.HostState
	home   string
	plan   Plan
}

func newServingTrial(t *testing.T, mode aiserving.Transition, home, dir string, server *candidateServer) *servingTrial {
	t.Helper()
	cases := make([]string, 0, 3)
	for _, id := range []string{"a", "b", "c"} {
		cases = append(cases, `{"id":"`+id+`","kind":"service","check":"text","category":"text","prompt":"p","expect_contains":["ok"]}`)
	}
	f := &servingTrial{server: server, home: home, plan: planFor(t, trialFor(t, server.URL, servingTrialID, strings.Join(cases, ","), ""))}
	f.Runtime = servingtest.New(aiserving.HostState{
		Devices: map[string]aiserving.DeviceState{"gpu-0": {
			TotalBytes: aiserving.Known[int64](200), FreeBytes: aiserving.Known[int64](100), Allowed: aiserving.Known(true), Healthy: aiserving.Known(true),
		}},
		Services: map[string]aiserving.ServiceState{
			"chat": servingInstance("old-1", "old", 8000, 60), "embed": servingInstance("embed-1", "embed", 8001, 40),
		},
		Launches: map[string]aiserving.LaunchState{
			"old": servingLaunch("old", 8000, 60), "new": servingLaunch("new", 8002, 70), "embed": servingLaunch("embed", 8001, 40),
		},
	})
	f.before = f.Host()
	f.rt = aiserving.Runtime{Adapter: f.Runtime, Dir: dir, Clock: f.Clock}
	f.change = aiserving.Change{
		Host: "box", Service: "chat", Seen: "old-1", Launch: "new", Transition: mode, Second: "chat-2", Others: []string{"embed"}, Restart: "always",
		Timing: aiserving.Timing{Idle: 30 * time.Second, Healthy: time.Minute, Probe: 5 * time.Second, Restore: 5 * time.Minute, Interval: time.Second},
		Run: func(ctx context.Context) error {
			return RunPlan(ctx, f.home, f.plan, RunOptions{Version: "dev", Out: io.Discard})
		},
	}
	return f
}

// eachServingMode runs a test on a fresh host for both kinds of switch.
func eachServingMode(t *testing.T, test func(t *testing.T, f *servingTrial)) {
	t.Helper()
	for _, mode := range servingModes {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			test(t, newServingTrial(t, mode, t.TempDir(), privateTempDir(t), newCandidateServer(t)))
		})
	}
}

func privateTempDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "serving")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func (f *servingTrial) run(ctx context.Context) (aiserving.Result, error) {
	return aiserving.Switch(ctx, f.rt, f.change)
}

func (f *servingTrial) recover() (aiserving.Result, error) {
	return aiserving.Recover(context.Background(), f.rt, f.change.Host, f.change.Timing)
}

// candidate returns the name under which the launch new runs, if it does.
func (f *servingTrial) candidate() string {
	for name, s := range f.Host().Services {
		if s.State == aiserving.Known(aiserving.Running) && s.Launch == aiserving.Known("new") {
			return name
		}
	}
	return ""
}

// restored checks that the host is as before. Only the generation of chat may
// differ, because an exclusive switch starts it again.
func (f *servingTrial) restored(t *testing.T) {
	t.Helper()
	if name := f.candidate(); name != "" {
		t.Errorf("the candidate still runs as %s", name)
	}
	now := f.Host()
	if !reflect.DeepEqual(now.Devices, f.before.Devices) || !reflect.DeepEqual(now.Services["embed"], f.before.Services["embed"]) {
		t.Errorf("embed or a device differs: %+v", now)
	}
	got, want := now.Services["chat"], f.before.Services["chat"]
	if got.State != want.State || got.Launch != want.Launch || got.Restart != want.Restart || got.Healthy != want.Healthy {
		t.Errorf("chat = %+v, want %+v", got, want)
	}
	generation, _ := got.Generation.Get()
	if answer, err := f.Probe(t.Context(), "chat", generation); err != nil || answer.Revision != want.Revision {
		t.Errorf("probe of chat = %+v, %v", answer, err)
	}
}

// cases returns the outcome of each case of the stored run and checks that no
// trial journal is left.
func (f *servingTrial) cases(t *testing.T) map[string]string {
	t.Helper()
	if open, err := NewStore(f.home).Status(servingTrialID); err != nil || len(open) != 0 {
		t.Errorf("trial journal = %+v, %v", open, err)
	}
	out := map[string]string{}
	for _, id := range []string{"a", "b", "c"} {
		c := storedCase(t, f.home, servingTrialID, id)
		out[id] = strings.TrimSpace(c.Status + " " + c.FailureType)
	}
	return out
}

func wantCases(t *testing.T, got map[string]string, a, b, c string) {
	t.Helper()
	if want := map[string]string{"a": a, "b": b, "c": c}; !maps.Equal(got, want) {
		t.Errorf("cases = %v, want %v", got, want)
	}
}

// evalFiles returns every file of the evaluation store with its content.
func evalFiles(t *testing.T, home string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		files[path] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// untouched checks that the trial did not begin.
func (f *servingTrial) untouched(t *testing.T, result aiserving.Result) {
	t.Helper()
	if files := evalFiles(t, f.home); result.Ran || f.server.sent.Load() != 0 || len(files) != 0 {
		t.Errorf("ran = %v, requests = %d, files = %v", result.Ran, f.server.sent.Load(), files)
	}
}

// succeeds runs the switch and expects a complete trial and the old state.
func (f *servingTrial) succeeds(t *testing.T) {
	t.Helper()
	result, err := f.run(t.Context())
	if err != nil || !result.Ran || result.Function != nil || result.Restore != nil || result.State != aiserving.StateRestored {
		t.Fatalf("result = %+v, %v", result, err)
	}
	if n := f.server.sent.Load(); n != 3 {
		t.Errorf("requests = %d", n)
	}
	wantCases(t, f.cases(t), "pass", "pass", "pass")
	f.restored(t)
}

func servingStep(err error) aiserving.Step {
	if step, ok := errors.AsType[*aiserving.StepError](err); ok {
		return step.Step
	}
	return ""
}

func TestServingTrialRunsAgainstTheVerifiedCandidate(t *testing.T) {
	t.Parallel()
	eachServingMode(t, func(t *testing.T, f *servingTrial) {
		var verified atomic.Bool
		f.OnProbe = func(launch string, _ *aiserving.Answer) error {
			if launch == "new" {
				verified.Store(true)
			}
			return nil
		}
		f.server.answer(func(n int32, _ *http.Request) string {
			if !verified.Load() || f.candidate() == "" {
				t.Errorf("request %d: verified = %v, candidate = %q", n, verified.Load(), f.candidate())
			}
			return "served-model"
		})
		f.succeeds(t)
	})
}

func TestServingTrialCancelledBeforeItStarts(t *testing.T) {
	t.Parallel()
	// Only an exclusive switch stops the old instance before the trial.
	f := newServingTrial(t, aiserving.Exclusive, t.TempDir(), privateTempDir(t), newCandidateServer(t))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.After = func(_ int, r servingtest.Received) {
		if r.Kind == aiserving.KindStop && r.Target == "old-1" {
			cancel()
		}
	}
	result, err := f.run(ctx)
	if !errors.Is(err, context.Canceled) || result.State != aiserving.StateRestored || result.Restore != nil {
		t.Errorf("result = %+v, %v", result, err)
	}
	f.untouched(t, result)
	f.restored(t)
	if got := f.Host().Services["chat"].Generation; got == aiserving.Known("old-1") {
		t.Error("the old instance was not stopped, so the case proves nothing")
	}
}

func TestServingTrialCancelledWhileItRuns(t *testing.T) {
	t.Parallel()
	eachServingMode(t, func(t *testing.T, f *servingTrial) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f.server.answer(func(n int32, r *http.Request) string {
			if n == 2 {
				cancel()
				<-r.Context().Done()
			}
			return "served-model"
		})
		result, err := f.run(ctx)
		if servingStep(err) != aiserving.StepFunction || !errors.Is(err, context.Canceled) {
			t.Errorf("the error does not name the interruption: %v", err)
		}
		if !result.Ran || result.Function == nil || result.Restore != nil || result.State != aiserving.StateRestored {
			t.Errorf("result = %+v", result)
		}
		if n := f.server.sent.Load(); n != 2 {
			t.Errorf("requests = %d", n)
		}
		wantCases(t, f.cases(t), "pass", "missing", "missing")
		f.restored(t)
	})
}

// otherIdentity makes the second reply report a model that the trial does not
// accept, which stops the trial.
func otherIdentity(n int32, _ *http.Request) string {
	if n == 2 {
		return "other-model"
	}
	return "served-model"
}

func TestServingTrialFails(t *testing.T) {
	t.Parallel()
	eachServingMode(t, func(t *testing.T, f *servingTrial) {
		f.server.answer(otherIdentity)
		result, err := f.run(t.Context())
		if servingStep(err) != aiserving.StepFunction || result.Function == nil || result.Restore != nil || result.State != aiserving.StateRestored {
			t.Errorf("result = %+v, %v", result, err)
		}
		if n := f.server.sent.Load(); n != 2 {
			t.Errorf("requests = %d", n)
		}
		wantCases(t, f.cases(t), "pass", "error served-not-accepted", "missing")
		f.restored(t)
	})
}

func TestServingTrialStopsWhenAnotherServiceFails(t *testing.T) {
	t.Parallel()
	eachServingMode(t, func(t *testing.T, f *servingTrial) {
		health := func(healthy bool) {
			f.Edit(func(h *aiserving.HostState) {
				s := h.Services["embed"]
				s.Healthy = aiserving.Known(healthy)
				h.Services["embed"] = s
			})
		}
		// The candidate harms embed for as long as it runs.
		f.server.answer(func(n int32, r *http.Request) string {
			if n == 2 {
				health(false)
				<-r.Context().Done()
			}
			return "served-model"
		})
		f.After = func(_ int, r servingtest.Received) {
			if r.Kind == aiserving.KindStop && r.Target != "old-1" {
				health(true)
			}
		}
		result, err := f.run(t.Context())
		refusal, ok := errors.AsType[*aiserving.Refusal](err)
		if servingStep(err) != aiserving.StepWatch || !ok || refusal.Reason != aiserving.ReasonUnhealthy || !strings.Contains(err.Error(), "embed") {
			t.Errorf("the error does not name the service: %v", err)
		}
		if !result.Ran || result.Function == nil || result.Restore != nil || result.State != aiserving.StateRestored {
			t.Errorf("result = %+v", result)
		}
		if n := f.server.sent.Load(); n != 2 {
			t.Errorf("requests = %d", n)
		}
		// Without the stop the request would end at its own time limit, as an error.
		wantCases(t, f.cases(t), "pass", "missing", "missing")
		f.restored(t)
	})
}

func TestServingTrialRestoreFails(t *testing.T) {
	t.Parallel()
	eachServingMode(t, func(t *testing.T, f *servingTrial) {
		f.server.answer(otherIdentity)
		// The candidate cannot be stopped, so the old state does not come back.
		f.Fault = func(_ int, r servingtest.Received) servingtest.Fault {
			failed := r.Kind == aiserving.KindStop && r.Target != "old-1"
			return servingtest.Fault{Error: failed, NoEffect: failed}
		}
		result, err := f.run(t.Context())
		if servingStep(err) != aiserving.StepFunction || result.Function == nil || result.Restore == nil || result.State != aiserving.StateRecoveryRequired {
			t.Fatalf("result = %+v, %v", result, err)
		}
		if f.candidate() == "" {
			t.Fatal("the candidate does not run, so nothing is left to recover")
		}
		wantCases(t, f.cases(t), "pass", "error served-not-accepted", "missing")
		stored := evalFiles(t, f.home)

		// The journal on disk says so too: it refuses the next switch.
		if again, err := f.run(t.Context()); !errors.Is(err, aiserving.ErrUnsettled) || again.State != aiserving.StateRecoveryRequired || again.Ran {
			t.Errorf("next switch = %+v, %v", again, err)
		}
		f.Fault = nil
		if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored {
			t.Fatalf("recover = %+v, %v", result, err)
		}
		f.restored(t)
		if now := evalFiles(t, f.home); !maps.Equal(now, stored) || f.server.sent.Load() != 2 {
			t.Errorf("requests = %d, store = %v, want %v", f.server.sent.Load(), now, stored)
		}
	})
}

// The environment of the child process of TestServingTrialProcessEnds.
const (
	servingChildMode = "DOT_TEST_SERVING_TRIAL_MODE"
	servingChildRoot = "DOT_TEST_SERVING_TRIAL_ROOT"
	servingChildURL  = "DOT_TEST_SERVING_TRIAL_URL"
)

// servingReplay is what the child leaves for the parent: its plan, and the
// changes that a real host would still show after the process ended.
type servingReplay struct {
	Plan    Plan
	Changes []servingtest.Received
}

// TestServingTrialChild is the process that ends during its trial.
func TestServingTrialChild(t *testing.T) {
	root := os.Getenv(servingChildRoot)
	if root == "" {
		t.Skip("runs as the child process of TestServingTrialProcessEnds")
	}
	server := &candidateServer{Server: &httptest.Server{URL: os.Getenv(servingChildURL)}}
	f := newServingTrial(t, aiserving.Transition(os.Getenv(servingChildMode)), filepath.Join(root, "home"), filepath.Join(root, "serving"), server)
	trial := f.change.Run
	f.change.Run = func(ctx context.Context) error {
		data, err := json.Marshal(servingReplay{f.plan, f.Received()})
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(root, "replay.json"), data, 0600); err != nil {
			return err
		}
		return trial(ctx)
	}
	result, err := f.run(t.Context())
	t.Fatalf("the process did not end during the trial: %+v, %v", result, err)
}

func TestServingTrialProcessEnds(t *testing.T) {
	t.Parallel()
	for _, mode := range servingModes {
		for _, order := range []string{"recover first", "close first"} {
			t.Run(string(mode)+"/"+order, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				for _, name := range []string{"home", "serving"} {
					if err := os.Mkdir(filepath.Join(root, name), 0700); err != nil {
						t.Fatal(err)
					}
				}
				server := newCandidateServer(t)
				inTrial := make(chan struct{})
				server.answer(func(n int32, r *http.Request) string {
					if n == 2 {
						close(inTrial)
						<-r.Context().Done()
					}
					return "served-model"
				})
				endDuringTrial(t, mode, root, server.URL, inTrial)

				data, err := os.ReadFile(filepath.Join(root, "replay.json"))
				if err != nil {
					t.Fatal(err)
				}
				var replay servingReplay
				if err := json.Unmarshal(data, &replay); err != nil {
					t.Fatal(err)
				}
				f := newServingTrial(t, mode, filepath.Join(root, "home"), filepath.Join(root, "serving"), server)
				f.plan = replay.Plan
				f.replay(t, replay.Changes)
				if f.candidate() == "" {
					t.Fatal("the candidate does not run")
				}
				store := NewStore(f.home)
				if open, err := store.Status(servingTrialID); err != nil || len(open) != 1 || open[0].State != "interrupted" || open[0].Finished != 1 {
					t.Fatalf("trial journal = %+v, %v", open, err)
				}

				steps := []func(){
					func() {
						if result, err := f.recover(); err != nil || result.State != aiserving.StateRestored {
							t.Errorf("recover = %+v, %v", result, err)
						}
						f.restored(t)
					},
					func() {
						if err := store.CloseRun(f.plan); err != nil {
							t.Errorf("close = %v", err)
						}
						wantCases(t, f.cases(t), "pass", "missing", "missing")
					},
				}
				if order == "close first" {
					steps[0], steps[1] = steps[1], steps[0]
				}
				steps[0]()
				steps[1]()
				f.restored(t)
				wantCases(t, f.cases(t), "pass", "missing", "missing")
				if n := server.sent.Load(); n != 2 {
					t.Errorf("requests = %d", n)
				}
			})
		}
	}
}

// endDuringTrial starts the child and ends it, without a chance to clean up,
// when its trial waits for a reply.
func endDuringTrial(t *testing.T, mode aiserving.Transition, root, url string, inTrial <-chan struct{}) {
	t.Helper()
	child := osexec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestServingTrialChild$")
	child.Env = append(os.Environ(), servingChildMode+"="+string(mode), servingChildRoot+"="+root, servingChildURL+"="+url)
	var output strings.Builder
	child.Stdout, child.Stderr = &output, &output
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- child.Wait() }()
	select {
	case <-inTrial:
		if err := child.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		<-ended
	case err := <-ended:
		t.Fatalf("the child ended before its trial: %v\n%s", err, output.String())
	}
}

// replay brings the host to where another process left it.
func (f *servingTrial) replay(t *testing.T, changes []servingtest.Received) {
	t.Helper()
	for _, c := range changes {
		var err error
		switch c.Kind {
		case aiserving.KindStart:
			err = f.Start(t.Context(), c.Service, c.Target, c.Op)
		case aiserving.KindStop:
			err = f.Stop(t.Context(), c.Service, c.Target, c.Op)
		case aiserving.KindRestart:
			err = f.SetRestart(t.Context(), c.Service, c.Target, c.Policy, c.Op)
		}
		if err != nil {
			t.Fatalf("%s: %v", c, err)
		}
	}
}

func TestServingTrialRefusedBeforeItStarts(t *testing.T) {
	t.Parallel()
	chat := func(edit func(*aiserving.ServiceState)) func(*aiserving.HostState) {
		return func(h *aiserving.HostState) {
			s := h.Services["chat"]
			edit(&s)
			h.Services["chat"] = s
		}
	}
	allowed := func(ok bool) func(*aiserving.HostState) {
		return func(h *aiserving.HostState) {
			d := h.Devices["gpu-0"]
			d.Allowed = aiserving.Known(ok)
			h.Devices["gpu-0"] = d
		}
	}
	running := func(n int64) func(*aiserving.HostState) {
		return chat(func(s *aiserving.ServiceState) { s.Running = aiserving.Known(n) })
	}
	for name, tc := range map[string]struct {
		modes      []aiserving.Transition
		reason     aiserving.Reason
		wrong, fix func(*aiserving.HostState)
		seen       string // for the later switch, when it differs
	}{
		"excluded device": {servingModes, aiserving.ReasonDevice, allowed(false), allowed(true), ""},
		// A side-by-side switch leaves the old instance and its requests alone.
		"busy service":       {[]aiserving.Transition{aiserving.Exclusive}, aiserving.ReasonBusy, running(1), running(0), ""},
		"changed generation": {servingModes, aiserving.ReasonChanged, chat(func(s *aiserving.ServiceState) { s.Generation = aiserving.Known("old-2") }), nil, "old-2"},
	} {
		for _, mode := range tc.modes {
			t.Run(name+"/"+string(mode), func(t *testing.T) {
				t.Parallel()
				f := newServingTrial(t, mode, t.TempDir(), privateTempDir(t), newCandidateServer(t))
				f.Edit(tc.wrong)
				result, err := f.run(t.Context())
				if refusal, ok := errors.AsType[*aiserving.Refusal](err); !ok || refusal.Reason != tc.reason {
					t.Errorf("result = %+v, %v", result, err)
				}
				f.untouched(t, result)
				if n := len(f.Received()); n != 0 {
					t.Errorf("the host received %d changes", n)
				}
				if tc.fix != nil {
					f.Edit(tc.fix)
				}
				if tc.seen != "" {
					f.change.Seen = tc.seen
				}
				f.succeeds(t)
			})
		}
	}
	t.Run("lock held", func(t *testing.T) {
		eachServingMode(t, func(t *testing.T, f *servingTrial) {
			trial := f.change
			f.change.Run = func(ctx context.Context) error {
				result, err := aiserving.Switch(ctx, f.rt, trial)
				if !errors.Is(err, aiserving.ErrLocked) {
					t.Errorf("result = %+v, %v", result, err)
				}
				f.untouched(t, result)
				return nil
			}
			if result, err := f.run(t.Context()); err != nil || !result.Ran {
				t.Fatalf("the switch that holds the lock = %+v, %v", result, err)
			}
			f.restored(t)
			f.change = trial
			if s := f.Host().Services["chat"]; s.Generation != aiserving.Known("old-1") {
				f.change.Seen, _ = s.Generation.Get()
			}
			f.succeeds(t)
		})
	})
}

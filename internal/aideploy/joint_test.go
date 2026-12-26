package aideploy

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/aiserving"
	"github.com/STAIxBWLB/dotfiles/internal/aiserving/servingtest"
)

// jointConfigs are the agent files of applyFixture, in the order of its plan.
var jointConfigs = []string{".qwen/settings.json", ".pi/agent/models.json", ".pi/agent/settings.json"}

// jointServingFixture is a host that runs chat next to embed, and a
// side-by-side switch of chat that keeps the new instance.
func jointServingFixture(t *testing.T) (*servingtest.Runtime, aiserving.Runtime, aiserving.Change) {
	t.Helper()
	memory := func(n int64) map[string]aiserving.Value[int64] {
		return map[string]aiserving.Value[int64]{"gpu-0": aiserving.Known(n)}
	}
	launch := func(name string, port int, bytes int64) aiserving.LaunchState {
		return aiserving.LaunchState{Available: aiserving.Known(true), Revision: aiserving.Known("rev-" + name), Port: aiserving.Known(port), Memory: memory(bytes)}
	}
	instance := func(generation, name string, port int, bytes int64) aiserving.ServiceState {
		return aiserving.ServiceState{
			State: aiserving.Known(aiserving.Running), Generation: aiserving.Known(generation), Op: aiserving.Known(""),
			Launch: aiserving.Known(name), Revision: aiserving.Known("rev-" + name), Port: aiserving.Known(port), Memory: memory(bytes),
			Restart: aiserving.Known("always"), Healthy: aiserving.Known(true), Running: aiserving.Known[int64](0), Queued: aiserving.Known[int64](0),
		}
	}
	rt := servingtest.New(aiserving.HostState{
		Devices: map[string]aiserving.DeviceState{"gpu-0": {
			TotalBytes: aiserving.Known[int64](200), FreeBytes: aiserving.Known[int64](100), Allowed: aiserving.Known(true), Healthy: aiserving.Known(true),
		}},
		Services: map[string]aiserving.ServiceState{"chat": instance("old-1", "old", 8000, 60), "embed": instance("embed-1", "embed", 8001, 40)},
		Launches: map[string]aiserving.LaunchState{"old": launch("old", 8000, 60), "new": launch("new", 8002, 70), "embed": launch("embed", 8001, 40)},
	})
	dir := filepath.Join(t.TempDir(), "serving")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return rt, aiserving.Runtime{Adapter: rt, Dir: dir, Clock: rt.Clock}, aiserving.Change{
		Host: "box", Service: "chat", Seen: "old-1", Launch: "new", Transition: aiserving.SideBySide, Second: "chat-2",
		Others: []string{"embed"}, Keep: true, Restart: "unless-stopped",
		Timing: aiserving.Timing{Idle: 30 * time.Second, Healthy: time.Minute, Probe: 5 * time.Second, Restore: 5 * time.Minute, Interval: time.Second},
	}
}

// jointLog is one ordered list of what happened to the host, the gateways and
// the agent files. The switch, its function and the gateways write to it from
// their own goroutines.
type jointLog struct {
	home string

	mu      sync.Mutex
	events  []string
	configs map[string]string // the agent files as last seen
	probed  bool
}

// look notes each agent file that changed since the last look. The caller
// holds mu.
func (l *jointLog) look() {
	for _, name := range jointConfigs {
		data, err := os.ReadFile(filepath.Join(l.home, name))
		now := string(data)
		if err != nil {
			now = "unreadable"
		}
		if l.configs[name] != now {
			l.configs[name] = now
			l.events = append(l.events, "config "+name)
		}
	}
}

// add notes an event, after the changes of agent files that came before it.
func (l *jointLog) add(event string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.look()
	l.events = append(l.events, event)
	l.probed = l.probed || event == "probe new"
}

// beforeProbe looks at the agent files as long as nothing may write them.
func (l *jointLog) beforeProbe() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.probed {
		l.look()
	}
}

func (l *jointLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events)
}

func comboModels(steps []any) []string {
	var out []string
	for _, step := range steps {
		if row, ok := step.(map[string]any); ok {
			step = row["model"]
		}
		name, _ := step.(string)
		out = append(out, name)
	}
	return out
}

// The apply run of a promotion is the function of a switch that keeps the new
// instance. Routes and agent files change only after the new instance was
// verified, and a failure can be undone on both sides.
//
// These differences are allowed after a failure, and no others:
//   - the model that was added on east stays, and rollback reports it as kept;
//   - the timestamps of the journals, and the records and backups that dot
//     keeps for itself;
//   - the generation of a service that was started again. Side by side, the old
//     instance is never stopped before a failure, so it is compared too.
func TestPromotionInsideServingSwitch(t *testing.T) {
	// The switch stops the new instance and probes the old one by itself.
	back := []string{"stop chat-2 started-1", "probe old"}
	forward := []string{"start chat-2 new", "probe new", "run", "write east", "write west"}
	for _, tc := range []struct {
		name   string
		events []string
		check  func(t *testing.T, j *joint)
	}{
		{
			name: "success",
			events: slices.Concat(forward, []string{
				"config " + jointConfigs[0], "config " + jointConfigs[1], "config " + jointConfigs[2], "run ended",
				"set-restart chat old-1 no", "stop chat old-1", "set-restart chat-2 started-1 unless-stopped",
			}),
			check: checkJointSuccess,
		},
		{
			name:   "interrupted route write",
			events: slices.Concat(forward, []string{"run ended"}, back),
			check:  checkJointInterrupted,
		},
		{
			name:   "model does not load",
			events: slices.Concat(forward[:1], back),
			check:  checkJointNotLoaded,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := newJoint(t)
			var cancelRun context.CancelFunc
			switch tc.name {
			case "interrupted route write":
				// Only the context of the function ends, not the one of the switch.
				j.gateways["west"].onCommit = func() { cancelRun() }
			case "model does not load":
				j.runtime.OnStart = func(launch string, s *aiserving.ServiceState) {
					if launch == "new" {
						s.Healthy = aiserving.Known(false)
					}
				}
			}
			j.change.Run = func(ctx context.Context) error {
				j.log.add("run")
				defer j.log.add("run ended")
				// The host is read while the function runs.
				select {
				case <-j.read:
				case <-ctx.Done():
					return ctx.Err()
				}
				child, cancel := context.WithCancel(ctx)
				defer cancel()
				cancelRun = cancel
				var err error
				j.report, err = j.store.ApplyPromotion(child, j.opts, j.plan.Fingerprint)
				return err
			}
			j.result, j.err = aiserving.Switch(t.Context(), j.serving, j.change)
			if got := j.log.all(); !slices.Equal(got, tc.events) {
				t.Errorf("events = %q\nwant %q", got, tc.events)
			}
			tc.check(t, j)
			j.neighbor(t)
		})
	}
}

// joint is one promotion, one switch around it and the state before both.
type joint struct {
	store    Store
	opts     PlanOptions
	gateways map[string]*promoteFake
	plan     PromotionPlan
	runtime  *servingtest.Runtime
	serving  aiserving.Runtime
	change   aiserving.Change
	log      *jointLog
	read     chan struct{} // receives when the host is read and somebody waits

	host   aiserving.HostState // before
	files  map[string]string   // the home before
	combos map[string]string   // digests before
	models map[string][]string // before

	mu          sync.Mutex
	inspections int
	unsteady    int

	report PromotionReport
	result aiserving.Result
	err    error
}

func newJoint(t *testing.T) *joint {
	t.Helper()
	j := &joint{read: make(chan struct{}), combos: map[string]string{}, models: map[string][]string{}}
	j.store, j.opts, j.gateways = applyFixture(t)
	j.plan = ready(t, j.store, j.opts)
	j.runtime, j.serving, j.change = jointServingFixture(t)
	j.host, j.files = j.runtime.Host(), treeOfRollback(t, j.store.Home)
	j.log = &jointLog{home: j.store.Home, configs: map[string]string{}}
	for _, name := range jointConfigs {
		if j.log.configs[name] = j.files[name]; j.files[name] == "" {
			t.Fatalf("no agent file %s", name)
		}
	}
	for name, g := range j.gateways {
		j.combos[name], j.models[name] = digest(g.comboSteps), slices.Clone(g.models)
		g.afterWrite = func() { j.log.add("write " + name) }
		// Writes are open from the start, so that an early one is seen.
		g.applying.Store(true)
	}
	j.runtime.Before = func(_ int, r servingtest.Received) { j.log.add(r.String()) }
	j.runtime.OnProbe = func(launch string, _ *aiserving.Answer) error {
		j.log.add("probe " + launch)
		return nil
	}
	embed := j.host.Services["embed"]
	j.runtime.OnInspect = func(_ int, h *aiserving.HostState) error {
		j.log.beforeProbe()
		j.mu.Lock()
		j.inspections++
		// The same healthy generation, and nothing else about it changed.
		if !reflect.DeepEqual(h.Services["embed"], embed) {
			j.unsteady++
		}
		j.mu.Unlock()
		select {
		case j.read <- struct{}{}:
		default:
		}
		return nil
	}
	return j
}

// neighbor checks the second service, in every reading and at the end.
func (j *joint) neighbor(t *testing.T) {
	t.Helper()
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.inspections == 0 || j.unsteady != 0 {
		t.Errorf("the second service differed in %d of %d inspections", j.unsteady, j.inspections)
	}
	if now := j.runtime.Host().Services["embed"]; !reflect.DeepEqual(now, j.host.Services["embed"]) {
		t.Errorf("embed = %+v", now)
	}
}

// writes checks how many writes each gateway received.
func (j *joint) writes(t *testing.T, east, west int32) {
	t.Helper()
	if e, w := j.gateways["east"].writes.Load(), j.gateways["west"].writes.Load(); e != east || w != west {
		t.Errorf("writes: east %d, west %d; want %d and %d", e, w, east, west)
	}
}

// restored checks that the switch put the host back by itself. The stopped
// second instance leaves its name behind.
func (j *joint) restored(t *testing.T, step aiserving.Step) {
	t.Helper()
	failed, ok := errors.AsType[*aiserving.StepError](j.err)
	if !ok || failed.Step != step || j.result.State != aiserving.StateRestored || j.result.Restore != nil {
		t.Errorf("switch: %+v, %v", j.result, j.err)
	}
	now := j.runtime.Host()
	if state, _ := now.Services["chat-2"].State.Get(); state != aiserving.Stopped {
		t.Errorf("chat-2 = %+v", now.Services["chat-2"])
	}
	delete(now.Services, "chat-2")
	if !reflect.DeepEqual(now, j.host) {
		t.Errorf("host = %+v\nwant %+v", now, j.host)
	}
}

func checkJointSuccess(t *testing.T, j *joint) {
	if j.err != nil || j.result.State != aiserving.StateKept || !j.result.Ran || j.result.Function != nil {
		t.Fatalf("switch: %+v, %v", j.result, j.err)
	}
	if j.report.Outcome != "applied" || j.report.Promotion == nil || j.report.Promotion.State != "applied" {
		t.Fatalf("promotion: %+v", j.report)
	}
	services := j.runtime.Host().Services
	if state, _ := services["chat"].State.Get(); state != aiserving.Stopped {
		t.Errorf("chat = %+v", services["chat"])
	}
	kept := services["chat-2"]
	if kept.State != aiserving.Known(aiserving.Running) || kept.Healthy != aiserving.Known(true) || kept.Launch != aiserving.Known("new") ||
		kept.Revision != aiserving.Known("rev-new") || kept.Restart != aiserving.Known("unless-stopped") {
		t.Errorf("chat-2 = %+v", kept)
	}
	j.writes(t, 1, 1)
	edited := 0
	for _, op := range j.plan.Operations {
		switch op.Kind {
		case "combo-set":
			if got := comboModels(j.gateways[op.Gateway].comboSteps); len(op.After) == 0 || !slices.Equal(got, op.After) {
				t.Errorf("combo on %s = %q, want %q", op.Gateway, got, op.After)
			}
		case "client-model":
			for _, f := range op.edits.EditedFiles() {
				edited++
				if data, err := os.ReadFile(f.File); err != nil || !bytes.Equal(data, f.After) {
					t.Errorf("%s is not as planned: %v", filepath.Base(f.File), err)
				}
			}
		}
	}
	if edited != len(jointConfigs) {
		t.Errorf("the plan edits %d agent files, want %d", edited, len(jointConfigs))
	}
	if next, err := j.store.PlanPromotion(t.Context(), j.opts); err != nil || next.Result != "nothing-to-do" {
		t.Errorf("next plan: %s %v %v", next.Result, next.Blockers, err)
	}
}

func checkJointInterrupted(t *testing.T, j *joint) {
	if !j.result.Ran || j.result.Function == nil || j.report.Outcome != "degraded" || j.report.Promotion == nil {
		t.Fatalf("promotion: %+v, %v", j.report, j.result.Function)
	}
	j.restored(t, aiserving.StepFunction)
	j.writes(t, 1, 1)
	// The route did change, so the switch alone does not undo everything.
	if digest(j.gateways["west"].comboSteps) == j.combos["west"] {
		t.Error("the interrupted write did not land")
	}

	out, err := j.store.RollbackPromotion(t.Context(), j.report.Promotion.ID, false)
	if err != nil || out.Outcome != "rolled-back" || out.Promotion == nil || out.Promotion.State != "rolled-back" {
		t.Fatalf("rollback: %+v, %v", out, err)
	}
	if op := out.Promotion.Operations[0]; op.Kind != "model-add" || op.Gateway != "east" || op.Rollback != "kept" {
		t.Errorf("the added model: %+v", op)
	}
	// One forward write and one undo on west. The model on east stays.
	j.writes(t, 1, 2)
	for name, g := range j.gateways {
		want := j.models[name]
		if name == "east" {
			want = append(slices.Clone(want), "east/model")
		}
		if digest(g.comboSteps) != j.combos[name] || !slices.Equal(g.models, want) {
			t.Errorf("%s: combo %v, models %q", name, g.comboSteps, g.models)
		}
	}
	after := treeOfRollback(t, j.store.Home)
	for name, data := range j.files {
		if after[name] != data {
			t.Errorf("%s differs after the rollback", name)
		}
	}
	for name := range after {
		if _, before := j.files[name]; !before && !strings.HasPrefix(name, ".local/share/dotfiles/ai/") && !strings.Contains(name, ".bak-") {
			t.Errorf("%s was left behind", name)
		}
	}
	// The rollback of the routes does not touch the host.
	j.restored(t, aiserving.StepFunction)
}

func checkJointNotLoaded(t *testing.T, j *joint) {
	if j.result.Ran || j.result.Function != nil || !errors.Is(j.err, aiserving.ErrLimit) {
		t.Errorf("switch: %+v, %v", j.result, j.err)
	}
	j.restored(t, aiserving.StepHealthy)
	j.writes(t, 0, 0)
	for name, g := range j.gateways {
		if digest(g.comboSteps) != j.combos[name] || !slices.Equal(g.models, j.models[name]) {
			t.Errorf("%s: combo %v, models %q", name, g.comboSteps, g.models)
		}
	}
	// No promotion began, so there is nothing for a rollback to undo.
	if rows, err := j.store.Promotions(""); err != nil || len(rows) != 0 {
		t.Errorf("journal: %+v, %v", rows, err)
	}
	if !maps.Equal(treeOfRollback(t, j.store.Home), j.files) {
		t.Error("the home changed")
	}
}

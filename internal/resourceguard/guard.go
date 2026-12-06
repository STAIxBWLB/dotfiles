// Package resourceguard admits one heavyweight job per repository, across all
// worktrees and agent profiles, while enforcing shared host-pressure recovery.
// It is a thin adapter over internal/admission, the engine behind `dot admit`,
// so tooling updates and `dot admit` contend for the same slots (#162).
// dot's own installs and updates (the "tooling" scope) are light: they take the
// host-wide maintenance slot so they never overlap, but skip the pressure gate
// and the uncovered-work scan (#515).
package resourceguard

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/admission"
	"github.com/STAIxBWLB/dotfiles/internal/config"
	"github.com/STAIxBWLB/dotfiles/internal/exec"
	"github.com/STAIxBWLB/dotfiles/internal/watchdog"
)

// Options selects the slot. HomeDir is accepted for callers' symmetry but
// never partitions a slot: slots belong to the real user and repository.
type Options struct {
	HomeDir    string
	Purpose    string
	ProjectDir string
	ScopeKey   string // "tooling" selects the host-wide maintenance slot
	// Unbounded marks maintenance work whose cost dot cannot bound, such as a
	// brew upgrade of an unverified recipe: it keeps the pressure gate and the
	// uncovered-work scan that dot's own light installs and updates skip.
	Unbounded bool
}

// DeferredError reports that admission deferred the job; callers retry later.
type DeferredError struct {
	Reason string
}

func (e *DeferredError) Error() string { return "deferred-resource-pressure: " + e.Reason }

// sampleInterval paces WaitAcquire's retries.
const sampleInterval = 15 * time.Second

type adapter struct {
	root        func() (string, error)
	runner      *exec.Runner
	monitor     func() *admission.Monitor
	uncovered   func(ctx context.Context, dir string, maintenance bool, leased []int, settings admission.UncoveredSettings) ([]string, error)
	lease       func(ctx context.Context, runner *exec.Runner, dir string) (admission.Lease, error)
	resolve     func(ctx context.Context, runner *exec.Runner, dir string) (string, error)
	parentLease func(ctx context.Context, store *admission.Store, scope, class string, childPID int) bool
	heartbeat   time.Duration
	// configPath names the user config file the policy and the relax override
	// are read from. Nil means no config layer, which keeps tests deterministic
	// on any host.
	configPath func() string
	// now is the clock a slow step's post-check reads: the uncovered scan
	// outlasts the policy it ran under, so a test sets this to put an override's
	// expiry inside the scan window. Nil is the real clock.
	now func() time.Time
}

func native() *adapter {
	runner := exec.NewProbeRunner()
	return &adapter{
		root:   admission.UserStateRoot,
		runner: runner,
		monitor: func() *admission.Monitor {
			home, _ := os.UserHomeDir()
			return &admission.Monitor{Runner: runner, Home: home}
		},
		uncovered: admission.FindUncovered,
		lease:     admission.SelfLease,
		resolve:   admission.ResolveScope,
		parentLease: func(ctx context.Context, store *admission.Store, scope, class string, childPID int) bool {
			return hasLiveParentLease(ctx, runner, store, scope, class, childPID)
		},
		heartbeat:  admission.DefaultHeartbeatInterval,
		configPath: config.StatePath,
	}
}

// Acquire fails promptly on contention, pressure, unknown telemetry, or
// uncovered heavy work.
func Acquire(ctx context.Context, opts Options) (func(), error) {
	return native().acquire(ctx, opts)
}

// policy resolves the effective admission policy from the real user's config
// and any active relax override.
func (a *adapter) policy() (admission.Policy, error) {
	root, err := a.root()
	if err != nil {
		return admission.Policy{}, err
	}
	configPath := ""
	if a.configPath != nil {
		configPath = a.configPath()
	}
	return admission.NewStore(root, a.runner).ResolvePolicy(admission.ResolveOptions{ConfigPath: configPath})
}

func retryAcquire(ctx context.Context, maxWait, delay time.Duration, attempt func(context.Context) (func(), error), retryable func(error) bool, timeoutLabel string) (func(), error) {
	waitCtx, cancel := context.WithTimeout(ctx, maxWait)
	defer cancel()
	var lastErr error
	for {
		release, err := attempt(waitCtx)
		if err == nil {
			return release, nil
		}
		lastErr = err
		if !retryable(err) {
			return nil, err
		}
		select {
		case <-waitCtx.Done():
			return nil, fmt.Errorf("%w (%s: %v)", lastErr, timeoutLabel, waitCtx.Err())
		case <-time.After(delay):
		}
	}
}

// WaitAcquire retries deferrals with bounded, cancellable waits.
func WaitAcquire(ctx context.Context, opts Options, maxWait time.Duration) (func(), error) {
	return native().waitAcquire(ctx, opts, maxWait)
}

func (a *adapter) waitAcquire(ctx context.Context, opts Options, maxWait time.Duration) (func(), error) {
	return retryAcquire(ctx, maxWait, sampleInterval, func(ctx context.Context) (func(), error) {
		return a.acquire(ctx, opts)
	}, func(err error) bool {
		var deferred *DeferredError
		return errors.As(err, &deferred)
	}, "wait ended")
}

func (a *adapter) acquire(ctx context.Context, opts Options) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir := opts.ProjectDir
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		dir = wd
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs // the lease records it; `dot admit status` prints it
	}
	scope, class := "", admission.ClassHeavy
	switch opts.ScopeKey {
	case "":
		s, err := a.resolve(ctx, a.runner, dir)
		if err != nil {
			return nil, &DeferredError{Reason: err.Error()}
		}
		scope = s
	case "tooling":
		scope, class = admission.MaintenanceScope, admission.ClassMaintenance
	default:
		return nil, fmt.Errorf("unknown shared resource scope %q", opts.ScopeKey)
	}
	// dot's own installs and updates are light (#515): they take the slot so they
	// never overlap, but neither the pressure gate nor the uncovered scan can
	// defer them.
	light := class == admission.ClassMaintenance && !opts.Unbounded
	// A child of a job that already holds this slot runs inside it.
	nested := admission.NestedSlot(os.Getenv(admission.NestedEnv), scope, class)
	if nested && class != admission.ClassMaintenance {
		return func() {}, nil
	}
	root, err := a.root()
	if err != nil {
		return nil, err
	}
	store := admission.NewStore(root, a.runner)
	configPath := ""
	if a.configPath != nil {
		configPath = a.configPath()
	}
	policy, err := store.ResolvePolicy(admission.ResolveOptions{ConfigPath: configPath})
	if err != nil {
		return nil, err
	}
	// One resolve feeds the gate, the slot take and the scan, so one snapshot
	// records the override all three acted on; the commit point below requires it
	// to still be the active one.
	var watch admission.RelaxWatch
	if !light || relaxSetsSlot(policy) {
		// A light acquisition acts on the slot settings alone, so only an
		// override of those must still be in force at the commit point.
		watch.Note(policy)
	}

	if !light {
		if err := a.gate(ctx, store, policy); err != nil {
			return nil, err
		}
	}
	if nested && a.parentLease != nil && a.parentLease(ctx, store, scope, class, os.Getpid()) {
		// A verified ancestor owns this exact maintenance slot; run inside it.
		if !light {
			// Unbounded work re-scans after its gate and immediately before reuse,
			// because uncovered work may have started while the gate sampled.
			jobs, scanErr := a.scanUncovered(ctx, dir, true, store, policy)
			if scanErr != nil {
				return nil, &DeferredError{Reason: "heavy-work inventory unavailable: " + scanErr.Error()}
			}
			if len(jobs) > 0 {
				return nil, &DeferredError{Reason: "uncovered heavyweight work: " + strings.Join(jobs, ", ")}
			}
			if err := a.commitCheck(&watch); err != nil {
				return nil, &DeferredError{Reason: err.Error()}
			}
		}
		return func() {}, nil
	}
	lease, err := a.lease(ctx, a.runner, dir)
	if err != nil {
		return nil, err
	}
	if lease.Session == "" {
		lease.Session = opts.Purpose // names the job in `dot admit status`
	}
	capacity := policy.Slots.For(class)
	slot, holder, err := store.AcquireWithOptions(ctx, scope, class, lease, admission.AcquireOptions{
		Capacity: capacity,
		Overflow: policy.Ignore.Slot,
	})
	if err != nil {
		return nil, err
	}
	if slot == nil {
		reason := "another heavyweight job owns scope " + scope
		if holder != nil {
			reason += fmt.Sprintf(" (%s, pid %d)", holder.Owner, holder.PID)
		}
		return nil, &DeferredError{Reason: reason}
	}
	// A bypassed capacity still holds a lease, in an overflow slot: it stays
	// visible in status and its process tree stays covered for other callers.
	admission.NoteOverflowSlot(os.Stderr, slot.Lease(), capacity, policy.IgnoreSource)
	// Scan with the slot held, so the job that owned it is never mistaken for
	// uncovered work; release it again on defer.
	if !light {
		jobs, err := a.scanUncovered(ctx, dir, class == admission.ClassMaintenance, store, policy)
		if err != nil || len(jobs) > 0 {
			_ = slot.Release()
			if err != nil {
				return nil, &DeferredError{Reason: "heavy-work inventory unavailable: " + err.Error()}
			}
			return nil, &DeferredError{Reason: "uncovered heavyweight work: " + strings.Join(jobs, ", ")}
		}
	}
	// Commit point: everything above acted on the policy resolved at the top, and
	// the gate, the slot take and the scan each ran after that read. An override
	// that ended or was rewritten in between must not admit this job, so the slot
	// goes back and the caller's retry loop starts over on the fresh limits.
	if err := a.commitCheck(&watch); err != nil {
		_ = slot.Release()
		return nil, &DeferredError{Reason: err.Error()}
	}

	// Children inherit the nested marker, so a `dot admit` invocation
	// inside this job runs in the slot instead of deadlocking on it.
	// ponytail: process-wide env; fine while one guarded job runs per process.
	prev, hadPrev := os.LookupEnv(admission.NestedEnv)
	marker := admission.NestedEnvValue(scope, class)
	if light {
		// The gate did not run, so a nested `dot admit` must not skip it.
		marker = admission.NestedSlotOnlyEnvValue(scope, class)
	}
	_ = os.Setenv(admission.NestedEnv, marker)
	stopHeartbeat := keepAlive(slot, a.heartbeat)
	var once sync.Once
	return func() {
		once.Do(func() {
			stopHeartbeat()
			if hadPrev {
				_ = os.Setenv(admission.NestedEnv, prev)
			} else {
				_ = os.Unsetenv(admission.NestedEnv)
			}
			_ = slot.Release()
		})
	}, nil
}

// relaxSetsSlot reports whether the active override set what a light
// acquisition acts on: the maintenance slot capacity or a slot bypass.
func relaxSetsSlot(p admission.Policy) bool {
	if p.Relax == nil {
		return false
	}
	if p.Source(admission.KeyMaintenanceSlots) == admission.SourceRelax {
		return true
	}
	set, err := p.Relax.IgnoreSet()
	return err != nil || set.Slot
}

// relaxSetsHostCheck reports whether the active override changes what
// CheckHost acts on: the pressure thresholds, the uncovered-work settings, or
// their bypasses. Resolved keys are canonical, so a prefix match holds.
func relaxSetsHostCheck(p admission.Policy) bool {
	if p.Relax == nil {
		return false
	}
	set, err := p.Relax.IgnoreSet()
	if err != nil || set.Pressure || set.Uncovered {
		return true
	}
	for key, source := range p.Sources {
		if source == admission.SourceRelax && (strings.HasPrefix(key, admission.SectionThresholds+".") || strings.HasPrefix(key, admission.SectionUncovered+".")) {
			return true
		}
	}
	return false
}

// CheckHost runs the host-pressure gate and the host-wide uncovered-work scan
// without taking a slot. A light maintenance job calls it, inside its slot,
// before a step that may turn heavy, such as a Homebrew formula upgrade that
// builds from source when no bottle fits the host (#515). On admission it
// returns commit, a cheap check the caller runs right before the step: it
// defers when an override the check relied on has since ended or changed.
func CheckHost(ctx context.Context) (commit func() error, err error) {
	return native().checkHost(ctx)
}

func (a *adapter) checkHost(ctx context.Context) (func() error, error) {
	root, err := a.root()
	if err != nil {
		return nil, err
	}
	store := admission.NewStore(root, a.runner)
	policy, err := a.policy()
	if err != nil {
		return nil, err
	}
	if !relaxSetsHostCheck(policy) {
		// Neither the gate's sample deadline nor the commit watches an override
		// that changes nothing the check acts on (slots, prebuilt.*).
		policy.Relax = nil
	}
	var watch admission.RelaxWatch
	watch.Note(policy)
	if err := a.gate(ctx, store, policy); err != nil {
		return nil, err
	}
	dir, _ := os.Getwd()
	jobs, err := a.scanUncovered(ctx, dir, true, store, policy)
	if err != nil {
		return nil, &DeferredError{Reason: "heavy-work inventory unavailable: " + err.Error()}
	}
	if len(jobs) > 0 {
		return nil, &DeferredError{Reason: "uncovered heavyweight work: " + strings.Join(jobs, ", ")}
	}
	// At the step, the override the gate and the scan acted on must still be
	// in force. The commit stays cheap so it can sit at the mutation boundary.
	commit := func() error {
		if err := a.commitCheck(&watch); err != nil {
			return &DeferredError{Reason: err.Error()}
		}
		return nil
	}
	if err := commit(); err != nil {
		return nil, err
	}
	return commit, nil
}

// gate runs the host-pressure gate for a heavy acquisition.
func (a *adapter) gate(ctx context.Context, store *admission.Store, policy admission.Policy) error {
	monitor := a.monitor()
	gate := admission.GatePolicy{Thresholds: policy.Thresholds}
	gate.Ignore, gate.IgnoreSource = policy.Ignore, policy.IgnoreSource
	if policy.Relax != nil {
		// The probe runs after this read, so an override that ends during it must
		// not judge the sample it produced.
		gate.ValidUntil = policy.Relax.ExpiresAt
	}
	// The Linux MemAvailable mapping reads the level the gate judges against.
	monitor.Thresholds = &gate.Thresholds
	// The probes are bounded on their own; a caller canceling mid-probe must
	// not record failed telemetry into the shared history.
	d, err := store.GateWithPolicy(context.WithoutCancel(ctx), monitor, gate)
	if err != nil {
		return err
	}
	if d.PressureIgnored {
		admission.NoteIgnoredPressure(os.Stderr, d)
	}
	if !d.Admit {
		return &DeferredError{Reason: strings.Join(d.Reasons, "; ")}
	}
	if ctx.Err() != nil {
		// The wait ended during the gate; report it as a deferral, not as a
		// later identity-probe failure.
		return &DeferredError{Reason: "the gate outlived the wait"}
	}
	return nil
}

// scanUncovered runs the uncovered-work scan under the resolved settings. A
// bypassed uncovered rule still scans — the findings are named on stderr, so the
// person sees what the limit would have deferred — and then admits. The commit
// point, not this function, is what requires the override behind the settings to
// still be in force once the scan returns.
func (a *adapter) scanUncovered(ctx context.Context, dir string, maintenance bool, store *admission.Store, policy admission.Policy) ([]string, error) {
	jobs, err := a.uncovered(ctx, dir, maintenance, admission.LeasedPIDs(store), policy.Uncovered)
	if err != nil || len(jobs) == 0 {
		return jobs, err
	}
	if policy.Ignore.Uncovered {
		admission.NoteIgnoredUncovered(os.Stderr, jobs, policy.IgnoreSource)
		return nil, nil
	}
	return jobs, nil
}

// commitCheck is the resourceguard commit point: the overrides this acquire
// acted on (the gate, the slot take with its capacity and bypass, the scan with
// its settings) must still be the active ones. Every one of them was read before
// the step it fed, so an override that ended or was rewritten in between must
// not admit this job. The judgment uses this read's clock, not the resolver's,
// because the resolver prunes on its own clock and can still report an ended
// override as live; a failure is a deferral, and the caller's retry loop
// (WaitAcquire, the prebuilt budget) starts over on the limits now in force.
func (a *adapter) commitCheck(watch *admission.RelaxWatch) error {
	fresh, err := a.policy()
	if err != nil {
		return err
	}
	return watch.Verify(fresh, a.nowTime())
}

// nowTime is the clock the commit point reads. Nil is the real clock, so a test
// can put an override's expiry inside the admission.
func (a *adapter) nowTime() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

// keepAlive heartbeats slot until the returned func is called.
func keepAlive(slot *admission.Slot, every time.Duration) (stop func()) {
	stopCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-t.C:
				_ = slot.Heartbeat()
			}
		}
	}()
	return func() {
		close(stopCh)
		<-done
	}
}

// HoldBackgroundSync holds a lease named purpose while dot's own peer sync or
// mirror push runs (#267). `dot admit status` lists it with its start time,
// and the uncovered-work scan treats the leased process tree as covered, so
// the sync's rsync children never defer heavy work in another repository or
// the maintenance slot. It never defers or blocks the sync: there is no gate,
// and any failure returns a no-op release.
func HoldBackgroundSync(ctx context.Context, purpose string) (release func()) {
	return native().holdBackground(ctx, purpose)
}

func (a *adapter) holdBackground(ctx context.Context, purpose string) func() {
	noop := func() {}
	root, err := a.root()
	if err != nil {
		return noop
	}
	dir, _ := os.Getwd()
	lease, err := a.lease(ctx, a.runner, dir)
	if err != nil {
		return noop
	}
	slot, _, err := admission.NewStore(root, a.runner).Acquire(ctx, purpose, admission.ClassBackground, lease)
	if err != nil || slot == nil {
		return noop
	}
	stopHeartbeat := keepAlive(slot, a.heartbeat)
	var once sync.Once
	return func() {
		once.Do(func() {
			stopHeartbeat()
			_ = slot.Release()
		})
	}
}

func hasLiveParentLease(ctx context.Context, runner *exec.Runner, store *admission.Store, scope, class string, childPID int) bool {
	if !admission.NestedSlot(os.Getenv(admission.NestedEnv), scope, class) || scope != admission.MaintenanceScope || class != admission.ClassMaintenance {
		return false
	}
	leases, err := store.ListLeases()
	if err != nil {
		return false
	}
	var candidates []admission.Lease
	for _, lease := range leases {
		// A maintenance scope can hold several leases at once (a configured
		// capacity above one, or an overflow slot a bypass took), so the parent
		// is whichever candidate this child's process tree descends from, not
		// "the only lease on the scope".
		if lease.Scope == scope && lease.Class == class {
			candidates = append(candidates, lease)
		}
	}
	if len(candidates) == 0 {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	res, err := runner.RunQuery(probeCtx, "ps", "-Ao", watchdog.PSArgs)
	if err != nil {
		return false
	}
	processes, err := watchdog.ParsePS(res.Stdout)
	if err != nil {
		return false
	}
	byPID := make(map[int]watchdog.Process, len(processes))
	for _, process := range processes {
		byPID[process.PID] = process
	}
	now := time.Now()
	for _, parent := range candidates {
		if parent.PID <= 0 || parent.PIDStart == "" || now.After(parent.Deadline) {
			continue
		}
		match, err := watchdog.ProcessStartMatches(probeCtx, runner, parent.PID, parent.PIDStart)
		if err != nil || !match {
			continue
		}
		ancestor, ok := byPID[parent.PID]
		if !ok || ancestor.Started != parent.PIDStart {
			continue
		}
		// `dot admit` may transfer the lease identity to its wrapped child after
		// exec; processHasAncestor accepts a self match only after these identity
		// checks have succeeded.
		if processHasAncestor(childPID, parent.PID, byPID) {
			return true
		}
	}
	return false
}

func processHasAncestor(childPID, ancestorPID int, processes map[int]watchdog.Process) bool {
	seen := make(map[int]bool)
	current, ok := processes[childPID]
	if !ok || current.PID == 0 {
		return false
	}
	if childPID == ancestorPID {
		return true
	}
	for depth := 0; depth < 64 && current.PPID > 0; depth++ {
		pid := current.PPID
		if pid == ancestorPID {
			return true
		}
		if seen[pid] {
			return false
		}
		seen[pid] = true
		current, ok = processes[pid]
		if !ok {
			return false
		}
	}
	return false
}

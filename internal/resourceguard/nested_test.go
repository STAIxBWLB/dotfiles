package resourceguard

import (
	"context"
	"errors"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/admission"
	execprobe "github.com/STAIxBWLB/dotfiles/internal/exec"
	"github.com/STAIxBWLB/dotfiles/internal/watchdog"
)

const (
	nestedParentHelperEnv = "DOT_TEST_NESTED_PARENT_HELPER"
	nestedParentRootEnv   = "DOT_TEST_NESTED_PARENT_ROOT"
)

// criticalMonitor fails the test if dot's own maintenance work ever probes
// host pressure (#515).
func criticalMonitor(t *testing.T) func() *admission.Monitor {
	return func() *admission.Monitor {
		return &admission.Monitor{GOOS: "darwin", SnapshotFunc: func(context.Context, *admission.Monitor) admission.PressureSnapshot {
			t.Error("maintenance acquisition probed host pressure")
			return admission.PressureSnapshot{Platform: "darwin", MemoryLevel: admission.MemoryCritical}
		}}
	}
}

func TestVerifiedParentReuseSkipsGateAndScan(t *testing.T) {
	if os.Getenv(nestedParentHelperEnv) == "1" {
		return
	}
	root := t.TempDir()
	runner := execprobe.NewProbeRunner()
	started, err := admission.ProcessStart(context.Background(), runner, os.Getpid())
	if err != nil {
		t.Fatalf("read parent process start: %v", err)
	}
	store := admission.NewStore(root, runner)
	parent, _, err := store.Acquire(context.Background(), admission.MaintenanceScope, admission.ClassMaintenance, admission.Lease{
		Owner: "verified-parent@test", PID: os.Getpid(), PIDStart: started,
	})
	if err != nil || parent == nil {
		t.Fatalf("seed parent maintenance lease: %v", err)
	}
	defer func() { _ = parent.Release() }()

	marker := admission.NestedEnvValue(admission.MaintenanceScope, admission.ClassMaintenance)
	cmd := osexec.Command(os.Args[0], "-test.run=^TestNestedParentReuseHelper$")
	cmd.Env = envWith(os.Environ(), nestedParentHelperEnv, "1")
	cmd.Env = envWith(cmd.Env, nestedParentRootEnv, root)
	cmd.Env = envWith(cmd.Env, admission.NestedEnv, marker)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("authenticated nested maintenance: %v\n%s", err, output)
	}
}

// TestNestedParentReuseHelper runs as a child process so the validator sees a
// real PID/start pair and process ancestry, as it does under dot admit.
func TestNestedParentReuseHelper(t *testing.T) {
	if os.Getenv(nestedParentHelperEnv) != "1" {
		return
	}
	root := os.Getenv(nestedParentRootEnv)
	runner := execprobe.NewProbeRunner()
	store := admission.NewStore(root, runner)
	a := &adapter{
		root:   func() (string, error) { return root, nil },
		runner: runner,
		parentLease: func(ctx context.Context, got *admission.Store, scope, class string, childPID int) bool {
			return hasLiveParentLease(ctx, runner, got, scope, class, childPID)
		},
		lease: func(context.Context, *execprobe.Runner, string) (admission.Lease, error) {
			return admission.Lease{}, errors.New("valid parent should have reused its lease")
		},
		monitor: criticalMonitor(t),
		uncovered: func(context.Context, string, bool, []int, admission.UncoveredSettings) ([]string, error) {
			t.Error("maintenance acquisition scanned for uncovered work")
			return nil, nil
		},
	}
	release, err := a.acquire(context.Background(), Options{Purpose: "verified nested update", ScopeKey: "tooling"})
	if err != nil {
		t.Fatalf("acquire with authenticated parent: %v", err)
	}
	release()
	leases, err := store.ListLeases()
	if err != nil || len(leases) != 1 || leases[0].Owner != "verified-parent@test" {
		t.Fatalf("nested path changed parent lease: leases=%+v err=%v", leases, err)
	}
}

// A forged nested marker cannot reuse a maintenance slot it does not hold: the
// acquisition contends for the slot like any other and defers while it is busy.
func TestForgedNestedMaintenanceMarkerCannotReuseSlot(t *testing.T) {
	t.Setenv(admission.IgnoreEnv, "") // a shell with the bypass exported must not flip this
	snap, jobs := healthySnapshot(), []string(nil)
	a, store := testAdapter(t, &snap, &jobs)
	t.Setenv(admission.NestedEnv, admission.NestedEnvValue(admission.MaintenanceScope, admission.ClassMaintenance))
	holder, _, err := store.Acquire(context.Background(), admission.MaintenanceScope, admission.ClassMaintenance, admission.Lease{
		Owner: "other-update@test", PID: os.Getpid(), PIDStart: "other-start",
	})
	if err != nil || holder == nil {
		t.Fatalf("seed busy maintenance slot: %v", err)
	}
	defer func() { _ = holder.Release() }()
	a.monitor = criticalMonitor(t)
	a.parentLease = func(context.Context, *admission.Store, string, string, int) bool { return false }
	_, err = a.acquire(context.Background(), Options{Purpose: "forged nested update", ScopeKey: "tooling"})
	if !deferred(err) || !strings.Contains(err.Error(), "another heavyweight job owns scope") {
		t.Fatalf("forged marker result = %v, want a busy-slot defer", err)
	}
	leases, err := store.ListLeases()
	if err != nil || len(leases) != 1 || leases[0].Owner != "other-update@test" {
		t.Fatalf("forged marker changed the slot: leases=%+v err=%v", leases, err)
	}
}

// Unbounded maintenance work (a brew upgrade of an unverified recipe) keeps the
// full gate: a forged nested marker cannot skip it, and an authenticated parent
// is reused only after the gate and a fresh host-wide inventory.
func TestForgedNestedMaintenanceMarkerCannotSkipFullGate(t *testing.T) {
	t.Setenv(admission.IgnoreEnv, "") // a shell with the bypass exported must not flip this
	snap, jobs := healthySnapshot(), []string(nil)
	a, store := testAdapter(t, &snap, &jobs)
	t.Setenv(admission.NestedEnv, admission.NestedEnvValue(admission.MaintenanceScope, admission.ClassMaintenance))
	snap.MemoryLevel = admission.MemoryCritical
	probeCalls, leaseCalls, scanCalls, parentChecks := 0, 0, 0, 0
	a.monitor = func() *admission.Monitor {
		return &admission.Monitor{GOOS: "darwin", SnapshotFunc: func(context.Context, *admission.Monitor) admission.PressureSnapshot {
			probeCalls++
			return snap
		}}
	}
	a.parentLease = func(context.Context, *admission.Store, string, string, int) bool {
		parentChecks++
		return true
	}
	a.lease = func(context.Context, *execprobe.Runner, string) (admission.Lease, error) {
		leaseCalls++
		return admission.Lease{}, nil
	}
	a.uncovered = func(context.Context, string, bool, []int, admission.UncoveredSettings) ([]string, error) {
		scanCalls++
		return nil, nil
	}
	_, err := a.acquire(context.Background(), Options{Purpose: "forged full maintenance", ScopeKey: "tooling", Unbounded: true})
	if !deferred(err) || !strings.Contains(err.Error(), "memory pressure critical") {
		t.Fatalf("forged full-maintenance marker = %v, want critical-pressure defer", err)
	}
	if probeCalls != 1 || leaseCalls != 0 || scanCalls != 0 || parentChecks != 0 {
		t.Fatalf("forged-path calls: probes=%d leases=%d scans=%d parent-checks=%d", probeCalls, leaseCalls, scanCalls, parentChecks)
	}
	leases, err := store.ListLeases()
	if err != nil || len(leases) != 0 {
		t.Fatalf("blocked full gate created a lease: leases=%+v err=%v", leases, err)
	}
}

func TestAuthenticatedNestedMaintenanceRunsFullGateAndFreshInventory(t *testing.T) {
	snap, jobs := healthySnapshot(), []string(nil)
	a, store := testAdapter(t, &snap, &jobs)
	t.Setenv(admission.NestedEnv, admission.NestedEnvValue(admission.MaintenanceScope, admission.ClassMaintenance))
	parent, _, err := store.Acquire(context.Background(), admission.MaintenanceScope, admission.ClassMaintenance, admission.Lease{
		Owner: "authenticated-full-parent@test", PID: os.Getpid(), PIDStart: "parent-start",
	})
	if err != nil || parent == nil {
		t.Fatalf("seed full-gate parent lease: %v", err)
	}
	defer func() { _ = parent.Release() }()
	probeCalls, leaseCalls, scanCalls := 0, 0, 0
	a.monitor = func() *admission.Monitor {
		return &admission.Monitor{GOOS: "darwin", SnapshotFunc: func(context.Context, *admission.Monitor) admission.PressureSnapshot {
			probeCalls++
			return snap
		}}
	}
	a.parentLease = func(_ context.Context, got *admission.Store, scope, class string, childPID int) bool {
		return scope == admission.MaintenanceScope && class == admission.ClassMaintenance && childPID == os.Getpid() && got.Root == store.Root
	}
	a.lease = func(context.Context, *execprobe.Runner, string) (admission.Lease, error) {
		leaseCalls++
		return admission.Lease{}, errors.New("authenticated nested maintenance should reuse its parent")
	}
	a.uncovered = func(_ context.Context, _ string, maintenance bool, leased []int, _ admission.UncoveredSettings) ([]string, error) {
		scanCalls++
		if !maintenance {
			t.Error("full maintenance reentry did not run a host-wide inventory")
		}
		foundParent := false
		for _, pid := range leased {
			foundParent = foundParent || pid == os.Getpid()
		}
		if !foundParent {
			t.Errorf("full maintenance inventory omitted parent PID: %v", leased)
		}
		return nil, nil
	}
	release, err := a.acquire(context.Background(), Options{Purpose: "authenticated full maintenance", ScopeKey: "tooling", Unbounded: true})
	if err != nil {
		t.Fatalf("authenticated nested full-gate acquire: %v", err)
	}
	release()
	if probeCalls != 1 || scanCalls != 1 || leaseCalls != 0 {
		t.Fatalf("full reentry calls: probes=%d scans=%d lease-acquires=%d", probeCalls, scanCalls, leaseCalls)
	}
	if _, err := os.Stat(store.HistoryPath()); err != nil {
		t.Fatalf("default full-gate history missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(store.Root, admission.PrebuiltHistoryFile)); !os.IsNotExist(err) {
		t.Fatalf("full gate wrote prebuilt history: %v", err)
	}
}

func TestNestedHeavyClassStillReusesParentWithoutGate(t *testing.T) {
	snap, jobs := healthySnapshot(), []string(nil)
	a, _ := testAdapter(t, &snap, &jobs)
	t.Setenv(admission.NestedEnv, admission.NestedEnvValue("repo-a", admission.ClassHeavy))
	probeCalls, scanCalls, leaseCalls := 0, 0, 0
	a.monitor = func() *admission.Monitor {
		return &admission.Monitor{GOOS: "darwin", SnapshotFunc: func(context.Context, *admission.Monitor) admission.PressureSnapshot {
			probeCalls++
			snap.MemoryLevel = admission.MemoryCritical
			return snap
		}}
	}
	a.lease = func(context.Context, *execprobe.Runner, string) (admission.Lease, error) {
		leaseCalls++
		return admission.Lease{}, nil
	}
	a.uncovered = func(context.Context, string, bool, []int, admission.UncoveredSettings) ([]string, error) {
		scanCalls++
		return nil, nil
	}
	release, err := a.acquire(context.Background(), Options{ProjectDir: t.TempDir()})
	if err != nil {
		t.Fatalf("nested heavy acquire: %v", err)
	}
	release()
	if probeCalls != 0 || scanCalls != 0 || leaseCalls != 0 {
		t.Fatalf("nested heavy path changed: probes=%d scans=%d lease-acquires=%d", probeCalls, scanCalls, leaseCalls)
	}
}

func TestParentIdentityAndAncestryMismatchesFailClosed(t *testing.T) {
	t.Run("self PID with exact process start", func(t *testing.T) {
		t.Setenv(admission.NestedEnv, admission.NestedEnvValue(admission.MaintenanceScope, admission.ClassMaintenance))
		runner := execprobe.NewProbeRunner()
		started, err := admission.ProcessStart(context.Background(), runner, os.Getpid())
		if err != nil {
			t.Fatalf("read self process start: %v", err)
		}
		store := admission.NewStore(t.TempDir(), runner)
		parent, _, err := store.Acquire(context.Background(), admission.MaintenanceScope, admission.ClassMaintenance, admission.Lease{
			Owner: "wrapped-admit@test", PID: os.Getpid(), PIDStart: started,
		})
		if err != nil || parent == nil {
			t.Fatalf("seed self lease: %v", err)
		}
		defer func() { _ = parent.Release() }()
		if !hasLiveParentLease(context.Background(), runner, store, admission.MaintenanceScope, admission.ClassMaintenance, os.Getpid()) {
			t.Fatal("rejected self lease with an exact live PID/start identity")
		}
	})

	for _, tc := range []struct {
		name  string
		pid   int
		start string
	}{
		{name: "wrong start", pid: os.Getpid(), start: "not-this-process-start"},
		{name: "wrong pid", pid: 2_000_000_000, start: "Mon Sep 28 01:00:00 2026"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(admission.NestedEnv, admission.NestedEnvValue(admission.MaintenanceScope, admission.ClassMaintenance))
			store := admission.NewStore(t.TempDir(), nil)
			parent, _, err := store.Acquire(context.Background(), admission.MaintenanceScope, admission.ClassMaintenance, admission.Lease{
				Owner: "unverified-parent@test", PID: tc.pid, PIDStart: tc.start,
			})
			if err != nil || parent == nil {
				t.Fatalf("seed mismatched parent: %v", err)
			}
			defer func() { _ = parent.Release() }()
			if hasLiveParentLease(context.Background(), execprobe.NewProbeRunner(), store, admission.MaintenanceScope, admission.ClassMaintenance, os.Getpid()) {
				t.Fatal("accepted a parent lease with a mismatched PID/start identity")
			}
		})
	}

	processes := map[int]watchdog.Process{
		101: {PID: 101, PPID: 202, Started: "child"},
		202: {PID: 202, PPID: 1, Started: "unrelated-parent"},
	}
	if processHasAncestor(101, 303, processes) {
		t.Fatal("accepted a PID that is absent from the process ancestry")
	}
	if !processHasAncestor(101, 202, processes) {
		t.Fatal("rejected a present ancestor PID")
	}
	processes[202] = watchdog.Process{PID: 202, PPID: 101, Started: "cycle"}
	if processHasAncestor(101, 303, processes) {
		t.Fatal("accepted an ancestry cycle")
	}
}

func TestMaintenanceContentionCanRetryAfterOwnerReleases(t *testing.T) {
	snap, none := healthySnapshot(), []string(nil)
	a, store := testAdapter(t, &snap, &none)
	parent, _, err := store.Acquire(context.Background(), admission.MaintenanceScope, admission.ClassMaintenance, admission.Lease{
		Owner: "busy-parent@test", PID: os.Getpid(), PIDStart: "parent-start",
	})
	if err != nil || parent == nil {
		t.Fatalf("seed contention lease: %v", err)
	}
	if _, err := a.acquire(context.Background(), Options{Purpose: "contending update", ScopeKey: "tooling"}); !deferred(err) || !strings.Contains(err.Error(), "another heavyweight job owns scope") || !strings.Contains(err.Error(), "busy-parent@test") {
		t.Fatalf("contention result = %v, want a maintenance-slot defer naming the owner", err)
	}
	if err := parent.Release(); err != nil {
		t.Fatal(err)
	}
	release, err := a.acquire(context.Background(), Options{Purpose: "retried update", ScopeKey: "tooling"})
	if err != nil {
		t.Fatalf("retry after owner release: %v", err)
	}
	release()
	got, _, err := store.Acquire(context.Background(), admission.MaintenanceScope, admission.ClassMaintenance, admission.Lease{Owner: "post-release-check", PID: os.Getpid(), PIDStart: "check"})
	if err != nil || got == nil {
		t.Fatalf("maintenance slot leaked after retry release: %v", err)
	}
	_ = got.Release()
}

func envWith(env []string, key, value string) []string {
	prefix := key + "="
	filtered := make([]string, 0, len(env)+1)
	for _, item := range env {
		if !strings.HasPrefix(item, prefix) {
			filtered = append(filtered, item)
		}
	}
	return append(filtered, prefix+value)
}

// Unbounded work under a verified parent defers on a fresh nonempty inventory
// and leaves the parent's lease alone.
func TestUnboundedParentReentryDefersOnFreshInventory(t *testing.T) {
	snap, none := healthySnapshot(), []string(nil)
	a, store := testAdapter(t, &snap, &none)
	t.Setenv(admission.NestedEnv, admission.NestedEnvValue(admission.MaintenanceScope, admission.ClassMaintenance))
	parent, _, err := store.Acquire(context.Background(), admission.MaintenanceScope, admission.ClassMaintenance, admission.Lease{
		Owner: "verified-parent@test", PID: os.Getpid(), PIDStart: "parent-start",
	})
	if err != nil || parent == nil {
		t.Fatalf("seed parent maintenance lease: %v", err)
	}
	defer func() { _ = parent.Release() }()
	a.parentLease = func(context.Context, *admission.Store, string, string, int) bool { return true }
	probeCalls, leaseCalls, scanCalls := 0, 0, 0
	a.monitor = func() *admission.Monitor {
		return &admission.Monitor{GOOS: "darwin", SnapshotFunc: func(context.Context, *admission.Monitor) admission.PressureSnapshot {
			probeCalls++
			return snap
		}}
	}
	a.lease = func(context.Context, *execprobe.Runner, string) (admission.Lease, error) {
		leaseCalls++
		return admission.Lease{}, errors.New("authenticated parent path must reuse its lease")
	}
	a.uncovered = func(_ context.Context, _ string, maintenance bool, leased []int, _ admission.UncoveredSettings) ([]string, error) {
		scanCalls++
		if !maintenance {
			t.Error("reentry inventory scan was not host-wide")
		}
		foundParent := false
		for _, pid := range leased {
			foundParent = foundParent || pid == os.Getpid()
		}
		if !foundParent {
			t.Errorf("inventory scan did not exclude the parent's leased PID: %v", leased)
		}
		return []string{"cargo(pid=900,parent=1,repo=)"}, nil
	}
	_, err = a.acquire(context.Background(), Options{Purpose: "nested unbounded update", ScopeKey: "tooling", Unbounded: true})
	if !deferred(err) || !strings.Contains(err.Error(), "uncovered heavyweight work: cargo(pid=900") {
		t.Fatalf("fresh inventory result = %v, want uncovered-work defer", err)
	}
	if probeCalls != 1 || scanCalls != 1 || leaseCalls != 0 {
		t.Fatalf("reentry counts: probes=%d scans=%d lease-acquires=%d, want 1, 1, and 0", probeCalls, scanCalls, leaseCalls)
	}
	leases, err := store.ListLeases()
	if err != nil || len(leases) != 1 || leases[0].Owner != "verified-parent@test" {
		t.Fatalf("inventory defer changed parent lease: leases=%+v err=%v", leases, err)
	}
}

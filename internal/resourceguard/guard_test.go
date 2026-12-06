package resourceguard

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/admission"
	"github.com/STAIxBWLB/dotfiles/internal/exec"
)

func healthySnapshot() admission.PressureSnapshot {
	return admission.PressureSnapshot{
		Platform: "darwin", MemoryLevel: admission.MemoryNormal, MemoryAvailable: true, MemoryFreePct: 50,
		ThermalAvailable: true, Load1: 1, NumCPU: 10, LoadAvailable: true,
		IdlePct: 90, IdleAvailable: true, WSScanOK: true,
	}
}

// testAdapter wires the adapter to a temp state root, a fixed snapshot, a
// fixed scope and an empty process table.
func testAdapter(t *testing.T, snap *admission.PressureSnapshot, uncovered *[]string) (*adapter, *admission.Store) {
	t.Helper()
	var none error
	return testAdapterScan(t, snap, uncovered, &none)
}

func testAdapterScan(t *testing.T, snap *admission.PressureSnapshot, uncovered *[]string, scanErr *error) (*adapter, *admission.Store) {
	t.Helper()
	t.Setenv(admission.NestedEnv, "")
	root := t.TempDir()
	a := &adapter{
		root: func() (string, error) { return root, nil },
		monitor: func() *admission.Monitor {
			return &admission.Monitor{GOOS: "darwin", SnapshotFunc: func(context.Context, *admission.Monitor) admission.PressureSnapshot { return *snap }}
		},
		uncovered: func(context.Context, string, bool, []int, admission.UncoveredSettings) ([]string, error) {
			return *uncovered, *scanErr
		},
		lease: func(_ context.Context, _ *exec.Runner, dir string) (admission.Lease, error) {
			return admission.Lease{Owner: "adapter@test", PID: os.Getpid(), PIDStart: "Mon Sep 28 01:00:00 2026", CWD: dir}, nil
		},
		resolve:   func(context.Context, *exec.Runner, string) (string, error) { return "repo-a", nil },
		heartbeat: time.Hour,
	}
	return a, admission.NewStore(root, nil)
}

func deferred(err error) bool {
	var d *DeferredError
	return errors.As(err, &d)
}

// dot admit (a direct store slot) and guarded tooling updates exclude
// each other for the same repository.
func TestAdapterAndDotAdmitShareRepositorySlot(t *testing.T) {
	snap, none := healthySnapshot(), []string(nil)
	a, store := testAdapter(t, &snap, &none)
	ctx := context.Background()

	held, _, err := store.Acquire(ctx, "repo-a", admission.ClassHeavy, admission.Lease{Owner: "admit@test", PID: 4242, PIDStart: "Mon Sep 28 00:00:00 2026"})
	if err != nil || held == nil {
		t.Fatalf("seeding the dot admit slot = %v, %v", held, err)
	}
	if r, err := a.acquire(ctx, Options{ProjectDir: t.TempDir()}); !deferred(err) || !strings.Contains(err.Error(), "admit@test") {
		if r != nil {
			r()
		}
		t.Fatalf("adapter admitted while dot admit held the slot: %v", err)
	}
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}

	release, err := a.acquire(ctx, Options{ProjectDir: t.TempDir(), Purpose: "manual heavyweight command"})
	if err != nil {
		t.Fatal(err)
	}
	got, holder, err := store.Acquire(ctx, "repo-a", admission.ClassHeavy, admission.Lease{Owner: "admit@test", PID: 4242, PIDStart: "x"})
	if err != nil || got != nil || holder == nil || holder.Session != "manual heavyweight command" {
		t.Fatalf("dot admit acquired while the adapter held the slot: slot=%v holder=%+v err=%v", got, holder, err)
	}
	release()
	release() // idempotent
	if got, _, err := store.Acquire(ctx, "repo-a", admission.ClassHeavy, admission.Lease{Owner: "admit@test", PID: 4242, PIDStart: "x"}); err != nil || got == nil {
		t.Fatalf("slot not released: %v, %v", got, err)
	} else {
		_ = got.Release()
	}
}

// AC2: the tooling scope is the host-wide maintenance slot `dot admit
// --class maintenance` takes.
func TestAdapterToolingUsesMaintenanceSlot(t *testing.T) {
	snap, none := healthySnapshot(), []string(nil)
	a, store := testAdapter(t, &snap, &none)
	ctx := context.Background()
	held, _, err := store.Acquire(ctx, admission.MaintenanceScope, admission.ClassMaintenance, admission.Lease{Owner: "brew@test", PID: 4242, PIDStart: "x"})
	if err != nil || held == nil {
		t.Fatalf("seeding the maintenance slot = %v, %v", held, err)
	}
	defer func() { _ = held.Release() }()
	if r, err := a.acquire(ctx, Options{ScopeKey: "tooling"}); !deferred(err) {
		if r != nil {
			r()
		}
		t.Fatalf("tooling update admitted during maintenance: %v", err)
	}
	if r, err := a.acquire(ctx, Options{ProjectDir: t.TempDir()}); err != nil {
		t.Fatalf("a repository slot was blocked by maintenance: %v", err)
	} else {
		r()
	}
	if _, err := a.acquire(ctx, Options{ScopeKey: "other"}); err == nil || deferred(err) {
		t.Fatalf("unknown scope key accepted: %v", err)
	}
}

// AC6 (adapter side): heavy work outside any slot defers.
func TestAdapterDefersOnUncoveredWork(t *testing.T) {
	snap, jobs := healthySnapshot(), []string{"make(pid=77,parent=1,repo=/a/.git)"}
	a, store := testAdapter(t, &snap, &jobs)
	if r, err := a.acquire(context.Background(), Options{ProjectDir: t.TempDir()}); !deferred(err) || !strings.Contains(err.Error(), "uncovered heavyweight work") {
		if r != nil {
			r()
		}
		t.Fatalf("uncovered work did not defer: %v", err)
	}
	// The defer released the slot it took for the scan.
	if got, _, err := store.Acquire(context.Background(), "repo-a", admission.ClassHeavy, admission.Lease{Owner: "admit@test", PID: 4242, PIDStart: "x"}); err != nil || got == nil {
		t.Fatalf("slot leaked after an uncovered-work defer: %v, %v", got, err)
	} else {
		_ = got.Release()
	}
}

// A busy slot defers with its owner even when the holder's own heavy work is
// on the process table: the scan runs only with the slot held.
func TestAdapterBusySlotReportsOwnerNotUncovered(t *testing.T) {
	snap, jobs := healthySnapshot(), []string{"cargo(pid=88,parent=4242,repo=/a/.git)"}
	a, store := testAdapter(t, &snap, &jobs)
	held, _, err := store.Acquire(context.Background(), "repo-a", admission.ClassHeavy, admission.Lease{Owner: "admit@test", PID: 4242, PIDStart: "x"})
	if err != nil || held == nil {
		t.Fatalf("seeding = %v, %v", held, err)
	}
	defer func() { _ = held.Release() }()
	_, err = a.acquire(context.Background(), Options{ProjectDir: t.TempDir()})
	if !deferred(err) || !strings.Contains(err.Error(), "admit@test") || strings.Contains(err.Error(), "uncovered") {
		t.Fatalf("defer = %v, want the slot owner and no uncovered-work reason", err)
	}
}

// The production wiring roots slots at the real user's state root.
func TestNativeUsesUserStateRoot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	got, err := native().root()
	want, werr := admission.UserStateRoot()
	if err != nil || werr != nil || got != want {
		t.Fatalf("native root = %q, %v; want %q, %v", got, err, want, werr)
	}
}

func TestAdapterDefersOnPressure(t *testing.T) {
	t.Setenv(admission.IgnoreEnv, "") // a shell with the bypass exported must not flip this
	snap, none := healthySnapshot(), []string(nil)
	snap.MemoryLevel = admission.MemoryCritical
	a, _ := testAdapter(t, &snap, &none)
	if r, err := a.acquire(context.Background(), Options{ProjectDir: t.TempDir()}); !deferred(err) || !strings.Contains(err.Error(), "memory pressure critical") {
		if r != nil {
			r()
		}
		t.Fatalf("memory pressure did not defer: %v", err)
	}
}

// AC4 (#412): DOT_ADMISSION_IGNORE=pressure lets a resourceguard caller step
// past the pressure deferral for one run, but never past a busy slot.
func TestAdapterIgnorePressurePassesPressureNotBusySlot(t *testing.T) {
	t.Setenv(admission.IgnoreEnv, "pressure")
	snap, none := healthySnapshot(), []string(nil)
	snap.MemoryLevel = admission.MemoryCritical
	a, store := testAdapter(t, &snap, &none)
	ctx := context.Background()

	release, err := a.acquire(ctx, Options{ProjectDir: t.TempDir()})
	if err != nil {
		t.Fatalf("ignored pressure did not admit: %v", err)
	}
	release()

	held, _, err := store.Acquire(ctx, "repo-a", admission.ClassHeavy, admission.Lease{Owner: "admit@test", PID: 4242, PIDStart: "x"})
	if err != nil || held == nil {
		t.Fatalf("seeding the slot = %v, %v", held, err)
	}
	defer func() { _ = held.Release() }()
	if r, err := a.acquire(ctx, Options{ProjectDir: t.TempDir()}); !deferred(err) || !strings.Contains(err.Error(), "admit@test") {
		if r != nil {
			r()
		}
		t.Fatalf("a pressure-only ignore bypassed slot exclusivity: %v", err)
	}
}

// #515: dot's own installs and updates take the maintenance slot whatever the
// host load: no pressure probe and no uncovered-work scan run for them.
func TestAdapterToolingIgnoresPressureAndUncoveredWork(t *testing.T) {
	t.Setenv(admission.IgnoreEnv, "") // a shell with the bypass exported must not flip this
	snap, jobs := healthySnapshot(), []string{"cargo(pid=88,parent=1,repo=/a/.git)"}
	a, store := testAdapter(t, &snap, &jobs)
	a.monitor = criticalMonitor(t)
	scans := 0
	a.uncovered = func(context.Context, string, bool, []int, admission.UncoveredSettings) ([]string, error) {
		scans++
		return jobs, nil
	}
	release, err := a.acquire(context.Background(), Options{Purpose: "dot update", ScopeKey: "tooling"})
	if err != nil {
		t.Fatalf("tooling acquire under pressure and uncovered work = %v, want admitted", err)
	}
	leases, err := store.ListLeases()
	if err != nil || len(leases) != 1 || leases[0].Scope != admission.MaintenanceScope || leases[0].Session != "dot update" {
		t.Fatalf("tooling acquire did not hold the maintenance slot: leases=%+v err=%v", leases, err)
	}
	// Its children may reuse the slot, but a nested dot admit must not skip the gate.
	if mark := os.Getenv(admission.NestedEnv); admission.NestedScope(mark, admission.MaintenanceScope, admission.ClassMaintenance) || !admission.NestedSlot(mark, admission.MaintenanceScope, admission.ClassMaintenance) {
		t.Fatalf("light acquire exported %q, want a slot-only marker", mark)
	}
	release()
	if scans != 0 {
		t.Fatalf("uncovered scans = %d, want none for maintenance work", scans)
	}
	if _, err := os.Stat(store.HistoryPath()); !os.IsNotExist(err) {
		t.Fatalf("maintenance acquire recorded pressure history: %v", err)
	}
}

// #515: CheckHost runs the gate and the host-wide scan, takes no slot, and
// admits a quiet host.
func TestCheckHostGatesAndScansWithoutASlot(t *testing.T) {
	t.Setenv(admission.IgnoreEnv, "") // a shell with the bypass exported must not flip this
	snap, jobs := healthySnapshot(), []string(nil)
	a, store := testAdapter(t, &snap, &jobs)
	var hostWide bool
	a.uncovered = func(_ context.Context, _ string, maintenance bool, _ []int, _ admission.UncoveredSettings) ([]string, error) {
		hostWide = maintenance
		return jobs, nil
	}
	if _, err := a.checkHost(context.Background()); err != nil || !hostWide {
		t.Fatalf("quiet host = %v (host-wide scan %v), want admitted after a host-wide scan", err, hostWide)
	}
	jobs = []string{"cargo(pid=88,parent=1,repo=/a/.git)"}
	if _, err := a.checkHost(context.Background()); !deferred(err) || !strings.Contains(err.Error(), "uncovered heavyweight work") {
		t.Fatalf("uncovered work = %v, want a deferral", err)
	}
	jobs = nil
	snap.MemoryLevel = admission.MemoryCritical
	if _, err := a.checkHost(context.Background()); !deferred(err) || !strings.Contains(err.Error(), "memory pressure critical") {
		t.Fatalf("critical pressure = %v, want a deferral", err)
	}
	if leases, err := store.ListLeases(); err != nil || len(leases) != 0 {
		t.Fatalf("CheckHost took a slot: leases=%+v err=%v", leases, err)
	}
}

// CheckHost does not admit on an override that ended while it scanned: the
// uncovered bypass it acted on is no longer in force.
func TestCheckHostOverrideEndingBeforeTheCommitDefers(t *testing.T) {
	t.Setenv(admission.IgnoreEnv, "")
	snap, jobs := healthySnapshot(), []string{"cargo(pid=88,parent=1,repo=/a/.git)"}
	a, store := testAdapter(t, &snap, &jobs)
	if err := store.SaveRelaxOverride(admission.RelaxOverride{
		SetAt:     time.Now(),
		ExpiresAt: time.Now().Add(time.Minute),
		Ignore:    []string{"uncovered"},
	}); err != nil {
		t.Fatalf("seeding the override: %v", err)
	}
	a.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if _, err := a.checkHost(context.Background()); !deferred(err) || !strings.Contains(err.Error(), "ended during admission") {
		t.Fatalf("err = %v, want the defer because the override ended before the commit", err)
	}
	a.now = nil
	commit, err := a.checkHost(context.Background())
	if err != nil {
		t.Fatalf("check with the override still live = %v", err)
	}
	// The override ends after the check but before the step: commit defers.
	a.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if err := commit(); !deferred(err) || !strings.Contains(err.Error(), "ended during admission") {
		t.Fatalf("commit = %v, want the defer because the override ended before the step", err)
	}
}

// An override that changes nothing CheckHost acts on (slots, or a removed
// prebuilt.* key, which is skipped) ending before the step does not defer it.
func TestCheckHostIgnoresSlotOnlyOverride(t *testing.T) {
	t.Setenv(admission.IgnoreEnv, "")
	snap, jobs := healthySnapshot(), []string(nil)
	a, store := testAdapter(t, &snap, &jobs)
	if err := store.SaveRelaxOverride(admission.RelaxOverride{
		SetAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute),
		Ignore: []string{"slot"}, Set: map[string]string{admission.KeyMaintenanceSlots: "2", "prebuilt.safety_window": "10m"},
	}); err != nil {
		t.Fatalf("seeding the override: %v", err)
	}
	commit, err := a.checkHost(context.Background())
	if err != nil {
		t.Fatalf("check = %v", err)
	}
	a.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if err := commit(); err != nil {
		t.Fatalf("commit = %v, want admitted: the ended override set nothing the check uses", err)
	}
}

// #515: a light acquisition acts on the slot settings alone, so an override
// that only bypassed pressure ending mid-acquire does not defer it, while one
// that set the slot capacity it used still does.
func TestLightAcquireRechecksOnlySlotOverrides(t *testing.T) {
	t.Setenv(admission.IgnoreEnv, "")
	for _, tc := range []struct {
		name      string
		override  admission.RelaxOverride
		wantDefer bool
	}{
		{"pressure only", admission.RelaxOverride{Ignore: []string{"pressure"}}, false},
		{"slot bypass", admission.RelaxOverride{Ignore: []string{"slot"}}, true},
		{"slot capacity", admission.RelaxOverride{Set: map[string]string{admission.KeyMaintenanceSlots: "2"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap, none := healthySnapshot(), []string(nil)
			a, store := testAdapter(t, &snap, &none)
			tc.override.SetAt, tc.override.ExpiresAt = time.Now(), time.Now().Add(time.Minute)
			if err := store.SaveRelaxOverride(tc.override); err != nil {
				t.Fatalf("seeding the override: %v", err)
			}
			a.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
			release, err := a.acquire(context.Background(), Options{Purpose: "dot rollback", ScopeKey: "tooling"})
			if tc.wantDefer {
				if !deferred(err) || !strings.Contains(err.Error(), "ended during admission") {
					t.Fatalf("err = %v, want the defer because the slot override ended", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v, want admitted: the ended override did not set the slot", err)
			}
			release()
		})
	}
}

// AC4 (#412): DOT_ADMISSION_IGNORE=slot admits a second job in a busy repo, in
// an overflow slot that status lists, never without a lease.
func TestAdapterIgnoreSlotTakesOverflowLease(t *testing.T) {
	snap, none := healthySnapshot(), []string(nil)
	a, store := testAdapter(t, &snap, &none)
	ctx := context.Background()
	// The slot is seeded directly: two acquires through the adapter in one
	// process look like a nested child and skip the slot by design.
	seedSlot(t, store, "repo-a")

	if r, err := a.acquire(ctx, Options{ProjectDir: t.TempDir()}); !deferred(err) || !strings.Contains(err.Error(), "another heavyweight job") {
		if r != nil {
			r()
		}
		t.Fatalf("err = %v, want the busy-slot defer without the bypass", err)
	}

	t.Setenv(admission.IgnoreEnv, "slot")
	second, err := a.acquire(ctx, Options{ProjectDir: t.TempDir()})
	if err != nil {
		t.Fatalf("overflow acquire = %v", err)
	}
	defer second()
	indexes := map[int]bool{}
	for _, lease := range repoLeases(t, store) {
		indexes[lease.Index] = true
	}
	if !indexes[0] || !indexes[1] {
		t.Fatalf("held indexes = %v, want 0 and the overflow slot 1", indexes)
	}
}

// seedSlot holds index 0 of (scope, heavy) for the whole test.
func seedSlot(t *testing.T, store *admission.Store, scope string) {
	t.Helper()
	slot, _, err := store.Acquire(context.Background(), scope, admission.ClassHeavy, admission.Lease{
		Owner: "holder@test", PID: 4242, PIDStart: "Mon Sep 28 00:00:00 2026",
	})
	if err != nil || slot == nil {
		t.Fatalf("seeding the slot = %v, %v", slot, err)
	}
	t.Cleanup(func() { _ = slot.Release() })
}

func repoLeases(t *testing.T, store *admission.Store) []admission.Lease {
	t.Helper()
	leases, err := store.ListLeases()
	if err != nil {
		t.Fatal(err)
	}
	var out []admission.Lease
	for _, lease := range leases {
		if lease.Scope == "repo-a" {
			out = append(out, lease)
		}
	}
	return out
}

// AC4 (#412): DOT_ADMISSION_IGNORE=uncovered passes an uncovered-work deferral.
func TestAdapterIgnoreUncoveredPassesScan(t *testing.T) {
	t.Setenv(admission.IgnoreEnv, "uncovered")
	snap := healthySnapshot()
	jobs := []string{"make(pid=4242,parent=1,repo=repo-a)"}
	a, _ := testAdapter(t, &snap, &jobs)
	release, err := a.acquire(context.Background(), Options{ProjectDir: t.TempDir()})
	if err != nil {
		t.Fatalf("ignored uncovered did not admit: %v", err)
	}
	release()
}

// The gate, the slot take and the scan each act on the policy resolved at the
// top, so an override that ends between them must not admit the job. The commit
// point catches it whatever step it landed in: an empty scan here, because the
// defect this replaced needed found jobs, and a raised capacity, because the slot
// take read it before the gate.
func TestAdapterOverrideEndingBeforeTheCommitDefers(t *testing.T) {
	snap, none := healthySnapshot(), []string(nil)
	a, store := testAdapter(t, &snap, &none)
	if err := store.SaveRelaxOverride(admission.RelaxOverride{
		SetAt:     time.Now(),
		ExpiresAt: time.Now().Add(time.Minute),
		Set:       map[string]string{"slots.heavy_per_repo": "2"},
	}); err != nil {
		t.Fatalf("seeding the override: %v", err)
	}
	// The acquire outlasts the override: the gate and the slot take saw it live, and
	// the clock read at the commit point is past its expiry.
	a.now = func() time.Time { return time.Now().Add(2 * time.Minute) }

	ctx := context.Background()
	release, err := a.acquire(ctx, Options{ProjectDir: t.TempDir()})
	if !deferred(err) || !strings.Contains(err.Error(), "ended during admission") {
		if release != nil {
			release()
		}
		t.Fatalf("err = %v, want the defer because the override ended before the commit", err)
	}
	if leases, _ := store.ListLeases(); len(leases) != 0 {
		t.Errorf("leases = %d after the defer, want the slot released", len(leases))
	}

	// Non-vacuity arm: with the clock inside the override's life the same acquire
	// succeeds, under the capacity the override raised.
	a.now = nil
	release, err = a.acquire(ctx, Options{ProjectDir: t.TempDir()})
	if err != nil {
		t.Fatalf("acquire with the override still live = %v", err)
	}
	release()
}

// An ended override also frees an unbounded nested maintenance reuse that found nothing,
// because the parent lease and the scan were both judged on the same policy the
// commit point re-reads.
func TestAdapterNestedReuseOverrideEndingBeforeTheCommitDefers(t *testing.T) {
	snap, none := healthySnapshot(), []string(nil)
	a, store := testAdapter(t, &snap, &none)
	a.parentLease = func(context.Context, *admission.Store, string, string, int) bool { return true }
	t.Setenv(admission.NestedEnv, admission.NestedEnvValue(admission.MaintenanceScope, admission.ClassMaintenance))
	if err := store.SaveRelaxOverride(admission.RelaxOverride{
		SetAt:     time.Now(),
		ExpiresAt: time.Now().Add(time.Minute),
		Ignore:    []string{"uncovered"},
	}); err != nil {
		t.Fatalf("seeding the override: %v", err)
	}
	a.now = func() time.Time { return time.Now().Add(2 * time.Minute) }

	release, err := a.acquire(context.Background(), Options{ScopeKey: "tooling", ProjectDir: t.TempDir(), Unbounded: true})
	if !deferred(err) || !strings.Contains(err.Error(), "ended during admission") {
		if release != nil {
			release()
		}
		t.Fatalf("err = %v, want the defer because the override ended before the reuse", err)
	}
}

// AC2 (#412): the config's slot capacity admits a second concurrent job without
// any bypass, and the scan settings reach the seam.
func TestAdapterConfigCapacityAndScanSettings(t *testing.T) {
	snap, none := healthySnapshot(), []string(nil)
	a, store := testAdapter(t, &snap, &none)
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	body := "admission:\n  slots:\n    heavy_per_repo: 2\n  uncovered:\n    cpu_percent: 50\n    ignore_names: [node]\n"
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	a.configPath = func() string { return cfg }
	var got admission.UncoveredSettings
	a.uncovered = func(_ context.Context, _ string, _ bool, _ []int, settings admission.UncoveredSettings) ([]string, error) {
		got = settings
		return nil, nil
	}
	ctx := context.Background()
	seedSlot(t, store, "repo-a")
	second, err := a.acquire(ctx, Options{ProjectDir: t.TempDir()})
	if err != nil {
		t.Fatalf("second acquire under heavy_per_repo: 2 = %v", err)
	}
	defer second()
	if !got.Enabled || got.CPUPercent != 50 || len(got.IgnoreNames) != 1 || got.IgnoreNames[0] != "node" {
		t.Errorf("scan settings = %+v, want the configured values", got)
	}
	if leases, _ := store.ListLeases(); len(leases) != 2 {
		t.Errorf("leases = %d, want 2 under heavy_per_repo: 2", len(leases))
	}
}

// F3 (#412): a maintenance scope can hold more than one lease (a configured
// capacity above one, or an overflow slot a bypass took), and the nested child
// must find the lease its process tree descends from instead of deferring
// against a scope that looks ambiguous.
func TestAdapterNestedMaintenanceParentAmongSeveralLeases(t *testing.T) {
	snap, none := healthySnapshot(), []string(nil)
	a, store := testAdapter(t, &snap, &none)
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte("admission:\n  slots:\n    maintenance: 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.configPath = func() string { return cfg }
	runner := exec.NewProbeRunner()
	a.parentLease = func(ctx context.Context, got *admission.Store, scope, class string, childPID int) bool {
		return hasLiveParentLease(ctx, runner, got, scope, class, childPID)
	}
	ctx := context.Background()
	t.Setenv(admission.NestedEnv, admission.NestedEnvValue(admission.MaintenanceScope, admission.ClassMaintenance))

	started, err := admission.ProcessStart(ctx, runner, os.Getpid())
	if err != nil {
		t.Fatalf("read self process start: %v", err)
	}
	// A peer holds index 0, so the parent's own lease sits at index 1.
	peer, _, err := store.AcquireWithOptions(ctx, admission.MaintenanceScope, admission.ClassMaintenance, admission.Lease{
		Owner: "peer@test", PID: os.Getpid(), PIDStart: "not-this-process-start",
	}, admission.AcquireOptions{Capacity: 2})
	if err != nil || peer == nil {
		t.Fatalf("seeding the peer lease = %v, %v", peer, err)
	}
	defer func() { _ = peer.Release() }()
	parent, _, err := store.AcquireWithOptions(ctx, admission.MaintenanceScope, admission.ClassMaintenance, admission.Lease{
		Owner: "wrapped-admit@test", PID: os.Getpid(), PIDStart: started,
	}, admission.AcquireOptions{Capacity: 2})
	if err != nil || parent == nil {
		t.Fatalf("seeding the parent lease = %v, %v", parent, err)
	}
	defer func() { _ = parent.Release() }()
	if got := parent.Lease().Index; got != 1 {
		t.Fatalf("parent lease index = %d, want 1", got)
	}

	release, err := a.acquire(ctx, Options{Purpose: "nested verified update", ScopeKey: "tooling"})
	if err != nil {
		t.Fatalf("nested maintenance acquire = %v, want the parent's lease reused", err)
	}
	release()
	leases, err := store.ListLeases()
	if err != nil {
		t.Fatal(err)
	}
	if len(leases) != 2 {
		t.Fatalf("leases = %d, want the two seeded leases and no new one", len(leases))
	}
}

// An invalid admission block fails the acquire loudly instead of silently
// falling back to the defaults.
func TestAdapterRejectsInvalidThresholdConfig(t *testing.T) {
	snap, none := healthySnapshot(), []string(nil)
	a, _ := testAdapter(t, &snap, &none)
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte("admission:\n  thresholds:\n    recover_sustain: -1m\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.configPath = func() string { return cfg }
	if r, err := a.acquire(context.Background(), Options{ProjectDir: t.TempDir()}); err == nil || deferred(err) {
		if r != nil {
			r()
		}
		t.Fatalf("invalid config err = %v, want a hard error", err)
	} else if !strings.Contains(err.Error(), "admission.thresholds.recover_sustain") {
		t.Fatalf("err = %v, want the key named", err)
	}
}

// A job's children see the nested marker, so a nested acquire runs inside
// the held slot; release restores the environment.
func TestAdapterNestedMarker(t *testing.T) {
	snap, none := healthySnapshot(), []string(nil)
	a, _ := testAdapter(t, &snap, &none)
	ctx := context.Background()
	release, err := a.acquire(ctx, Options{ProjectDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := os.Getenv(admission.NestedEnv), admission.NestedEnvValue("repo-a", admission.ClassHeavy); got != want {
		t.Fatalf("nested marker = %q, want %q", got, want)
	}
	inner, err := a.acquire(ctx, Options{ProjectDir: t.TempDir()})
	if err != nil {
		t.Fatalf("nested acquire deadlocked on its own slot: %v", err)
	}
	inner()
	release()
	if got := os.Getenv(admission.NestedEnv); got != "" {
		t.Fatalf("nested marker not restored: %q", got)
	}
}

func TestWaitAcquireStopsAtDeadline(t *testing.T) {
	snap, jobs := healthySnapshot(), []string{"cargo(pid=9,parent=1,repo=)"}
	a, _ := testAdapter(t, &snap, &jobs)
	start := time.Now()
	_, err := a.waitAcquire(context.Background(), Options{ProjectDir: t.TempDir()}, 50*time.Millisecond)
	if !deferred(err) || !strings.Contains(err.Error(), "wait ended") || time.Since(start) > 5*time.Second {
		t.Fatalf("wait = %v after %v", err, time.Since(start))
	}
}

// A failed scan defers with its cause and frees the slot it took.
func TestAdapterDefersOnScanError(t *testing.T) {
	snap, none, scanErr := healthySnapshot(), []string(nil), errors.New("ps timed out")
	a, store := testAdapterScan(t, &snap, &none, &scanErr)
	if _, err := a.acquire(context.Background(), Options{ProjectDir: t.TempDir()}); !deferred(err) || !strings.Contains(err.Error(), "heavy-work inventory unavailable: ps timed out") {
		t.Fatalf("scan error = %v, want a deferral naming it", err)
	}
	if got, _, err := store.Acquire(context.Background(), "repo-a", admission.ClassHeavy, admission.Lease{Owner: "x", PID: 4242, PIDStart: "x"}); err != nil || got == nil {
		t.Fatalf("slot leaked after a scan-error defer: %v, %v", got, err)
	} else {
		_ = got.Release()
	}
}

// A wait that ends while the gate runs is a deferral, not an error from the
// identity probe that follows.
func TestAdapterWaitEndingDuringGateDefers(t *testing.T) {
	snap, none := healthySnapshot(), []string(nil)
	a, _ := testAdapter(t, &snap, &none)
	ctx, cancel := context.WithCancel(context.Background())
	a.monitor = func() *admission.Monitor {
		return &admission.Monitor{GOOS: "darwin", SnapshotFunc: func(context.Context, *admission.Monitor) admission.PressureSnapshot {
			cancel() // the caller's wait ends mid-gate
			return snap
		}}
	}
	a.lease = func(ctx context.Context, _ *exec.Runner, _ string) (admission.Lease, error) {
		if ctx.Err() != nil {
			return admission.Lease{}, errors.New("cannot verify this process's start time")
		}
		return admission.Lease{Owner: "adapter@test", PID: os.Getpid(), PIDStart: "x"}, nil
	}
	if _, err := a.acquire(ctx, Options{ProjectDir: t.TempDir()}); !deferred(err) || !strings.Contains(err.Error(), "outlived the wait") {
		t.Fatalf("mid-gate wait end = %v, want a deferral", err)
	}
}

// Pressure found by a gate that outlives the wait stays the reason given.
func TestAdapterWaitEndKeepsPressureReason(t *testing.T) {
	t.Setenv(admission.IgnoreEnv, "") // a shell with the bypass exported must not flip this
	snap, none := healthySnapshot(), []string(nil)
	snap.MemoryLevel = admission.MemoryCritical
	a, _ := testAdapter(t, &snap, &none)
	ctx, cancel := context.WithCancel(context.Background())
	a.monitor = func() *admission.Monitor {
		return &admission.Monitor{GOOS: "darwin", SnapshotFunc: func(context.Context, *admission.Monitor) admission.PressureSnapshot {
			cancel()
			return snap
		}}
	}
	if _, err := a.acquire(ctx, Options{ProjectDir: t.TempDir()}); !deferred(err) || !strings.Contains(err.Error(), "memory pressure critical") {
		t.Fatalf("mid-gate wait end under pressure = %v, want the pressure reason", err)
	}
}

// The adapter hands the live leases' PIDs to the scan.
func TestAdapterPassesLeasesToScan(t *testing.T) {
	snap, none := healthySnapshot(), []string(nil)
	a, store := testAdapter(t, &snap, &none)
	held, _, err := store.Acquire(context.Background(), admission.MaintenanceScope, admission.ClassMaintenance, admission.Lease{Owner: "tooling@mac", PID: 4242, PIDStart: "x"})
	if err != nil || held == nil {
		t.Fatalf("seeding = %v, %v", held, err)
	}
	defer func() { _ = held.Release() }()
	var got []int
	a.uncovered = func(_ context.Context, _ string, _ bool, leased []int, _ admission.UncoveredSettings) ([]string, error) {
		got = leased
		return nil, nil
	}
	release, err := a.acquire(context.Background(), Options{ProjectDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	release()
	found := false
	for _, pid := range got {
		found = found || pid == 4242
	}
	if !found {
		t.Fatalf("scan got leased PIDs %v, want 4242", got)
	}
}

// A running peer sync holds a background lease (#267): `dot admit status`
// lists it with its start time, its PID counts as a leased owner for the
// uncovered-work scan, and the release removes the lease.
func TestHoldBackgroundSyncHoldsANamedLease(t *testing.T) {
	snap, none := healthySnapshot(), []string(nil)
	a, store := testAdapter(t, &snap, &none)

	release := a.holdBackground(context.Background(), "peer sync")
	leases, err := store.ListLeases()
	if err != nil || len(leases) != 1 {
		t.Fatalf("leases = %v, %v; want the peer sync lease", leases, err)
	}
	if l := leases[0]; l.Scope != "peer sync" || l.Class != admission.ClassBackground || l.PID != os.Getpid() || l.AcquiredAt.IsZero() {
		t.Fatalf("lease = %+v", l)
	}
	if pids := admission.LeasedPIDs(store); len(pids) != 1 || pids[0] != os.Getpid() {
		t.Fatalf("leased PIDs = %v; the sync's process tree must count as owned", pids)
	}
	release()
	release() // idempotent
	if leases, _ := store.ListLeases(); len(leases) != 0 {
		t.Fatalf("lease left after release: %v", leases)
	}
}

// A failure to record the lease never stops the sync.
func TestHoldBackgroundSyncFailsOpen(t *testing.T) {
	snap, none := healthySnapshot(), []string(nil)
	a, _ := testAdapter(t, &snap, &none)
	a.lease = func(context.Context, *exec.Runner, string) (admission.Lease, error) {
		return admission.Lease{}, errors.New("ps unavailable")
	}
	a.holdBackground(context.Background(), "peer sync")()
}

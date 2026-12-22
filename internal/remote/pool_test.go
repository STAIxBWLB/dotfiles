package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/admission"
	"github.com/STAIxBWLB/dotfiles/internal/config"
)

func testPool() config.UserRemotePool {
	return config.UserRemotePool{Hosts: []string{"alpha", "beta"}, MinAvailableMemoryMiB: 8, MinWorkspaceFreeMiB: 16, MinRuntimeFreeMiB: 32}
}

func TestPoolRoutingAndConfig(t *testing.T) {
	for _, tc := range []struct {
		name, def, explicit, project string
		want                         []string
		fixed                        string
	}{
		{name: "no pool", def: "alpha", fixed: "alpha"},
		{name: "pool without default", want: []string{"alpha", "beta"}},
		{name: "reference default in pool", def: "beta", want: []string{"beta", "alpha"}},
		{name: "fixed default outside pool", def: "fixed", fixed: "fixed"},
		{name: "explicit outranks project", def: "alpha", explicit: "beta", project: "fixed", fixed: "beta"},
		{name: "project pin", def: "alpha", project: "beta", fixed: "beta"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			checkout := filepath.Join(root, "repo")
			state := config.UserRemoteState{
				Default: tc.def, Hosts: map[string]config.UserRemoteHost{"alpha": validHost(), "beta": validHost(), "fixed": validHost()},
			}
			if tc.name != "no pool" {
				pool := testPool()
				state.Pool = &pool
			}
			if tc.project != "" {
				state.Projects = map[string]config.UserRemoteProject{checkout: {Host: tc.project}}
			}
			cfg, err := Load(state, root)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, host := range cfg.PoolHosts(tc.explicit, checkout) {
				got = append(got, host.Name)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("pool candidates = %v, want %v", got, tc.want)
			}
			if tc.fixed != "" {
				h, err := cfg.HostFor(tc.explicit, checkout)
				if err != nil || h.Name != tc.fixed {
					t.Fatalf("fixed selection = %q, %v; want %q", h.Name, err, tc.fixed)
				}
			}
		})
	}
	for _, tc := range []struct {
		name   string
		change func(*config.UserRemoteState)
	}{
		{"unknown", func(s *config.UserRemoteState) { s.Pool.Hosts[1] = "missing" }},
		{"duplicate", func(s *config.UserRemoteState) { s.Pool.Hosts[1] = "alpha" }},
		{"zero floor", func(s *config.UserRemoteState) { s.Pool.MinRuntimeFreeMiB = 0 }},
		{"incompatible config", func(s *config.UserRemoteState) {
			host := s.Hosts["beta"]
			host.Env = map[string]string{"PASSWORD": "fixture-private"}
			s.Hosts["beta"] = host
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := testPool()
			state := config.UserRemoteState{Pool: &pool, Hosts: map[string]config.UserRemoteHost{"alpha": validHost(), "beta": validHost()}}
			tc.change(&state)
			if _, err := Load(state, t.TempDir()); err == nil || !strings.Contains(err.Error(), "remote.pool") || strings.Contains(err.Error(), "fixture-private") {
				t.Fatalf("invalid pool error = %v", err)
			}
		})
	}
}

func TestPoolRejectsIndependentDockerfileBuilds(t *testing.T) {
	home := t.TempDir()
	dockerfile := filepath.Join(home, "Dockerfile")
	write(t, dockerfile, "FROM scratch\nUSER build\n")
	host := config.UserRemoteHost{Image: config.UserRemoteImage{Dockerfile: dockerfile}}
	pool := testPool()
	state := config.UserRemoteState{
		Default: "alpha", Hosts: map[string]config.UserRemoteHost{"alpha": host, "beta": host}, Pool: &pool,
	}
	if _, err := Load(state, home); err == nil || !strings.Contains(err.Error(), "image.ref") {
		t.Fatalf("Dockerfile pool error = %v, want guidance to use a prebuilt ref", err)
	}
	state.Hosts["beta"], state.Hosts["gamma"] = validHost(), validHost()
	state.Pool.Hosts = []string{"beta", "gamma"}
	cfg, err := Load(state, home)
	if err != nil {
		t.Fatal(err)
	}
	if fixed, err := cfg.HostFor("", home); err != nil || fixed.Dockerfile != dockerfile {
		t.Fatalf("fixed host Dockerfile = %q, %v", fixed.Dockerfile, err)
	}
	if candidates := cfg.PoolHosts("", home); len(candidates) != 0 {
		t.Fatalf("fixed Dockerfile default activated the pool: %+v", candidates)
	}
}

func poolMetrics(running int, warm bool) string {
	return fmt.Sprintf("load\t0.50 0 0\t4\nmemory\t65536\nworkspace\t65536\nruntime\t65536\nrunning\t%d\nimage\tsha256:%s linux/amd64 dev\nwarm\t%s\n",
		running, strings.Repeat("a", 64), map[bool]string{false: "no", true: "yes"}[warm])
}

func TestPoolCandidateExclusionsAndRanking(t *testing.T) {
	h := testHost()
	h.MaxLoadRatio = 0.5
	pool := testPool()
	good := poolMetrics(0, false)
	var reference poolProbe
	reference.parse(good)
	for _, tc := range []struct {
		name, from, to, state, reason string
		live                          int
	}{
		{name: "ready", state: "eligible"},
		{name: "full from leases", state: "busy", reason: "slots", live: 3},
		{name: "full from runtime", from: "running\t0", to: "running\t3", state: "busy", reason: "slots"},
		{name: "missing memory", from: "memory\t65536", to: "", state: "unavailable", reason: "telemetry"},
		{name: "low memory", from: "memory\t65536", to: "memory\t0", state: "busy", reason: "memory"},
		{name: "low workspace disk", from: "workspace\t65536", to: "workspace\t0", state: "busy", reason: "workspace"},
		{name: "low runtime disk", from: "runtime\t65536", to: "runtime\t0", state: "busy", reason: "runtime"},
		{name: "load", from: "0.50", to: "5.00", state: "busy", reason: "load1"},
		{name: "invalid load", from: "0.50", to: "NaN", state: "unavailable", reason: "telemetry"},
		{name: "image mismatch", from: strings.Repeat("a", 64), to: strings.Repeat("b", 64), state: "ineligible", reason: "image content"},
		{name: "platform mismatch", from: "amd64", to: "arm64", state: "ineligible", reason: "platform"},
		{name: "root image", from: "/amd64 dev", to: "/amd64 0", state: "ineligible", reason: "unprivileged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probe poolProbe
			probe.LiveSlots = tc.live
			probe.parse(strings.Replace(good, tc.from, tc.to, 1))
			probe.assess(h, pool, reference.image)
			if probe.State != tc.state || !strings.Contains(probe.Reason, tc.reason) {
				t.Fatalf("state = %s (%s), want %s (%s)", probe.State, probe.Reason, tc.state, tc.reason)
			}
		})
	}
	makeCandidate := func(name string, slots int, warm bool) poolCandidate {
		p := poolProbe{PoolHostStatus: PoolHostStatus{Host: name, MaxRuns: h.MaxRuns, LiveSlots: slots}}
		p.parse(poolMetrics(0, warm))
		p.assess(h, pool, reference.image)
		return poolCandidate{h, p}
	}
	candidates := []poolCandidate{makeCandidate("beta", 0, false), makeCandidate("alpha", 0, false), makeCandidate("warm", 1, true)}
	if got := poolRank(candidates, false)[0].Host; got != "warm" {
		t.Errorf("run chose %q, want warm mirror", got)
	}
	if got := poolRank(candidates, true)[0].Host; got != "alpha" {
		t.Errorf("verify chose %q, want lexical tie among hosts with most spare capacity", got)
	}
}

func configureFixturePool(f *runFixture) []Host {
	alpha, beta := f.host, f.host
	alpha.Name, alpha.SSH, alpha.MaxRuns = "alpha", "alpha", 1
	beta.Name, beta.SSH, beta.MaxRuns = "beta", "beta", 1
	pool := testPool()
	f.cfg.Default, f.cfg.Pool = alpha.Name, &pool
	f.cfg.Hosts = map[string]Host{alpha.Name: alpha, beta.Name: beta}
	return []Host{alpha, beta}
}

func fixturePoolProbes(d Deps, metrics func(context.Context, string) string) Deps {
	exec := d.Exec
	d.Exec = func(ctx context.Context, argv []string, in io.Reader, out, stderr io.Writer) (int, syscall.Signal, error) {
		if argv[0] == "ssh" && strings.HasPrefix(argv[len(argv)-1], "# dot-remote pool probe") {
			_, _ = io.WriteString(out, metrics(ctx, argv[3]))
			return 0, 0, ctx.Err()
		}
		return exec(ctx, argv, in, out, stderr)
	}
	return d
}

func TestPoolStatusObservesStaleLease(t *testing.T) {
	f := newRunFixture(t)
	hosts := configureFixturePool(f)
	now := time.Now().Add(-time.Hour)
	f.store.Now = func() time.Time { return now }
	identity := selfLease(t, f.checkout)
	identity.PIDStart = "a previous process incarnation"
	stale, err := AcquireHost(t.Context(), f.store, identity, hosts[0], 0, false)
	if err != nil {
		t.Fatal(err)
	}
	defer stale.Release()
	now = time.Now()
	d := fixturePoolProbes(f.deps(), func(context.Context, string) string { return poolMetrics(0, false) })
	status, err := d.Status(t.Context(), f.cfg, hosts[0])
	if err != nil || len(status.Pool) != 2 || len(status.Active) != 1 {
		t.Fatalf("status = %+v, %v", status, err)
	}
	if probe := status.Pool[0]; probe.StaleSlots != 1 || probe.LiveSlots != 0 || probe.State != "eligible" || !status.Active[0].Stale {
		t.Fatalf("stale lease was counted as live: %+v, %+v", probe, status.Active)
	}
	if len(f.leases()) != 1 {
		t.Fatal("read-only status removed the stale lease")
	}
}

func TestPoolUnavailableReferenceDefers(t *testing.T) {
	f := newRunFixture(t)
	configureFixturePool(f)
	d := fixturePoolProbes(f.deps(), func(_ context.Context, host string) string {
		if host == "alpha" {
			return ""
		}
		return poolMetrics(0, false)
	})
	for _, dry := range []bool{true, false} {
		var deferred *Deferred
		err := d.Run(t.Context(), f.cfg, RunOptions{Path: f.checkout, DryRun: dry, Command: []string{"fixture-command"}})
		if !errors.As(err, &deferred) || !strings.Contains(deferred.Outcome.Reason, "reference host image identity unavailable") {
			t.Errorf("reference unavailable with dry-run=%t: %v, want retryable deferral", dry, err)
		}
		if len(f.exec.calls) != 0 || len(f.leases()) != 0 {
			t.Fatalf("reference unavailable touched remote state or leaked leases: %v, %+v", f.exec.calls, f.leases())
		}
	}
}

func TestPoolAdmissionRaces(t *testing.T) {
	for _, samePath := range []bool{true, false} {
		t.Run(fmt.Sprintf("same-path-%t", samePath), func(t *testing.T) {
			f := newRunFixture(t)
			hosts := configureFixturePool(f)
			d := fixturePoolProbes(f.deps(), func(_ context.Context, host string) string {
				if !samePath && host == "beta" {
					return poolMetrics(1, false)
				}
				return poolMetrics(0, false)
			})
			type result struct {
				leases *Leases
				err    error
			}
			results := make(chan result, 2)
			start := make(chan struct{})
			paths := []string{f.checkout, f.checkout}
			if !samePath {
				paths[1] = filepath.Join(f.root, "other")
			}
			for _, checkout := range paths {
				go func() {
					<-start
					_, leases, err := d.admitPool(t.Context(), f.cfg, hosts, checkout, filepath.Base(checkout), false, admitOptions{})
					results <- result{leases, err}
				}()
			}
			close(start)
			owners := 0
			for range paths {
				result := <-results
				if result.err == nil {
					owners++
					defer result.leases.Release()
				} else {
					var deferred *Deferred
					if !errors.As(result.err, &deferred) {
						t.Errorf("loser error = %v, want exit-75 deferral", result.err)
					}
				}
			}
			if owners != 1 || len(f.leases()) != 2 {
				t.Fatalf("pool owners = %d, leases = %+v", owners, f.leases())
			}
		})
	}
}

func TestPoolWaitBoundAndCancellation(t *testing.T) {
	f := newRunFixture(t)
	hosts := configureFixturePool(f)
	d := fixturePoolProbes(f.deps(), func(context.Context, string) string { return poolMetrics(1, false) })
	start := time.Now()
	_, _, err := d.admitPool(t.Context(), f.cfg, hosts, f.checkout, "repo", false, admitOptions{Wait: 150 * time.Millisecond})
	var deferred *Deferred
	if !errors.As(err, &deferred) || time.Since(start) > 2*time.Second || len(f.leases()) != 0 {
		t.Fatalf("saturated pool err = %v after %s, leases = %+v", err, time.Since(start), f.leases())
	}
	d = fixturePoolProbes(f.deps(), func(context.Context, string) string { return poolMetrics(0, false) })
	if _, _, err := d.admitPool(t.Context(), f.cfg, hosts, f.checkout, "repo", false, admitOptions{Ignore: admission.IgnoreSet{Slot: true}}); err == nil || len(f.leases()) != 0 {
		t.Fatalf("pool allowed a slot bypass: %v, %+v", err, f.leases())
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var mu sync.Mutex
	alphaCalls := 0
	d = fixturePoolProbes(f.deps(), func(ctx context.Context, host string) string {
		if host == "alpha" {
			mu.Lock()
			alphaCalls++
			call := alphaCalls
			mu.Unlock()
			if call == 2 {
				cancel()
				<-ctx.Done()
			}
		}
		return poolMetrics(0, false)
	})
	_, _, err = d.admitPool(ctx, f.cfg, hosts, f.checkout, "repo", false, admitOptions{Wait: time.Second})
	if !errors.Is(err, context.Canceled) || alphaCalls != 2 || len(f.leases()) != 0 {
		t.Fatalf("cancellation err = %v, probes = %d, leases = %+v", err, alphaCalls, f.leases())
	}
}

func TestPoolRechecksCandidateBeforeUsingIt(t *testing.T) {
	f := newRunFixture(t)
	hosts := configureFixturePool(f)
	var mu sync.Mutex
	alphaCalls := 0
	d := fixturePoolProbes(f.deps(), func(_ context.Context, host string) string {
		mu.Lock()
		defer mu.Unlock()
		if host == "alpha" {
			alphaCalls++
			if alphaCalls == 2 {
				return poolMetrics(1, false)
			}
		}
		return poolMetrics(0, false)
	})
	host, leases, err := d.admitPool(t.Context(), f.cfg, hosts, f.checkout, "repo", true, admitOptions{})
	defer leases.Release()
	if err != nil || host.Host != "beta" || alphaCalls != 2 {
		t.Fatalf("host = %s, err = %v, alpha probes = %d", host.Host, err, alphaCalls)
	}
	pathRecorded := false
	for _, held := range f.leases() {
		if held.Host != "beta" {
			t.Fatalf("failed candidate left a lease: %+v", held)
		}
		if held.Scope == PathScope(f.checkout) && held.Container == host.host.VerifyContainer("repo") {
			pathRecorded = true
		}
	}
	if !pathRecorded {
		t.Fatal("path lease did not record the selected verify target")
	}
}

func TestPoolRunsOnceOnSpareHost(t *testing.T) {
	for _, operation := range []string{"run", "verify"} {
		t.Run(operation, func(t *testing.T) {
			var f *runFixture
			var checkout string
			if operation == "verify" {
				f, checkout = verifyFixture(t)
			} else {
				f = newRunFixture(t)
				checkout = f.checkout
			}
			hosts := configureFixturePool(f)
			preferred, err := AcquireHost(t.Context(), f.store, selfLease(t, checkout), hosts[0], 0, false)
			if err != nil {
				t.Fatal(err)
			}
			defer preferred.Release()
			d := f.deps()
			if operation == "verify" {
				d = f.verifyDeps()
			}
			// A lost SSH acknowledgement follows a submitted container run.
			const payload = "fixture-payload"
			execute := d.Exec
			var ran []string
			d.Exec = func(ctx context.Context, argv []string, in io.Reader, out, stderr io.Writer) (int, syscall.Signal, error) {
				if argv[0] == "ssh" && strings.Contains(argv[len(argv)-1], payload) {
					ran = append(ran, argv[3])
					return sshFailureStatus, 0, nil
				}
				return execute(ctx, argv, in, out, stderr)
			}
			d = fixturePoolProbes(d, func(context.Context, string) string { return poolMetrics(0, false) })
			invoke := func(dry bool) error {
				if operation == "verify" {
					return d.Verify(t.Context(), f.cfg, VerifyOptions{Path: checkout, Command: []string{payload}, DryRun: dry})
				}
				return d.Run(t.Context(), f.cfg, RunOptions{Path: checkout, Command: []string{payload}, DryRun: dry})
			}
			if err := invoke(true); err != nil || len(f.exec.calls) != 0 || !strings.Contains(f.out.String(), "beta") || len(f.leases()) != 1 {
				t.Fatalf("dry run = %v, calls = %v, output = %q, leases = %+v", err, f.exec.calls, f.out.String(), f.leases())
			}
			var exit *ExitCode
			if err := invoke(false); !errors.As(err, &exit) || exit.Code != sshFailureStatus || !slices.Equal(ran, []string{"beta"}) || len(f.leases()) != 1 {
				t.Fatalf("run = %v, submitted to %v, leases = %+v", err, ran, f.leases())
			}
		})
	}
}

// One guard refuses an ignore rule for pool run and verify, dry-run and
// execution alike, and names where the rule comes from and how to clear it.
func TestPoolIgnoreRefusalNamesSourceEverywhere(t *testing.T) {
	sources := map[string]string{
		admission.IgnoreEnv: "unset " + admission.IgnoreEnv,
		"dot admit relax":   "`dot admit relax --clear`",
	}
	for source, clear := range sources {
		var messages []string
		for _, operation := range []string{"run", "verify"} {
			for _, dry := range []bool{true, false} {
				var f *runFixture
				var checkout string
				if operation == "verify" {
					f, checkout = verifyFixture(t)
				} else {
					f = newRunFixture(t)
					checkout = f.checkout
				}
				configureFixturePool(f)
				d := f.deps()
				if operation == "verify" {
					d = f.verifyDeps()
				}
				d = fixturePoolProbes(d, func(context.Context, string) string { return poolMetrics(0, false) })
				ignore := admission.IgnoreSet{Slot: true}
				var err error
				if operation == "verify" {
					err = d.Verify(t.Context(), f.cfg, VerifyOptions{Path: checkout, Command: []string{"x"}, DryRun: dry, Ignore: ignore, IgnoreSrc: source})
				} else {
					err = d.Run(t.Context(), f.cfg, RunOptions{Path: checkout, Command: []string{"x"}, DryRun: dry, Ignore: ignore, IgnoreSrc: source})
				}
				var deferred *Deferred
				if err == nil || errors.As(err, &deferred) || !strings.Contains(err.Error(), clear) || len(f.exec.calls) != 0 || len(f.leases()) != 0 {
					t.Fatalf("%s dry-run=%t source %s: %v, calls %v, leases %+v", operation, dry, source, err, f.exec.calls, f.leases())
				}
				messages = append(messages, err.Error())
			}
		}
		for _, message := range messages[1:] {
			if message != messages[0] {
				t.Errorf("refusals differ for %s: %q vs %q", source, messages[0], message)
			}
		}
	}
}

func TestPoolStoreErrorKeepsCause(t *testing.T) {
	f := newRunFixture(t)
	hosts := configureFixturePool(f)
	d := f.deps()
	d.Store, d.StoreErr = nil, errors.New("fixture: state directory is read-only")
	_, _, err := d.admitPool(t.Context(), f.cfg, hosts, f.checkout, "repo", false, admitOptions{})
	_, reportErr := d.poolReports(t.Context(), f.cfg, hosts, "repo", false)
	for _, err := range []error{err, reportErr} {
		if err == nil || !strings.Contains(err.Error(), "state directory is read-only") {
			t.Errorf("store error = %v, want its cause", err)
		}
	}
}

func TestPoolBudgetExpiryKeepsHostReasons(t *testing.T) {
	f := newRunFixture(t)
	hosts := configureFixturePool(f)
	d := fixturePoolProbes(f.deps(), func(ctx context.Context, host string) string {
		if host == "beta" {
			<-ctx.Done()
			return ""
		}
		return poolMetrics(1, false)
	})
	_, _, err := d.admitPool(t.Context(), f.cfg, hosts, f.checkout, "repo", false, admitOptions{Wait: 150 * time.Millisecond})
	var deferred *Deferred
	if !errors.As(err, &deferred) || !strings.Contains(err.Error(), "alpha: ") || !strings.Contains(err.Error(), "beta: ") || len(f.leases()) != 0 {
		t.Fatalf("mid-probe expiry = %v, want exit-75 deferral naming each host, leases %+v", err, f.leases())
	}
}

func TestPoolPathWaitExpiryReportsUnprobedHosts(t *testing.T) {
	f := newRunFixture(t)
	hosts := configureFixturePool(f)
	other := selfLease(t, f.checkout)
	other.PID++
	held, err := AcquirePath(t.Context(), f.store, other, Host{}, f.checkout, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	probed := false
	d := fixturePoolProbes(f.deps(), func(context.Context, string) string { probed = true; return poolMetrics(0, false) })
	_, _, err = d.admitPool(t.Context(), f.cfg, hosts, f.checkout, "repo", false, admitOptions{Wait: 100 * time.Millisecond})
	var deferred *Deferred
	if !errors.As(err, &deferred) || probed {
		t.Fatalf("path wait expiry = %v (probed %t), want exit-75 deferral before any probe", err, probed)
	}
	for _, h := range hosts {
		if !strings.Contains(err.Error(), h.Name+": not probed, the checkout path stayed busy") {
			t.Errorf("deferral %q does not report %s as unprobed", err, h.Name)
		}
	}
}

// With an unrelated rule in the variable and slot skipped by the durable
// override, the refusal names the override and its clearing command, not the
// variable, in run and --dry-run alike.
func TestPoolIgnoreRefusalNamesEachSource(t *testing.T) {
	from := []IgnoreOrigin{
		{Source: admission.IgnoreEnv, Set: admission.IgnoreSet{Pressure: true}},
		{Source: "dot admit relax", Set: admission.IgnoreSet{Slot: true}},
	}
	both := []IgnoreOrigin{
		{Source: admission.IgnoreEnv, Set: admission.IgnoreSet{RemoteLoad: true}},
		{Source: "dot admit relax", Set: admission.IgnoreSet{Slot: true}},
	}
	for _, dry := range []bool{true, false} {
		f := newRunFixture(t)
		configureFixturePool(f)
		d := fixturePoolProbes(f.deps(), func(context.Context, string) string { return poolMetrics(0, false) })
		err := d.Run(t.Context(), f.cfg, RunOptions{Path: f.checkout, Command: []string{"x"}, DryRun: dry,
			Ignore: admission.IgnoreSet{Pressure: true, Slot: true}, IgnoreSrc: admission.IgnoreEnv, IgnoreFrom: from})
		if err == nil || !strings.Contains(err.Error(), "`dot admit relax --clear`") || strings.Contains(err.Error(), "unset ") || len(f.exec.calls) != 0 {
			t.Fatalf("dry-run=%t: %v, want the override named and the variable left out", dry, err)
		}
		err = d.Run(t.Context(), f.cfg, RunOptions{Path: f.checkout, Command: []string{"x"}, DryRun: dry,
			Ignore: admission.IgnoreSet{RemoteLoad: true, Slot: true}, IgnoreSrc: admission.IgnoreEnv, IgnoreFrom: both})
		if err == nil || !strings.Contains(err.Error(), "`dot admit relax --clear`") || !strings.Contains(err.Error(), "unset "+admission.IgnoreEnv) {
			t.Fatalf("dry-run=%t: %v, want both sources and both clearing commands", dry, err)
		}
	}
}

// With --expect-plan admission tries the planned host only, so both pool
// deferrals name that host and no other; without a plan they keep naming
// every host. run and verify share admitPool, told apart by verify.
func TestPoolPlannedDeferralsNameThePlannedHost(t *testing.T) {
	for _, verify := range []bool{false, true} {
		for _, planned := range []bool{false, true} {
			name := fmt.Sprintf("verify=%t/planned=%t", verify, planned)
			options := func(hosts []Host, wait time.Duration) admitOptions {
				opts := admitOptions{Wait: wait}
				if planned {
					opts.PlannedHost = &poolCandidate{host: hosts[1]}
				}
				return opts
			}
			check := func(err error, what string) {
				t.Helper()
				var deferred *Deferred
				if !errors.As(err, &deferred) {
					t.Fatalf("%s %s: %v, want an exit-75 deferral", name, what, err)
				}
				if !strings.Contains(err.Error(), "beta: ") || strings.Contains(err.Error(), "alpha: ") == planned {
					t.Errorf("%s %s names the wrong hosts: %v", name, what, err)
				}
			}

			f := newRunFixture(t)
			hosts := configureFixturePool(f)
			other := selfLease(t, f.checkout)
			other.PID++
			held, err := AcquirePath(t.Context(), f.store, other, Host{}, f.checkout, 0)
			if err != nil {
				t.Fatal(err)
			}
			d := fixturePoolProbes(f.deps(), func(context.Context, string) string { return poolMetrics(0, false) })
			_, _, err = d.admitPool(t.Context(), f.cfg, hosts, f.checkout, "repo", verify, options(hosts, 50*time.Millisecond))
			check(err, "path wait")
			_ = held.Release()

			d = fixturePoolProbes(f.deps(), func(ctx context.Context, host string) string {
				if host == "beta" {
					<-ctx.Done()
					return ""
				}
				return poolMetrics(1, false)
			})
			_, _, err = d.admitPool(t.Context(), f.cfg, hosts, f.checkout, "repo", verify, options(hosts, 150*time.Millisecond))
			check(err, "wait budget")
		}
	}
}

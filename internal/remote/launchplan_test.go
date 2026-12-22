package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/admission"
)

func TestLaunchPlanIdentity(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	host := Host{Runtime: "docker", Name: "builder", Memory: "4g", CPUs: 2,
		SSH: "fixture@internal.invalid", Ref: "private.invalid/fixture:latest",
		Env: []EnvPair{{Key: "FIXTURE_KEY", Value: "fixture-secret"}}}
	settings := effectiveLaunchSettings(host, time.Minute, admission.IgnoreSet{}, InputOptions{})
	base := baseRef{Local: "refs/heads/main", Branch: "main"}
	baseCommit := strings.Repeat("a", 40)
	probes := 0
	d := Deps{Exec: func(_ context.Context, argv []string, _ io.Reader, stdout, _ io.Writer) (int, syscall.Signal, error) {
		probes++
		if !strings.Contains(argv[len(argv)-1], "image inspect") {
			t.Fatalf("unexpected operation: %q", argv)
		}
		_, _ = fmt.Fprintf(stdout, "%s linux/amd64\n", digest)
		return 0, 0, nil
	}}
	resolve := func(h Host, s launchSettings) LaunchPlan {
		t.Helper()
		plan, err := d.resolveLaunchPlan(context.Background(), h, poolImage{}, "verify", "v2.101.0 (abc123)", base, baseCommit, s)
		if err != nil {
			t.Fatal(err)
		}
		return plan
	}
	first, second := resolve(host, settings), resolve(host, settings)
	if first.PlanID != second.PlanID || probes != 2 {
		t.Fatalf("plan identity varied across probes: %s vs %s (%d probes)", first.PlanID, second.PlanID, probes)
	}
	var output bytes.Buffer
	if err := first.write(&output); err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"fixture-secret", "internal.invalid", "private.invalid"} {
		if strings.Contains(output.String(), private) {
			t.Fatalf("plan exposes %q: %s", private, output.String())
		}
	}
	if !strings.Contains(output.String(), "FIXTURE_KEY") {
		t.Fatal("plan omits the environment name")
	}
	for name, change := range map[string]func(*LaunchPlan){
		"image tag target": func(p *LaunchPlan) { p.Image = "sha256:" + strings.Repeat("b", 64) },
		"platform":         func(p *LaunchPlan) { p.Platform = "linux/arm64" },
		"base commit":      func(p *LaunchPlan) { p.BaseCommit = strings.Repeat("b", 40) },
		"base ref":         func(p *LaunchPlan) { p.BaseRef = "refs/heads/next" },
		"wait":             func(p *LaunchPlan) { p.Settings.Wait++ },
		"environment name": func(p *LaunchPlan) { p.Settings.EnvNames = []string{"NEW_KEY"} },
	} {
		t.Run(name, func(t *testing.T) {
			changed := first
			change(&changed)
			if changed.id() == first.PlanID {
				t.Fatalf("%s did not change plan identity", name)
			}
		})
	}
	// #681 AC2: dot remote has no job timeout setting; --wait is the
	// user-settable timing, and changing it changes plan_id.
	if longer := resolve(host, effectiveLaunchSettings(host, 2*time.Minute, admission.IgnoreSet{}, InputOptions{})); longer.PlanID == first.PlanID {
		t.Fatal("a different --wait did not change plan identity")
	}
	host.Env[0].Value = "new-fixture-secret"
	if updated := resolve(host, effectiveLaunchSettings(host, time.Minute, admission.IgnoreSet{}, InputOptions{})); updated.PlanID != first.PlanID {
		t.Fatal("environment value changed plan identity")
	}
	host.Runtime = "podman"
	digest = strings.Repeat("b", 64)
	podman := resolve(host, settings)
	if podman.Image != "sha256:"+digest || podman.imageRef() != digest {
		t.Fatalf("Podman image ID did not round trip: %#v", podman)
	}
}

func TestExpectPlan(t *testing.T) {
	expected := LaunchPlan{
		Schema: launchPlanSchema, Operation: "verify", Host: "builder", Runtime: "docker",
		Image: "sha256:" + strings.Repeat("a", 64), Platform: "linux/amd64", Version: "dev (unknown)",
		Settings: launchSettings{Memory: "4g", Ports: []int{8080}, EnvNames: []string{"FIXTURE_KEY"}},
	}
	expected.PlanID = expected.id()
	current := expected
	current.Platform = "linux/arm64"
	current.Settings.Ports = nil
	current.Settings.Wait = time.Second
	current.PlanID = current.id()

	file := filepath.Join(t.TempDir(), "plan.json")
	data, err := json.Marshal(expected)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{file, expected.PlanID} {
		expect, err := readPlanExpectation(source)
		if err != nil {
			t.Fatal(err)
		}
		if err := expect.compare(expected); err != nil {
			t.Fatalf("matching plan rejected: %v", err)
		}
		var mismatch *PlanMismatch
		if err := expect.compare(current); !errors.As(err, &mismatch) || mismatch.ExitCode() != 78 {
			t.Fatalf("wrong mismatch: %v", err)
		}
		want := []string{"pass the saved plan file", current.PlanID}
		if source == file {
			want = []string{`platform: expected "linux/amd64", current "linux/arm64"`, "settings.ports: expected [8080], current []", "settings.wait_ns: expected 0, current 1000000000"}
		}
		for _, value := range want {
			if !strings.Contains(strings.ToLower(mismatch.Error()), strings.ToLower(value)) {
				t.Errorf("refusal lacks %q: %v", value, mismatch)
			}
		}
	}
	tampered := bytes.Replace(data, []byte(`"linux/amd64"`), []byte(`"linux/arm64"`), 1)
	if err := os.WriteFile(file, tampered, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readPlanExpectation(file); err == nil {
		t.Fatal("accepted file with an invalid plan_id")
	}
	malformed := append(append([]byte{}, data[:len(data)-1]...), []byte(`,"token":"fixture-secret"}`)...)
	if err := os.WriteFile(file, malformed, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readPlanExpectation(file); err == nil || strings.Contains(err.Error(), "fixture-secret") {
		t.Fatalf("untrusted file error = %v", err)
	}
}

func TestLaunchReceiptStates(t *testing.T) {
	now := time.Unix(123, 0).UTC()
	image := "sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name              string
		submitted         bool
		exit              int
		sig               syscall.Signal
		execErr, finalErr error
		state             string
		known             bool
	}{
		{name: "clean", submitted: true, state: "passed", known: true},
		{name: "job failure", submitted: true, exit: 1, finalErr: errors.New("failed"), state: "failed", known: true},
		{name: "killed", submitted: true, exit: 137, finalErr: errors.New("killed"), state: "failed", known: true},
		{name: "local interrupt", submitted: true, sig: syscall.SIGINT, state: launchCancelledState},
		{name: "cancellation", submitted: true, execErr: context.Canceled, finalErr: context.Canceled, state: launchCancelledState},
		{name: "lost", submitted: true, exit: 255, finalErr: errors.New("lost"), state: "lost"},
		{name: "transport error", submitted: true, execErr: errors.New("failed"), state: "lost"},
		{name: "runtime failure", submitted: true, exit: 125, finalErr: errors.New("runtime"), state: "failed"},
		{name: "refused", finalErr: &PlanMismatch{}, state: "failed"},
		{name: "deferred", finalErr: deferFor("fixture", "busy", time.Minute), state: "deferred"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			d := Deps{Now: func() time.Time { return now }, Err: &stderr}
			attempt := startLaunch("run", LaunchOptions{Receipt: true})
			attempt.host(Host{Name: "fixture"})
			attempt.resolved(LaunchPlan{PlanID: strings.Repeat("a", 64), Image: image})
			now = now.Add(time.Minute) // Simulate admission and transfer time before execution.
			start := now
			if tc.submitted {
				attempt.startExecution(d)
				now = now.Add(time.Second)
				attempt.observe(d, image, tc.exit, tc.sig, tc.execErr)
			}
			end := now
			if tc.submitted {
				now = now.Add(time.Second) // Cleanup does not extend execution timestamps.
			}
			attempt.finish(context.Background(), d, tc.finalErr)
			var receipt LaunchReceipt
			if err := json.Unmarshal(stderr.Bytes(), &receipt); err != nil {
				t.Fatal(err)
			}
			if receipt.State != tc.state || receipt.PlanID == nil || !receipt.Ended.Equal(end) ||
				(receipt.Started != nil) != tc.submitted || (tc.submitted && !receipt.Started.Equal(start)) ||
				(receipt.Exit != nil) != tc.known || (receipt.Image != nil) != tc.known {
				t.Fatalf("unexpected receipt: %s", stderr.Bytes())
			}
			if tc.known && (*receipt.Exit != tc.exit || *receipt.Image != image) {
				t.Fatalf("receipt did not report exit %d and image %s: %s", tc.exit, image, stderr.Bytes())
			}
		})
	}
}

func TestRemoteLaunchPlanBindsExecution(t *testing.T) {
	for _, operation := range []string{"run", "verify"} {
		t.Run(operation, func(t *testing.T) {
			var f *runFixture
			var checkout string
			verify := operation == "verify"
			if verify {
				f, checkout = verifyFixture(t)
				f.cfg.Projects[0].Base = "main"
			} else {
				f = newRunFixture(t)
				checkout = f.checkout
			}
			const secret = "fixture-value-never-in-records"
			f.host.SSH = "fixture@internal.invalid"
			f.host.Env = []EnvPair{{Key: "FIXTURE_SECRET", Value: secret}}
			f.cfg.Hosts[f.host.Name] = f.host
			d := f.deps()
			if verify {
				d = f.verifyDeps()
			}
			image := "sha256:" + strings.Repeat("a", 64)
			inspectCalls, submissions := 0, 0
			planOnly, noMutation, legacy := true, true, false
			const probeFailure = "private registry failure"
			probeFails := false
			var submitted string
			execute := d.Exec
			d.Exec = func(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, syscall.Signal, error) {
				script := argv[len(argv)-1]
				if strings.Contains(script, "image inspect --format") {
					inspectCalls++
					if probeFails {
						_, _ = fmt.Fprintln(stderr, probeFailure)
						return 1, 0, nil
					}
					_, _ = fmt.Fprintln(stdout, image, "linux/amd64")
					return 0, 0, nil
				}
				if planOnly || (noMutation && !strings.Contains(script, "/proc/loadavg")) {
					t.Fatalf("unexpected operation before accepting the plan: %q", argv)
				}
				if strings.Contains(script, " run --rm ") && strings.Contains(script, "fixture-command") {
					submissions++
					submitted = script
					if !legacy && (!strings.Contains(script, image) || !strings.Contains(script, "--pull=never") ||
						strings.Contains(script, f.host.Image())) {
						t.Errorf("submitted command does not bind the inspected image: %s", script)
					}
				}
				if strings.Contains(script, "update-ref -d") || strings.Contains(script, "claim: release") {
					if strings.Contains(f.errOut.String(), launchReceiptSchema) {
						t.Error("receipt was emitted before cleanup")
					}
				}
				return execute(ctx, argv, stdin, stdout, stderr)
			}
			invoke := func(options LaunchOptions) error {
				options.Version = "dev (none)"
				command := []string{"fixture-command"}
				if verify {
					return d.Verify(t.Context(), f.cfg, VerifyOptions{Path: checkout, HostName: f.host.Name, Command: command, Launch: options})
				}
				return d.Run(t.Context(), f.cfg, RunOptions{Path: checkout, HostName: f.host.Name, Command: command, Launch: options})
			}
			for range 2 {
				if err := invoke(LaunchOptions{Plan: true, Receipt: true}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := os.Stat(f.store.Root); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("plan opened the admission store: %v", err)
			}
			lines := strings.Split(strings.TrimSpace(f.out.String()), "\n")
			if len(lines) != 2 || lines[0] != lines[1] || inspectCalls != 2 || f.errOut.Len() != 0 {
				t.Fatalf("unexpected plan-only output or probes: %v, %d, %s", lines, inspectCalls, f.errOut.String())
			}
			var plan LaunchPlan
			if err := json.Unmarshal([]byte(lines[0]), &plan); err != nil {
				t.Fatal(err)
			}
			if verify && plan.BaseCommit != gitRun(t, checkout, "rev-parse", "refs/heads/main") {
				t.Fatalf("plan did not resolve the base commit: %s", lines[0])
			}
			for _, value := range []string{secret, f.host.SSH, f.host.Image(), checkout} {
				if strings.Contains(lines[0], value) {
					t.Fatalf("plan exposed %q: %s", value, lines[0])
				}
			}

			planOnly = false
			f.out.Reset()
			expectedImage := image
			image = "sha256:" + strings.Repeat("b", 64)
			var mismatch *PlanMismatch
			if err := invoke(LaunchOptions{Expect: plan.PlanID}); !errors.As(err, &mismatch) {
				t.Fatalf("moved tag must refuse before launch: %v", err)
			}
			if _, err := os.Stat(f.store.Root); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("stale expectation opened the admission store: %v", err)
			}

			noMutation = false
			image = expectedImage
			f.exec.output = "fixture payload without a trailing newline"
			planFile := filepath.Join(t.TempDir(), "launch.json")
			if err := os.WriteFile(planFile, []byte(lines[0]), 0600); err != nil {
				t.Fatal(err)
			}
			if err := invoke(LaunchOptions{Expect: planFile, Receipt: true}); err != nil {
				t.Fatalf("matching plan refused: %v\n%s", err, f.errOut.String())
			}
			if submissions != 1 {
				t.Fatalf("submissions = %d, want 1", submissions)
			}
			if f.out.String() != f.exec.output {
				t.Fatalf("receipt changed command stdout: %q", f.out.String())
			}
			if verify {
				found := false
				for _, argv := range f.exec.calls {
					if hasArg(argv, "push") {
						found = strings.Contains(strings.Join(argv, " "), "+"+plan.BaseCommit+":")
					}
				}
				if !found {
					t.Fatal("verify did not push the base by the resolved commit")
				}
			}
			receiptLines := strings.Split(strings.TrimSpace(f.errOut.String()), "\n")
			last := receiptLines[len(receiptLines)-1]
			var receipt LaunchReceipt
			if err := json.Unmarshal([]byte(last), &receipt); err != nil {
				t.Fatalf("decode receipt: %v, stderr: %s", err, f.errOut.String())
			}
			if strings.Count(f.errOut.String(), launchReceiptSchema) != 1 || receipt.State != "passed" ||
				receipt.PlanID == nil || *receipt.PlanID != plan.PlanID || receipt.Image == nil || *receipt.Image != image ||
				receipt.Exit == nil || *receipt.Exit != 0 || strings.Contains(last, secret) {
				t.Fatalf("unexpected receipt: %s", last)
			}
			if got := f.leases(); len(got) != 0 {
				t.Fatalf("completion leaked leases: %v", got)
			}

			f.exec.exit = 78
			f.errOut.Reset()
			var status *ExitCode
			if err := invoke(LaunchOptions{Expect: planFile, Receipt: true}); !errors.As(err, &status) ||
				status.Code != 1 || !strings.Contains(err.Error(), "remote command exited with status 78") {
				t.Fatalf("expected a mapped workload status, got %v", err)
			}
			receiptLines = strings.Split(strings.TrimSpace(f.errOut.String()), "\n")
			if err := json.Unmarshal([]byte(receiptLines[len(receiptLines)-1]), &receipt); err != nil ||
				receipt.Exit == nil || *receipt.Exit != 78 || receipt.State != "failed" {
				t.Fatalf("receipt lost the original workload status: %s", f.errOut.String())
			}
			legacy = true
			f.errOut.Reset()
			if err := invoke(LaunchOptions{}); !errors.As(err, &status) || status.Code != 78 {
				t.Fatalf("expected legacy workload status 78, got %v", err)
			}
			probeFails = true
			f.exec.exit = 0
			f.out.Reset()
			f.errOut.Reset()
			submitted = ""
			before := inspectCalls
			if err := invoke(LaunchOptions{Receipt: true}); err != nil {
				t.Fatalf("plain JSON execution failed after the image probe: %v", err)
			}
			if inspectCalls != before+1 || !strings.Contains(submitted, f.host.Image()) ||
				strings.Contains(submitted, "--pull") || strings.Contains(submitted, "--platform") {
				t.Fatalf("expected a probe and legacy image launch, got %d probes and %q", inspectCalls-before, submitted)
			}
			receiptLines = strings.Split(strings.TrimSpace(f.errOut.String()), "\n")
			last = receiptLines[len(receiptLines)-1]
			receipt = LaunchReceipt{}
			if err := json.Unmarshal([]byte(last), &receipt); err != nil ||
				receipt.State != "passed" || receipt.Exit == nil || *receipt.Exit != 0 ||
				receipt.PlanID != nil || receipt.Image != nil || receipt.Reason != "launch-plan-unavailable" ||
				strings.Contains(f.errOut.String(), probeFailure) || f.out.String() != f.exec.output {
				t.Fatalf("unexpected fallback output, stdout %q, stderr %q", f.out.String(), f.errOut.String())
			}
		})
	}
}

func TestRemoteLaunchPlanWithPool(t *testing.T) {
	for _, operation := range []string{"run", "verify"} {
		t.Run(operation, func(t *testing.T) {
			verify := operation == "verify"
			var f *runFixture
			var checkout string
			if verify {
				f, checkout = verifyFixture(t)
			} else {
				f = newRunFixture(t)
				checkout = f.checkout
			}
			configureFixturePool(f)
			d := f.deps()
			if verify {
				d = f.verifyDeps()
			}
			phase := "preview"
			d = fixturePoolProbes(d, func(ctx context.Context, host string) string {
				switch phase {
				case "ranking":
					// Alpha wins the tie when it gains a spare slot.
					return poolMetrics(0, true)
				case "drift":
					if host == "beta" {
						return strings.Replace(poolMetrics(0, true), strings.Repeat("a", 64), strings.Repeat("b", 64), 1)
					}
				case "busy", "race", "admitted":
					held, _ := f.store.ObserveLeases(ctx)
					if phase != "race" || len(held) != 0 {
						if host == "alpha" {
							return poolMetrics(0, true)
						}
						return poolMetrics(1, false)
					}
				}
				if host == "beta" {
					return poolMetrics(0, true)
				}
				return poolMetrics(1, false)
			})
			submissions := 0
			execute := d.Exec
			d.Exec = func(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, syscall.Signal, error) {
				script := argv[len(argv)-1]
				poolProbe := strings.HasPrefix(script, "# dot-remote pool probe")
				if phase != "matching" && phase != "ranking" && phase != "admitted" && !poolProbe {
					t.Fatalf("unexpected operation during %s: %q", phase, argv)
				}
				if !poolProbe && strings.Contains(script, " run --rm ") && strings.Contains(script, "planned-test-command") {
					submissions++
					host := "beta"
					if phase == "admitted" {
						host = "alpha"
					}
					if argv[3] != host || !strings.Contains(script, "sha256:"+strings.Repeat("a", 64)) {
						t.Errorf("run did not use the planned host and digest: %q", argv)
					}
				}
				return execute(ctx, argv, stdin, stdout, stderr)
			}
			invoke := func(options LaunchOptions) error {
				options.Version = "dev (none)"
				command := []string{"planned-test-command"}
				if verify {
					return d.Verify(t.Context(), f.cfg, VerifyOptions{Path: checkout, Command: command, Launch: options})
				}
				return d.Run(t.Context(), f.cfg, RunOptions{Path: checkout, Command: command, Launch: options})
			}
			requireNoStore := func() {
				t.Helper()
				if _, err := os.Stat(f.store.Root); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("%s opened the admission store: %v", phase, err)
				}
			}
			if err := invoke(LaunchOptions{Plan: true}); err != nil {
				t.Fatal(err)
			}
			requireNoStore()
			var plan LaunchPlan
			if err := json.Unmarshal(f.out.Bytes(), &plan); err != nil {
				t.Fatal(err)
			}
			if plan.Host != "beta" || plan.Image != "sha256:"+strings.Repeat("a", 64) {
				t.Fatalf("plan did not use the eligible pool host: %s", f.out.String())
			}
			f.out.Reset()

			planPath := filepath.Join(t.TempDir(), "plan.json")
			var saved bytes.Buffer
			if err := plan.write(&saved); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(planPath, saved.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}

			phase = "drift"
			var mismatch *PlanMismatch
			if err := invoke(LaunchOptions{Expect: planPath}); !errors.As(err, &mismatch) || !strings.Contains(err.Error(), "image_digest") {
				t.Fatalf("the planned host's changed digest should produce a pre-admission mismatch: %v", err)
			}
			requireNoStore()
			if err := invoke(LaunchOptions{Expect: plan.PlanID}); !errors.As(err, &mismatch) || !strings.Contains(err.Error(), "Current plan:") {
				t.Fatalf("the stale hash should show the current plan: %v", err)
			}
			requireNoStore()

			phase = "removed"
			f.cfg.Pool.Hosts = []string{"alpha"}
			if err := invoke(LaunchOptions{Expect: planPath}); !errors.As(err, &mismatch) || !strings.Contains(err.Error(), "no longer in the selected pool") {
				t.Fatalf("the removed planned host should produce a pre-admission mismatch: %v", err)
			}
			requireNoStore()
			f.cfg.Pool.Hosts = []string{"alpha", "beta"}

			phase = "busy"
			var busy *Deferred
			if err := invoke(LaunchOptions{Expect: planPath}); !errors.As(err, &busy) {
				t.Fatalf("a busy planned host must defer without falling back: %v", err)
			}

			phase = "race"
			var deferred *Deferred
			if err := invoke(LaunchOptions{Expect: plan.PlanID}); !errors.As(err, &deferred) {
				t.Fatalf("lost capacity for the planned host must defer instead of falling back: %v", err)
			}
			if got := f.leases(); len(got) != 0 || submissions != 0 {
				t.Fatalf("failed admission left leases or submitted a job: %v, %d", got, submissions)
			}

			phase = "matching"
			if err := invoke(LaunchOptions{Expect: plan.PlanID, Receipt: true}); err != nil {
				t.Fatal(err)
			}
			readReceipt := func() LaunchReceipt {
				t.Helper()
				lines := strings.Split(strings.TrimSpace(f.errOut.String()), "\n")
				var receipt LaunchReceipt
				if err := json.Unmarshal([]byte(lines[len(lines)-1]), &receipt); err != nil ||
					receipt.Schema != launchReceiptSchema || receipt.PlanID == nil ||
					receipt.Image == nil || *receipt.Image != plan.Image || receipt.State != "passed" {
					t.Fatalf("expected a passing receipt for the selected pool host: %s", f.errOut.String())
				}
				return receipt
			}
			if receipt := readReceipt(); receipt.Host != "beta" || *receipt.PlanID != plan.PlanID || submissions != 1 {
				t.Fatalf("expected one run bound to the planned host: %s", f.errOut.String())
			}

			phase = "ranking"
			for i, expectation := range []string{planPath, plan.PlanID} {
				f.errOut.Reset()
				if err := invoke(LaunchOptions{Expect: expectation, Receipt: true}); err != nil {
					t.Fatal(err)
				}
				if receipt := readReceipt(); receipt.Host != "beta" || *receipt.PlanID != plan.PlanID || submissions != i+2 {
					t.Fatalf("higher-ranked alpha displaced the planned beta: %s", f.errOut.String())
				}
			}

			phase = "admitted"
			f.errOut.Reset()
			if err := invoke(LaunchOptions{Receipt: true}); err != nil {
				t.Fatal(err)
			}
			if receipt := readReceipt(); receipt.Host != "alpha" || *receipt.PlanID == plan.PlanID || submissions != 4 {
				t.Fatalf("receipt did not identify the actual admitted host: %s", f.errOut.String())
			}
		})
	}
}

// With every pool host busy, --plan prints the best busy host's plan with
// its busy reason outside plan_id; that plan equals the one with a free slot,
// and a run expecting it admits once a slot opens.
func TestPoolPlanWhenEveryHostIsBusy(t *testing.T) {
	for _, operation := range []string{"run", "verify"} {
		t.Run(operation, func(t *testing.T) {
			verify := operation == "verify"
			var f *runFixture
			var checkout string
			if verify {
				f, checkout = verifyFixture(t)
			} else {
				f = newRunFixture(t)
				checkout = f.checkout
			}
			configureFixturePool(f)
			d := f.deps()
			if verify {
				d = f.verifyDeps()
			}
			running := 1
			const payload = "busy-plan-payload"
			execute := d.Exec
			var ran []string
			d.Exec = func(ctx context.Context, argv []string, in io.Reader, out, stderr io.Writer) (int, syscall.Signal, error) {
				if argv[0] == "ssh" && strings.Contains(argv[len(argv)-1], payload) {
					ran = append(ran, argv[3])
					return sshFailureStatus, 0, nil
				}
				return execute(ctx, argv, in, out, stderr)
			}
			d = fixturePoolProbes(d, func(context.Context, string) string { return poolMetrics(running, false) })
			invoke := func(options LaunchOptions) error {
				options.Version = "dev (none)"
				if verify {
					return d.Verify(t.Context(), f.cfg, VerifyOptions{Path: checkout, Command: []string{payload}, Launch: options})
				}
				return d.Run(t.Context(), f.cfg, RunOptions{Path: checkout, Command: []string{payload}, Launch: options})
			}
			plan := func() LaunchPlan {
				t.Helper()
				f.out.Reset()
				if err := invoke(LaunchOptions{Plan: true}); err != nil {
					t.Fatalf("plan with running=%d: %v", running, err)
				}
				var p LaunchPlan
				if err := json.Unmarshal(f.out.Bytes(), &p); err != nil {
					t.Fatal(err)
				}
				return p
			}
			busy := plan()
			if busy.Busy == "" || busy.Host != "alpha" || busy.PlanID == "" {
				t.Fatalf("a full pool plans its best busy host: %+v", busy)
			}
			running = 0
			free := plan()
			if free.Busy != "" || free.PlanID != busy.PlanID {
				t.Fatalf("busy state is outside plan_id: busy %s, free %s (%q)", busy.PlanID, free.PlanID, free.Busy)
			}
			var exit *ExitCode
			if err := invoke(LaunchOptions{Expect: busy.PlanID}); !errors.As(err, &exit) || !slices.Equal(ran, []string{"alpha"}) {
				t.Fatalf("the saved busy plan admits once a slot opens: %v, ran %v", err, ran)
			}
		})
	}
}

// A host short only of a slot ranks before one below a disk floor, since
// waiting frees only the first (bugs:busy-rank-ignores-busy-cause).
func TestPoolPlanPrefersSlotBusyOverFloor(t *testing.T) {
	f := newRunFixture(t)
	configureFixturePool(f)
	d := fixturePoolProbes(f.deps(), func(_ context.Context, host string) string {
		if host == "beta" {
			return strings.Replace(poolMetrics(0, false), "workspace\t65536", "workspace\t1", 1)
		}
		return poolMetrics(1, false)
	})
	if err := d.Run(t.Context(), f.cfg, RunOptions{Path: f.checkout, Command: []string{"x"}, Launch: LaunchOptions{Plan: true, Version: "dev (none)"}}); err != nil {
		t.Fatal(err)
	}
	var plan LaunchPlan
	if err := json.Unmarshal(f.out.Bytes(), &plan); err != nil || plan.Host != "alpha" || plan.Busy == "" {
		t.Fatalf("the slot-busy host is planned before the floored one: %s", f.out.String())
	}
}

func TestPoolPlanBusyFloors(t *testing.T) {
	for _, tc := range []struct {
		name, floor      string
		verify, allBelow bool
		want             string
	}{
		{"run-warm", "memory", false, false, "alpha"},
		{"verify-more-spare", "workspace", true, false, "alpha"},
		{"run-runtime", "runtime", false, false, "alpha"},
		{"all-below", "memory", false, true, "beta"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, repo := verifyFixture(t)
			configureFixturePool(f)
			d := f.deps()
			if tc.verify {
				d = f.verifyDeps()
			}
			d = fixturePoolProbes(d, func(_ context.Context, host string) string {
				// Beta wins on warmth for run and spare slots for verify.
				metrics := poolMetrics(1, host == "beta")
				if tc.verify && host == "alpha" {
					metrics = poolMetrics(2, false)
				}
				if host == "beta" || tc.allBelow {
					return strings.Replace(metrics, tc.floor+"\t65536", tc.floor+"\t1", 1)
				}
				return metrics
			})
			opts := LaunchOptions{Plan: true, Version: "dev (none)"}
			var err error
			if tc.verify {
				err = d.Verify(t.Context(), f.cfg, VerifyOptions{Path: repo, Command: []string{"x"}, Launch: opts})
			} else {
				err = d.Run(t.Context(), f.cfg, RunOptions{Path: f.checkout, Command: []string{"x"}, Launch: opts})
			}
			if err != nil {
				t.Fatal(err)
			}
			var plan LaunchPlan
			if err := json.Unmarshal(f.out.Bytes(), &plan); err != nil || plan.Host != tc.want || !strings.Contains(plan.Busy, "no spare host slots") {
				t.Fatalf("want %s with slot reason, got %s", tc.want, f.out.String())
			}
		})
	}
}

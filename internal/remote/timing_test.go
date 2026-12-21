package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRemoteTimings(t *testing.T) {
	for _, operation := range []string{"run", "verify"} {
		for _, scenario := range []struct {
			name, outcome string
			stopAfter     timingPhase
			exit          int
		}{
			{name: "success", outcome: "succeeded"},
			{name: "busy-path", outcome: "deferred", stopAfter: phasePathWait},
			{name: "full-host", outcome: "deferred", stopAfter: phaseHostWait},
			{name: "transfer-failed", outcome: "failed", stopAfter: phasePush},
			{name: "canceled", outcome: "canceled", exit: 128 + int(syscall.SIGTERM)},
			{name: "cleanup-failed", outcome: "cleanup_failed"},
			{name: "command-exit-75", outcome: "failed", exit: 75},
		} {
			t.Run(operation+"/"+scenario.name, func(t *testing.T) {
				verify := operation == "verify"
				var f *runFixture
				var checkout string
				if verify {
					f, checkout = verifyFixture(t)
				} else {
					f = newRunFixture(t)
					checkout = f.checkout
				}
				f.host.MaxRuns, f.host.MaxLoadRatio = 1, 0.75
				f.cfg.Hosts[f.host.Name] = f.host
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				switch scenario.name {
				case "busy-path":
					lease, err := AcquirePath(ctx, f.store, selfLease(t, checkout), f.host, checkout, 0)
					if err != nil {
						t.Fatal(err)
					}
					defer lease.Release()
				case "full-host":
					lease, err := AcquireHost(ctx, f.store, selfLease(t, checkout), f.host, 0, false)
					if err != nil {
						t.Fatal(err)
					}
					defer lease.Release()
				}

				const secret = "fixture-secret"
				f.exec.output = "stdout " + secret
				clock := time.Unix(1000, 0)
				timing := NewTimings(verify, func() time.Time {
					clock = clock.Add(time.Millisecond)
					return clock
				})
				d := f.deps()
				if verify {
					d = f.verifyDeps()
				}
				d.Now = func() time.Time { return clock }
				execute := d.Exec
				cleanupCalls := 0
				d.Exec = func(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, syscall.Signal, error) {
					last := argv[len(argv)-1]
					switch {
					case strings.Contains(last, "claim: release"), strings.Contains(last, "update-ref -d"):
						if err := ctx.Err(); err != nil {
							t.Errorf("cleanup received a canceled context: %v", err)
						}
						cleanupCalls++
						clock = clock.Add(17 * time.Millisecond)
						if scenario.name == "cleanup-failed" {
							return 0, 0, errors.New(secret)
						}
					case strings.Contains(last, " run --rm ") && strings.Contains(last, secret):
						_, _ = fmt.Fprint(stderr, "stderr "+secret+" (no newline)")
						if scenario.name == "canceled" {
							cancel()
							return 0, syscall.SIGTERM, nil
						}
						if scenario.exit != 0 {
							return scenario.exit, 0, nil
						}
					case hasArg(argv, "push"), argv[0] == "rsync" && !hasArg(argv, "--out-format=%n"):
						if scenario.name == "transfer-failed" {
							return 0, 0, errors.New(secret)
						}
					}
					return execute(ctx, argv, stdin, stdout, stderr)
				}
				var err error
				if verify {
					err = d.Verify(ctx, f.cfg, VerifyOptions{Path: checkout, HostName: f.host.Name, Command: []string{secret}, Timing: timing})
				} else {
					err = d.Run(ctx, f.cfg, RunOptions{Path: checkout, HostName: f.host.Name, Command: []string{secret}, Timing: timing})
				}
				var deferred *Deferred
				if errors.As(err, &deferred) != (scenario.outcome == "deferred") {
					t.Fatalf("unexpected deferral result: %v", err)
				}
				if (err == nil) != (scenario.outcome == "succeeded" || scenario.outcome == "cleanup_failed") {
					t.Fatalf("unexpected command result: %v", err)
				}
				if scenario.exit != 0 {
					var exit *ExitCode
					if !errors.As(err, &exit) || exit.Code != scenario.exit {
						t.Fatalf("exit = %v, want %d", err, scenario.exit)
					}
				}

				timing.Finish(ctx, &f.errOut, err)
				timing.Finish(ctx, &f.errOut, err)
				if got := bytes.Count(f.errOut.Bytes(), []byte(`"schema":"dot.remote.timings/v1"`)); got != 1 {
					t.Fatalf("emitted %d timing records: %s", got, f.errOut.String())
				}
				_, line, _ := strings.Cut(f.errOut.String(), "\n{\"schema\":")
				jsonLine := `{"schema":` + strings.TrimSpace(line)
				for _, value := range []string{secret, checkout, f.host.SSH} {
					if value != "" && strings.Contains(jsonLine, value) {
						t.Fatalf("timing record leaks %q: %s", value, jsonLine)
					}
				}
				var record timingRecord
				if err := json.Unmarshal([]byte(jsonLine), &record); err != nil {
					t.Fatalf("decode timing record: %v", err)
				}
				if record.Operation != operation || record.Outcome != scenario.outcome || len(record.PhasesMillis) != 11 {
					t.Fatalf("unexpected timing record: %s", jsonLine)
				}
				wantPhases := []timingPhase{phasePathWait}
				if scenario.stopAfter != phasePathWait {
					wantPhases = append(wantPhases, phaseHostWait, phaseCleanup)
				}
				if scenario.stopAfter != phasePathWait && scenario.stopAfter != phaseHostWait {
					wantPhases = append(wantPhases, phaseLoad, phaseReadiness)
					if verify {
						wantPhases = append(wantPhases, phaseSnapshot, phasePush)
					} else {
						wantPhases = append(wantPhases, phaseListing, phaseSync)
					}
					if scenario.stopAfter != phasePush {
						wantPhases = append(wantPhases, phaseExecution)
					}
					cleanup := record.PhasesMillis[phaseCleanup]
					if cleanupCalls != 1 || cleanup == nil || *cleanup < 17 {
						t.Fatalf("missing teardown: %d cleanup calls, record %s", cleanupCalls, jsonLine)
					}
				}
				var sum int64
				for phase, ms := range record.PhasesMillis {
					if (ms != nil) != slices.Contains(wantPhases, phase) {
						t.Errorf("unexpected %s phase in %s", phase, jsonLine)
					}
					if ms != nil {
						if *ms < 0 {
							t.Errorf("negative %s duration: %d", phase, *ms)
						}
						sum += *ms
					}
				}
				wantFailures := 0
				if scenario.name == "cleanup-failed" {
					wantFailures = 1
				}
				if record.TotalMillis < sum || record.CleanupFailures != wantFailures {
					t.Fatalf("timing total or cleanup count does not match: %s", jsonLine)
				}
			})
		}
	}
}

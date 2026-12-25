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
	"strings"
	"syscall"
	"testing"
	"time"
)

// evidenceFixture is a run or verify fixture whose host resolves an image, so
// every launch carries the same plan ID.
type evidenceFixture struct {
	*runFixture
	d         Deps
	operation string
	checkout  string
}

func newEvidenceFixture(t *testing.T, operation string) *evidenceFixture {
	t.Helper()
	e := &evidenceFixture{operation: operation}
	if operation == "verify" {
		e.runFixture, e.checkout = verifyFixture(t)
		e.cfg.Projects[0].Base = "main"
		e.d = e.verifyDeps()
	} else {
		e.runFixture = newRunFixture(t)
		e.checkout = e.runFixture.checkout
		e.d = e.deps()
	}
	e.host.SSH = "fixture@internal.invalid"
	e.cfg.Hosts[e.host.Name] = e.host
	execute := e.d.Exec
	e.d.Exec = func(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, syscall.Signal, error) {
		if strings.Contains(argv[len(argv)-1], "image inspect --format") {
			_, _ = fmt.Fprintln(stdout, "sha256:"+strings.Repeat("a", 64), "linux/amd64")
			return 0, 0, nil
		}
		return execute(ctx, argv, stdin, stdout, stderr)
	}
	return e
}

func (e *evidenceFixture) launch(options LaunchOptions, command ...string) error {
	options.Receipt, options.Version = true, "dev (none)"
	if e.operation == "verify" {
		return e.d.Verify(e.t.Context(), e.cfg, VerifyOptions{Path: e.checkout, HostName: e.host.Name, Command: command, Launch: options})
	}
	return e.d.Run(e.t.Context(), e.cfg, RunOptions{Path: e.checkout, HostName: e.host.Name, Command: command, Launch: options})
}

func (e *evidenceFixture) evidenceDir() string { return filepath.Join(e.root, "remote-evidence") }

// lastLines returns the receipt and the correlation line of the last launch.
func (e *evidenceFixture) lastLines() (LaunchReceipt, correlationLine) {
	e.t.Helper()
	lines := strings.Split(strings.TrimSpace(e.errOut.String()), "\n")
	var receipt LaunchReceipt
	var line correlationLine
	if len(lines) < 2 || json.Unmarshal([]byte(lines[len(lines)-2]), &receipt) != nil ||
		json.Unmarshal([]byte(lines[len(lines)-1]), &line) != nil ||
		receipt.Schema != launchReceiptSchema || line.Schema != correlationSchema {
		e.t.Fatalf("want a receipt and then a correlation line, got %s", e.errOut.String())
	}
	return receipt, line
}

func wantExit(t *testing.T, err error, code int, texts ...string) {
	t.Helper()
	got := 1
	var coded interface{ ExitCode() int }
	if errors.As(err, &coded) {
		got = coded.ExitCode()
	}
	if err == nil || got != code {
		t.Fatalf("error = %v (exit %d), want exit %d", err, got, code)
	}
	for _, text := range texts {
		if !strings.Contains(err.Error(), text) {
			t.Fatalf("error = %q, want %q in it", err, text)
		}
	}
}

func TestCommandIdentityKeepsArgumentBoundariesAndMode(t *testing.T) {
	seen := map[string]string{}
	for _, tc := range []struct {
		operation string
		command   []string
	}{
		{"run", []string{"a b"}},
		{"run", []string{"a", "b"}},
		{"run", []string{"a", "b", ""}},
		{"run", []string{"ab", ""}},
		{"run", []string{"'a' 'b'"}},
		{"run", []string{"a", "\xff"}},
		{"run", []string{"a", "\xfe"}},
		{"run", nil},
		{"verify", []string{"a", "b"}},
	} {
		name := fmt.Sprintf("%s %q", tc.operation, tc.command)
		id := commandIdentity(tc.operation, tc.command)
		if other, ok := seen[id]; ok {
			t.Errorf("%s and %s have one identity", name, other)
		}
		if id != commandIdentity(tc.operation, tc.command) {
			t.Errorf("%s has two identities", name)
		}
		seen[id] = name
	}
}

func TestEvidenceBindsOneReceiptToOneCommand(t *testing.T) {
	for _, operation := range []string{"run", "verify"} {
		t.Run(operation, func(t *testing.T) {
			e := newEvidenceFixture(t, operation)
			const sensitive = "synthetic-sensitive-argument"
			passing, failing := []string{"check", sensitive}, []string{"other", sensitive}

			// Control: without --correlate the two receipts name one plan and
			// nothing in them, or on disk, tells the commands apart.
			if err := e.launch(LaunchOptions{}, passing...); err != nil {
				t.Fatalf("launch: %v\n%s", err, e.errOut.String())
			}
			if strings.Contains(e.errOut.String(), correlationSchema) {
				t.Fatalf("a launch without --correlate printed a correlation line: %s", e.errOut.String())
			}
			if _, err := os.Stat(e.evidenceDir()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a launch without --correlate kept evidence: %v", err)
			}

			e.errOut.Reset()
			if err := e.launch(LaunchOptions{Correlate: "ci:42"}, passing...); err != nil {
				t.Fatalf("launch: %v\n%s", err, e.errOut.String())
			}
			receipt, passed := e.lastLines()
			public := e.errOut.String()
			e.errOut.Reset()
			e.exec.exit = 7
			wantExit(t, e.launch(LaunchOptions{Correlate: "ci:43"}, failing...), 7)
			_, failed := e.lastLines()
			public += e.errOut.String()

			if passed.Correlation != "ci:42" || passed.Operation != operation || passed.State != "passed" ||
				passed.Exit == nil || *passed.Exit != 0 || passed.PlanID == nil || *passed.PlanID != *receipt.PlanID {
				t.Fatalf("unexpected correlation line: %+v", passed)
			}
			if failed.State != "failed" || failed.Exit == nil || *failed.Exit != 7 ||
				*failed.PlanID != *passed.PlanID || failed.Handle == passed.Handle {
				t.Fatalf("want one plan, two handles and exit 7: %+v, %+v", passed, failed)
			}
			for _, private := range []string{sensitive, commandIdentity(operation, passing), commandIdentity(operation, failing)} {
				for _, line := range strings.Split(public, "\n") {
					if strings.HasPrefix(line, "{") && strings.Contains(line, private) {
						t.Fatalf("public JSON exposed %q: %s", private, line)
					}
				}
			}

			plan := *passed.PlanID
			if err := e.d.CheckEvidence(passed.Handle, operation, plan, passing); err != nil {
				t.Fatalf("matching evidence refused: %v", err)
			}
			wantExit(t, e.d.CheckEvidence(failed.Handle, operation, plan, failing), 1, `"failed"`)
			// Neither receipt stands for the other command.
			wantExit(t, e.d.CheckEvidence(passed.Handle, operation, plan, failing), 78, "different command:")
			wantExit(t, e.d.CheckEvidence(failed.Handle, operation, plan, passing), 78, "different command:")
			// The same words as one shell script are another command.
			wantExit(t, e.d.CheckEvidence(passed.Handle, operation, plan, []string{ShellJoin(passing)}), 78, "different command:")
			other := map[string]string{"run": "verify", "verify": "run"}[operation]
			wantExit(t, e.d.CheckEvidence(passed.Handle, other, plan, passing), 78, "different operation:")
			err := e.d.CheckEvidence(passed.Handle, other, strings.Repeat("0", 64), failing)
			wantExit(t, err, 78, "different operation and plan and command:")
			if strings.Contains(err.Error(), sensitive) || strings.Contains(err.Error(), commandIdentity(operation, passing)) {
				t.Fatalf("a refusal exposed the command: %v", err)
			}
			for _, handle := range []string{strings.Repeat("0", 32), "", "../admission", passed.Handle + "0"} {
				wantExit(t, e.d.CheckEvidence(handle, operation, plan, passing), 1, "no remote evidence")
			}

			dir, err := os.Stat(e.evidenceDir())
			if err != nil || dir.Mode().Perm() != 0o700 {
				t.Fatalf("evidence directory: %v, %v", dir, err)
			}
			name := filepath.Join(e.evidenceDir(), passed.Handle+".json")
			file, err := os.Stat(name)
			if err != nil || file.Mode().Perm() != 0o600 {
				t.Fatalf("evidence file: %v, %v", file, err)
			}
			data, err := os.ReadFile(name)
			if err != nil || strings.Contains(string(data), sensitive) || strings.Contains(string(data), e.host.SSH) {
				t.Fatalf("the record holds an argument or the destination: %v, %s", err, data)
			}
		})
	}
}

func TestVerifyEvidenceCoversTheProjectCommand(t *testing.T) {
	e := newEvidenceFixture(t, "verify")
	if err := e.launch(LaunchOptions{Correlate: "default"}); err != nil {
		t.Fatalf("launch: %v\n%s", err, e.errOut.String())
	}
	_, line := e.lastLines()
	if err := e.d.CheckEvidence(line.Handle, "verify", *line.PlanID, []string{"scripts/check.sh"}); err != nil {
		t.Fatal(err)
	}
	wantExit(t, e.d.CheckEvidence(line.Handle, "verify", *line.PlanID, nil), 78, "different command:")
}

// Every state of the receipt table reaches the record as it is, and only
// "passed" with a plan is a pass.
func TestOnlyAPassedReceiptIsPassingEvidence(t *testing.T) {
	plan := strings.Repeat("a", 64)
	command := []string{"make", "test"}
	image := "sha256:" + plan
	for _, tc := range []struct {
		name     string
		planned  bool
		finished bool
		exec     func(a *launchAttempt, d Deps)
		err      error
		state    string
	}{
		{name: "clean", planned: true, finished: true, state: "passed",
			exec: func(a *launchAttempt, d Deps) { a.observe(d, image, 0, 0, nil) }},
		{name: "clean without a plan", finished: true, state: "passed",
			exec: func(a *launchAttempt, d Deps) { a.observe(d, image, 0, 0, nil) }},
		{name: launchCancelledState, planned: true, finished: true, state: launchCancelledState, err: context.Canceled,
			exec: func(a *launchAttempt, d Deps) { a.observe(d, image, 0, 0, context.Canceled) }},
		{name: "lost", planned: true, finished: true, state: "lost", err: errors.New("lost"),
			exec: func(a *launchAttempt, d Deps) { a.observe(d, image, 255, 0, nil) }},
		{name: "deferred", planned: true, finished: true, state: "deferred", err: deferFor("fixture", "busy", time.Minute)},
		{name: "refused", planned: true, finished: true, state: "failed", err: &PlanMismatch{}},
		{name: "killed", planned: true, state: evidencePending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunFixture(t)
			var stderr bytes.Buffer
			d := f.deps()
			d.Err = &stderr
			attempt := startLaunch("run", LaunchOptions{Receipt: true})
			if tc.planned {
				attempt.resolved(LaunchPlan{PlanID: plan, Image: image})
			}
			if err := attempt.correlate(d, "id", command); err != nil {
				t.Fatal(err)
			}
			if tc.exec != nil {
				attempt.startExecution(d)
				tc.exec(attempt, d)
			}
			if tc.finished {
				attempt.finish(context.Background(), d, tc.err)
			}
			record, err := d.readEvidence(attempt.evidence.Handle)
			if err != nil || record.State != tc.state {
				t.Fatalf("record = %+v, %v, want state %q", record, err, tc.state)
			}
			if got := strings.Contains(stderr.String(), correlationSchema); got != tc.finished {
				t.Fatalf("correlation line printed = %v, want %v: %s", got, tc.finished, stderr.String())
			}
			err = d.CheckEvidence(attempt.evidence.Handle, "run", plan, command)
			if tc.name == "clean" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			wantExit(t, err, 1)
		})
	}
}

func TestEvidenceWriteFailures(t *testing.T) {
	t.Run("the first write refuses the launch", func(t *testing.T) {
		e := newEvidenceFixture(t, "run")
		if err := os.WriteFile(e.evidenceDir(), []byte("in the way"), 0o600); err != nil {
			t.Fatal(err)
		}
		wantExit(t, e.launch(LaunchOptions{Correlate: "id"}, "check"), 1, "nothing was launched", "--correlate")
		if len(e.exec.calls) != 0 {
			t.Fatalf("a launch without evidence reached the host: %v", e.exec.calls)
		}
		if strings.Contains(e.errOut.String(), correlationSchema) {
			t.Fatalf("a refused launch printed a correlation line: %s", e.errOut.String())
		}
	})
	t.Run("a failed update stays unknown and keeps the exit", func(t *testing.T) {
		e := newEvidenceFixture(t, "run")
		execute := e.d.Exec
		var handle string
		moved := e.evidenceDir() + ".moved"
		e.d.Exec = func(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, syscall.Signal, error) {
			if entries, err := os.ReadDir(e.evidenceDir()); err == nil && len(entries) == 1 {
				handle = strings.TrimSuffix(entries[0].Name(), ".json")
				if err := os.Rename(e.evidenceDir(), moved); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(e.evidenceDir(), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			return execute(ctx, argv, stdin, stdout, stderr)
		}
		e.exec.exit = 7
		wantExit(t, e.launch(LaunchOptions{Correlate: "id"}, "check"), 7)
		if handle == "" {
			t.Fatal("no pending record existed before the first remote call")
		}
		if out := e.errOut.String(); strings.Contains(out, correlationSchema) || !strings.Contains(out, launchReceiptSchema) ||
			!strings.Contains(out, "stays unknown") {
			t.Fatalf("want a receipt, a warning and no correlation line: %s", out)
		}
		if err := errors.Join(os.Remove(e.evidenceDir()), os.Rename(moved, e.evidenceDir())); err != nil {
			t.Fatal(err)
		}
		record, err := e.d.readEvidence(handle)
		if err != nil || record.State != evidencePending {
			t.Fatalf("record = %+v, %v", record, err)
		}
	})
}

func TestInvalidEvidenceRecordIsRefused(t *testing.T) {
	f := newRunFixture(t)
	d := f.deps()
	handle := strings.Repeat("a", 32)
	record := evidenceRecord{Schema: "dot.remote.evidence/v2", Handle: handle, State: "passed"}
	if err := d.writeEvidence(record); err != nil {
		t.Fatal(err)
	}
	wantExit(t, d.CheckEvidence(handle, "run", strings.Repeat("a", 64), nil), 1, "is not valid")
	record.Schema, record.Handle = evidenceSchema, strings.Repeat("b", 32)
	data, _ := json.Marshal(record)
	if err := os.WriteFile(filepath.Join(f.root, "remote-evidence", handle+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	wantExit(t, d.CheckEvidence(handle, "run", strings.Repeat("a", 64), nil), 1, "is not valid")
}

func TestOldEvidenceIsDeletedByTheNextRecord(t *testing.T) {
	f := newRunFixture(t)
	d := f.deps()
	write := func() string {
		attempt := startLaunch("run", LaunchOptions{Receipt: true})
		if err := attempt.correlate(d, "id", []string{"check"}); err != nil {
			t.Fatal(err)
		}
		return attempt.evidence.Handle
	}
	old, recent := write(), write()
	for handle, age := range map[string]time.Duration{old: evidenceMaxAge + time.Hour, recent: evidenceMaxAge - time.Hour} {
		stamp := time.Now().Add(-age)
		if err := os.Chtimes(filepath.Join(f.root, "remote-evidence", handle+".json"), stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	write()
	if _, err := d.readEvidence(old); err == nil {
		t.Error("a record older than the limit was kept")
	}
	if _, err := d.readEvidence(recent); err != nil {
		t.Errorf("a record within the limit was deleted: %v", err)
	}
}

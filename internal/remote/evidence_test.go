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

	"github.com/STAIxBWLB/dotfiles/internal/admission"
	"github.com/STAIxBWLB/dotfiles/internal/config"
	"github.com/STAIxBWLB/dotfiles/internal/exec"
)

// evidenceFixture is a run or verify fixture whose host resolves an image, so
// every launch carries the same plan ID.
type evidenceFixture struct {
	*runFixture
	d         Deps
	operation string
	checkout  string
	hostName  string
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
	e.hostName = e.host.Name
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
		return e.d.Verify(e.t.Context(), e.cfg, VerifyOptions{Path: e.checkout, HostName: e.hostName, Command: command, Launch: options})
	}
	return e.d.Run(e.t.Context(), e.cfg, RunOptions{Path: e.checkout, HostName: e.hostName, Command: command, Launch: options})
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

func TestAPlanMismatchKeepsItsExitAndLeavesFailedEvidence(t *testing.T) {
	for _, operation := range []string{"run", "verify"} {
		t.Run(operation, func(t *testing.T) {
			e := newEvidenceFixture(t, operation)
			err := e.launch(LaunchOptions{Correlate: "id", Expect: strings.Repeat("0", 64)}, "check")
			wantExit(t, err, planMismatchExit)
			receipt, line := e.lastLines()
			if receipt.State != "failed" || receipt.Started != nil || line.State != "failed" {
				t.Fatalf("receipt = %+v, line = %+v", receipt, line)
			}
			wantExit(t, e.d.CheckEvidence(line.Handle, operation, *line.PlanID, []string{"check"}), 1, `"failed"`)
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
	for _, operation := range []string{"run", "verify"} {
		for _, pool := range []bool{false, true} {
			for _, expected := range []bool{false, true} {
				t.Run(fmt.Sprintf("the first write refuses the launch/%s pool=%v expected=%v", operation, pool, expected), func(t *testing.T) {
					e := newEvidenceFixture(t, operation)
					options := LaunchOptions{Correlate: "id"}
					if expected {
						if err := e.launch(options, "check"); err != nil {
							t.Fatalf("launch: %v\n%s", err, e.errOut.String())
						}
						_, line := e.lastLines()
						options.Expect = *line.PlanID
						if err := os.RemoveAll(e.evidenceDir()); err != nil {
							t.Fatal(err)
						}
					}
					// Count every remote call, the fixture's own image answer included.
					calls := 0
					execute := e.d.Exec
					e.d.Exec = func(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, syscall.Signal, error) {
						calls++
						return execute(ctx, argv, stdin, stdout, stderr)
					}
					if pool {
						e.cfg.Default, e.hostName = "", ""
						e.cfg.Pool = &config.UserRemotePool{Hosts: []string{e.host.Name}}
						if len(e.cfg.PoolHosts(e.hostName, e.checkout)) != 1 {
							t.Fatal("the launch does not use the pool")
						}
					}
					e.errOut.Reset()
					if err := os.WriteFile(e.evidenceDir(), []byte("in the way"), 0o600); err != nil {
						t.Fatal(err)
					}
					wantExit(t, e.launch(options, "check"), 1, "nothing was launched", "--correlate")
					if calls != 0 {
						t.Fatalf("a launch without evidence made %d remote calls", calls)
					}
					if strings.Contains(e.errOut.String(), correlationSchema) {
						t.Fatalf("a refused launch printed a correlation line: %s", e.errOut.String())
					}
				})
			}
		}
	}
	t.Run("a linked directory is refused and left alone", func(t *testing.T) {
		e := newEvidenceFixture(t, "run")
		elsewhere := t.TempDir()
		kept := filepath.Join(elsewhere, strings.Repeat("a", 32)+".json")
		old := time.Now().Add(-2 * evidenceMaxAge)
		if err := errors.Join(os.WriteFile(kept, nil, 0o600), os.Chtimes(kept, old, old),
			os.Chmod(elsewhere, 0o755), os.Symlink(elsewhere, e.evidenceDir())); err != nil {
			t.Fatal(err)
		}
		wantExit(t, e.launch(LaunchOptions{Correlate: "id"}, "check"), 1, "nothing was launched", "move it away")
		wantExit(t, e.d.CheckEvidence(strings.Repeat("a", 32), "run", strings.Repeat("a", 64), nil), 1, "move it away")
		info, err := os.Stat(elsewhere)
		if err != nil || info.Mode().Perm() != 0o755 {
			t.Fatalf("the link's target changed: %v, %v", info, err)
		}
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("a file behind the link was deleted: %v", err)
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

func TestPassedEvidenceNeedsAStartedCommandThatExitedZero(t *testing.T) {
	d := newRunFixture(t).deps()
	handle, plan := strings.Repeat("a", 32), strings.Repeat("a", 64)
	now, zero, seven := time.Now(), 0, 7
	for _, tc := range []struct {
		name    string
		exit    *int
		started *time.Time
		ok      bool
	}{
		{"clean", &zero, &now, true},
		{"failed command", &seven, &now, false},
		{"no exit", nil, &now, false},
		{"never started", &zero, nil, false},
	} {
		record := evidenceRecord{Schema: evidenceSchema, Handle: handle, Operation: "run", PlanID: &plan,
			Command: commandIdentity("run", []string{"check"}), State: "passed", Exit: tc.exit, Started: tc.started}
		if err := d.writeEvidence(record); err != nil {
			t.Fatal(err)
		}
		err := d.CheckEvidence(handle, "run", plan, []string{"check"})
		if tc.ok {
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}
			continue
		}
		wantExit(t, err, 1, "is not valid")
	}
}

// A source that holds the evidence directory, or lies inside it, would send the
// records to the host. It is refused before the host is contacted, whether or
// not this launch keeps a record.
func TestSourceWithEvidenceIsRefused(t *testing.T) {
	for _, operation := range []string{"run", "verify"} {
		for _, correlate := range []string{"", "ci:42"} {
			for _, source := range []string{"equal", "above", "inside", "evidence behind a link"} {
				t.Run(operation+" "+correlate+" "+source, func(t *testing.T) {
					e := newEvidenceFixture(t, operation)
					state := filepath.Join(e.root, "state")
					e.d.Store = admission.NewStore(filepath.Join(state, "admission"), exec.NewProbeRunner())
					evidence := filepath.Join(state, "remote-evidence")
					switch source {
					case "equal":
						e.checkout = newRepo(t, state, "remote-evidence")
					case "above":
						// The evidence directory does not exist yet.
						e.checkout = newRepo(t, e.root, "state")
					case "inside":
						e.checkout = newRepo(t, evidence, "nested")
					case "evidence behind a link":
						e.checkout = newRepo(t, e.root, "linked")
						if err := errors.Join(os.MkdirAll(state, 0o755), os.Symlink(e.checkout, evidence)); err != nil {
							t.Fatal(err)
						}
					}
					e.exec.calls = nil
					wantExit(t, e.launch(LaunchOptions{Correlate: correlate}, "check"), 1, e.checkout, evidence, "pass a checkout outside it")
					if len(e.exec.calls) != 0 {
						t.Errorf("a refused source reached the host: %v", e.exec.calls)
					}
				})
			}
		}
	}
}

func TestEvidenceGuardAllowsOtherSources(t *testing.T) {
	f := newRunFixture(t)
	d := f.deps()
	if err := d.refuseEvidenceSource(newRepo(t, f.root, "remote-evidence-old")); err != nil {
		t.Errorf("a sibling with a longer name was refused: %v", err)
	}
	// Without a state directory there are no records to protect.
	d.Store, d.StoreErr = nil, errors.New("no home directory")
	if err := d.refuseEvidenceSource(f.root); err != nil {
		t.Errorf("a source was refused without a state directory: %v", err)
	}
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
	stamp := time.Now().Add(-evidenceMaxAge - time.Hour)
	other, leftover := filepath.Join(f.root, "remote-evidence", "notes.json"), filepath.Join(f.root, "remote-evidence", ".dot-write-1")
	// Each of these only looks like a file dot wrote: by its name, or by its
	// name and a record that belongs to another name.
	kept := []string{other}
	for _, name := range []string{".dot-write-notes", ".dot-write-0001", strings.Repeat("a", 32) + ".json", strings.Repeat("b", 32) + ".json", strings.Repeat("c", 32) + ".json"} {
		kept = append(kept, filepath.Join(f.root, "remote-evidence", name))
	}
	record, err := os.ReadFile(filepath.Join(f.root, "remote-evidence", old+".json"))
	if err != nil {
		t.Fatal(err)
	}
	contents := map[string][]byte{
		kept[3]: []byte(`{"note":"mine"}`),
		kept[4]: record,
		kept[5]: bytes.Repeat([]byte(" "), maxEvidenceSize+1),
	}
	for _, name := range append([]string{leftover}, kept...) {
		if err := errors.Join(os.WriteFile(name, contents[name], 0o600), os.Chtimes(name, stamp, stamp)); err != nil {
			t.Fatal(err)
		}
	}
	write()
	for _, name := range kept {
		if _, err := os.Stat(name); err != nil {
			t.Errorf("a file dot did not write was deleted: %v", err)
		}
	}
	if _, err := os.Stat(leftover); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an old temporary file was kept: %v", err)
	}
	if _, err := d.readEvidence(old); err == nil {
		t.Error("a record older than the limit was kept")
	}
	if _, err := d.readEvidence(recent); err != nil {
		t.Errorf("a record within the limit was deleted: %v", err)
	}
}

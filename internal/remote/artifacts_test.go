package remote

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
)

func TestInputBudgetBoundaries(t *testing.T) {
	budget := inputBudget{options: InputOptions{MaxBytes: 10}}
	if err := budget.add("ordinary", 10); err != nil {
		t.Fatal(err)
	}
	if err := budget.add("name\nwith newline", 1); err == nil || !strings.Contains(err.Error(), `"name\nwith newline"`) {
		t.Fatalf("over-limit diagnostic = %v", err)
	}
	budget.options.AllowLarge = true
	if err := budget.add("override", 1); err != nil {
		t.Fatal(err)
	}
	budget.total = math.MaxInt64
	if err := budget.add("overflow", 1); err == nil {
		t.Fatal("override allowed arithmetic overflow")
	}
}

func TestInputBudgetRefusesBeforeRemoteMutation(t *testing.T) {
	f, repo := verifyFixture(t)
	for _, verify := range []bool{false, true} {
		d := f.verifyDeps()
		f.exec.calls = nil
		opts := InputOptions{MaxBytes: 1}
		var err error
		if verify {
			before := gitRun(t, repo, "count-objects", "-v")
			err = d.Verify(t.Context(), f.cfg, VerifyOptions{Path: repo, HostName: f.host.Name, Dirty: true, Inputs: opts})
			if after := gitRun(t, repo, "count-objects", "-v"); after != before {
				t.Fatalf("preflight created objects: before %q, after %q", before, after)
			}
		} else {
			err = d.Run(t.Context(), f.cfg, RunOptions{Path: repo, HostName: f.host.Name, Command: []string{"true"}, Inputs: opts})
		}
		if err == nil || !strings.Contains(err.Error(), "exceeds --max-input-bytes") {
			t.Fatalf("verify=%t: over-limit preflight = %v", verify, err)
		}
		for _, argv := range f.exec.calls {
			last := argv[len(argv)-1]
			if hasArg(argv, "push") || strings.Contains(last, "ps -a") || strings.Contains(last, "tar -xpf") || strings.Contains(last, "mkdir") {
				t.Fatalf("verify=%t: preflight touched a remote payload: %v", verify, argv)
			}
		}
	}
}

func TestArtifactSelectionHonorsExtraExcludes(t *testing.T) {
	rsync := newSyncFixture(t).rsync
	f, repo := verifyFixture(t)
	d := f.verifyDeps()
	d.LocalRsync = rsync
	f.cfg.Default = f.host.Name
	f.cfg.ExcludeExtra = []string{"/target/private/", "target/**/*.secret", "/target/.env.example"}
	fake := d.Exec
	d.Exec = func(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, syscall.Signal, error) {
		if argv[0] == rsync {
			return (Deps{}).ex()(ctx, argv, stdin, stdout, stderr)
		}
		return fake(ctx, argv, stdin, stdout, stderr)
	}
	for _, rel := range []string{"target/private/fixture", "target/deep/report.secret", "target/.env.example", "target/public/fixture"} {
		write(t, filepath.Join(repo, filepath.FromSlash(rel)), "fixture")
	}
	before := gitRun(t, repo, "count-objects", "-v")
	for _, verify := range []bool{false, true} {
		for _, dryRun := range []bool{true, false} {
			for _, rel := range []string{"target/private/fixture", "target/deep/report.secret", "target/.env.example", "target/public/fixture"} {
				allowed := strings.HasPrefix(rel, "target/public/")
				if allowed && !dryRun {
					continue
				}
				options := InputOptions{Artifacts: []string{rel}, AllowLarge: true}
				var err error
				if verify {
					err = d.Verify(t.Context(), f.cfg, VerifyOptions{Path: repo, Dirty: true, DryRun: dryRun, Inputs: options})
				} else {
					err = d.Run(t.Context(), f.cfg, RunOptions{Path: repo, DryRun: dryRun, Inputs: options})
				}
				if allowed {
					if err != nil {
						t.Errorf("verify=%t: public artifact refused: %v", verify, err)
					}
				} else if err == nil || !strings.Contains(err.Error(), "remote.exclude_extra") {
					t.Errorf("verify=%t dry-run=%t: excluded artifact %q returned %v", verify, dryRun, rel, err)
				}
			}
		}
	}
	if after := gitRun(t, repo, "count-objects", "-v"); after != before {
		t.Fatalf("refusing an artifact created Git objects: before %q, after %q", before, after)
	}
	for _, argv := range f.exec.calls {
		if !strings.Contains(argv[len(argv)-1], "loadavg") {
			t.Fatalf("refusing an artifact reached a remote command: %v", argv)
		}
	}
}

func TestArtifactSelectionIsExplicitAndRejectsUnsafePaths(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "target", "app"), "binary")
	write(t, filepath.Join(root, "target", ".env"), "fixture-secret")
	write(t, filepath.Join(root, "target", "nested", "sentinel"), "not selected")
	write(t, filepath.Join(root, "custom", "CACHEDIR.TAG"), cacheTagSignature)
	write(t, filepath.Join(root, "custom", "report with spaces"), "data")
	for _, rel := range []string{"target/link", "target/linked-dir"} {
		if err := os.Symlink("../custom", filepath.Join(root, rel)); err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.Mkfifo(filepath.Join(root, "target", "pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, paths := range [][]string{
		{"target/.env"}, {"target"}, {"target/link"}, {"target/linked-dir/report with spaces"}, {"target/pipe"},
		{"target/*"}, {"target/../custom/report with spaces"}, {filepath.Join(root, "target/app")},
		{"target/app", "target/app"}, {"target/app", "target/nested/sentinel", "target"},
	} {
		b := inputBudget{options: InputOptions{Artifacts: paths}}
		if _, err := newInputPolicy(root, nil).artifacts(&b); err == nil {
			t.Errorf("unsafe artifact accepted: %q", paths)
		}
	}
	tracked := newInputPolicy(root, []byte("target/app\x00"))
	selected := inputBudget{options: InputOptions{Artifacts: []string{"target/app"}}}
	if _, err := tracked.artifacts(&selected); err == nil || !strings.Contains(err.Error(), "tracked by Git") {
		t.Fatalf("tracked artifact selection = %v", err)
	}
	b := inputBudget{options: InputOptions{MaxBytes: 9, Artifacts: []string{"target/app", "custom/report with spaces"}}}
	policy := newInputPolicy(root, nil)
	if _, err := policy.artifacts(&b); err == nil {
		t.Fatal("artifact sizes did not share the byte limit")
	}
	b = inputBudget{options: InputOptions{MaxBytes: 10, Artifacts: b.options.Artifacts}}
	chosen, err := policy.artifacts(&b)
	if err != nil || len(chosen) != 2 || b.total != 10 {
		t.Fatalf("artifact selection: %v, %d bytes, %v", chosen, b.total, err)
	}
}

type artifactRemoteFixture struct {
	t      *testing.T
	root   string
	dir    string
	fail   string
	staged int
	clean  int
}

func (f *artifactRemoteFixture) transfer(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, syscall.Signal, error) {
	script := argv[len(argv)-1]
	if strings.Contains(script, "tar -xpf") {
		f.staged++
		m := regexp.MustCompile(`\.dot-artifacts-[0-9a-f]{32}`).FindString(script)
		f.dir = filepath.Join(f.root, m)
		switch f.fail {
		case "broken":
			stdin = strings.NewReader("truncated archive")
		case "digest":
			script = strings.Replace(script, "hash=$(sha256sum", "hash=$(echo bad; sha256sum", 1)
		case "cancel":
			return 0, syscall.SIGINT, nil
		}
	} else if strings.HasPrefix(script, "rm -rf -- ") {
		f.clean++
	} else {
		f.t.Fatalf("unexpected fixture command: %s", script)
	}
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script)
	cmd.Env = append(os.Environ(), "HOME="+f.root)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	err := cmd.Run()
	var status *exec.ExitError
	if errors.As(err, &status) {
		return status.ExitCode(), 0, nil
	}
	return 0, 0, err
}

func TestArtifactTransferChecksBytesAndCleansFailures(t *testing.T) {
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("the transfer fixture needs sha256sum")
	}
	repo := t.TempDir()
	write(t, filepath.Join(repo, "target", "app"), "portable-test-exe")
	if err := os.Chmod(filepath.Join(repo, "target", "app"), 0755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(repo, "target", "sentinel"), "must stay home")
	p := newInputPolicy(repo, nil)
	b := inputBudget{options: InputOptions{Artifacts: []string{"target/app"}}}
	files, err := p.artifacts(&b)
	if err != nil {
		t.Fatal(err)
	}
	for _, fail := range []string{"", "broken", "digest", "cancel"} {
		t.Run(fail, func(t *testing.T) {
			f := &artifactRemoteFixture{t: t, root: t.TempDir(), fail: fail}
			d := Deps{Exec: f.transfer}
			mount, cleanup, err := d.stageArtifacts(t.Context(), testHost(), repo, files, nil)
			if fail == "" {
				if err != nil || mount.single != "/dot-artifacts/target/app" {
					t.Fatalf("transfer = %+v, %v", mount, err)
				}
				name := filepath.Join(f.dir, "target", "app")
				contents, err := os.ReadFile(name)
				if err != nil || string(contents) != "portable-test-exe" {
					t.Fatalf("staged contents = %q, %v", contents, err)
				}
				info, err := os.Stat(name)
				if err != nil || info.Mode().Perm() != 0755 {
					t.Fatalf("staged executable mode = %v, %v", info, err)
				}
				if _, err := os.Stat(filepath.Join(f.dir, "target", "sentinel")); !os.IsNotExist(err) {
					t.Fatalf("unselected artifact reached the remote: %v", err)
				}
				cleanup()
			} else if err == nil || mount.dir != "" {
				t.Fatalf("failed transfer = %+v, %v", mount, err)
			}
			if _, err := os.Stat(f.dir); !os.IsNotExist(err) || f.clean != 1 {
				t.Fatalf("transfer cleanup = %d, %v", f.clean, err)
			}
		})
	}
	if err := os.Remove(filepath.Join(repo, "target", "app")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sentinel", filepath.Join(repo, "target", "app")); err != nil {
		t.Fatal(err)
	}
	f := &artifactRemoteFixture{t: t, root: t.TempDir()}
	if _, _, err := (Deps{Exec: f.transfer}).stageArtifacts(t.Context(), testHost(), repo, files, nil); err == nil || f.staged != 0 {
		t.Fatalf("symlink swap reached the transport: %v, %d", err, f.staged)
	}
}

func TestRemoteArtifactsReachOnlyTheSelectedInvocation(t *testing.T) {
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("the transfer fixture needs sha256sum")
	}
	for _, verify := range []bool{false, true} {
		name := map[bool]string{true: "verify", false: "run"}[verify]
		t.Run(name, func(t *testing.T) {
			f, repo := verifyFixture(t)
			d := f.verifyDeps()
			write(t, filepath.Join(repo, "target", "app with spaces"), "payload")
			write(t, filepath.Join(repo, "target", "second"), "second")
			write(t, filepath.Join(repo, "target", "sentinel"), "leave this here")
			write(t, filepath.Join(repo, ".git", "info", "exclude"), "target/\n")
			if err := os.Chmod(filepath.Join(repo, "target", "app with spaces"), 0755); err != nil {
				t.Fatal(err)
			}
			remote := &artifactRemoteFixture{t: t, root: t.TempDir()}
			var dispatched []string
			base := d.Exec
			d.Exec = func(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, syscall.Signal, error) {
				last := argv[len(argv)-1]
				if strings.Contains(last, "tar -xpf") || strings.HasPrefix(last, `rm -rf -- "${HOME:?}"/'`+artifactPrefix) {
					return remote.transfer(ctx, argv, stdin, stdout, stderr)
				}
				if argv[0] == "ssh" && strings.Contains(last, "docker run --rm") && strings.Contains(last, "fixture-consumer") {
					dispatched = append(dispatched, last)
					got, err := io.ReadAll(stdin)
					if err != nil || string(got) != "command stdin" {
						t.Fatalf("command stdin = %q, %v", got, err)
					}
					if strings.Contains(last, "DOT_ARTIFACT_DIR=") {
						selected := filepath.Join(remote.dir, "target", "app with spaces")
						contents, err := os.ReadFile(selected)
						if err != nil || string(contents) != "payload" {
							t.Fatalf("container artifact = %q, %v", contents, err)
						}
						info, err := os.Stat(selected)
						if err != nil || info.Mode().Perm() != 0755 {
							t.Fatalf("container artifact mode = %v, %v", info, err)
						}
						if _, err := os.Stat(filepath.Join(remote.dir, "target", "sentinel")); !os.IsNotExist(err) {
							t.Fatalf("container received the unselected sentinel: %v", err)
						}
						return 7, 0, nil
					}
					return 0, 0, nil
				}
				return base(ctx, argv, stdin, stdout, stderr)
			}
			invoke := func(opts InputOptions) error {
				d.In = strings.NewReader("command stdin")
				if verify {
					return d.Verify(t.Context(), f.cfg, VerifyOptions{Path: repo, HostName: f.host.Name, Dirty: true, Command: []string{"fixture-consumer"}, Inputs: opts})
				}
				return d.Run(t.Context(), f.cfg, RunOptions{Path: repo, HostName: f.host.Name, Command: []string{"fixture-consumer"}, Inputs: opts})
			}
			for _, names := range [][]string{{"target/app with spaces"}, {"target/app with spaces", "target/second"}} {
				err := invoke(InputOptions{Artifacts: names})
				var status *ExitCode
				if !errors.As(err, &status) || status.Code != 7 {
					t.Fatalf("remote command exit = %v", err)
				}
			}
			if err := invoke(InputOptions{}); err != nil {
				t.Fatal(err)
			}
			if len(dispatched) != 3 || !strings.Contains(dispatched[0], `"type=bind,src=${HOME:?}/"'`+artifactPrefix) ||
				!strings.Contains(dispatched[0], "DOT_ARTIFACT_DIR=/dot-artifacts") ||
				!strings.Contains(dispatched[0], "DOT_ARTIFACT=/dot-artifacts/target/app with spaces") ||
				!strings.Contains(dispatched[1], "DOT_ARTIFACT=") || strings.Contains(dispatched[2], "DOT_ARTIFACT") ||
				remote.staged != 2 || remote.clean != 2 {
				t.Fatalf("artifact isolation: dispatch %v, staging %d, cleanup %d", dispatched, remote.staged, remote.clean)
			}
			if verify {
				err := d.Verify(t.Context(), f.cfg, VerifyOptions{Path: repo, Inputs: InputOptions{Artifacts: []string{"target/second"}}})
				if err == nil || !strings.Contains(err.Error(), "require verify --dirty") {
					t.Fatalf("clean artifact verify = %v", err)
				}
			}
		})
	}
}

// On a case-insensitive filesystem (macOS by default) a differently cased
// --artifact opened the real file while the case-sensitive rsync filters
// checked the typed spelling, so an excluded file reached staging.
func TestArtifactRefusesCaseVariantSpelling(t *testing.T) {
	probe := t.TempDir()
	write(t, filepath.Join(probe, "Case"), "x")
	if _, err := os.Stat(filepath.Join(probe, "case")); err != nil {
		t.Skip("filesystem is case-sensitive; a case variant cannot open the file")
	}
	rsync := newSyncFixture(t).rsync
	f, repo := verifyFixture(t)
	d := f.verifyDeps()
	d.LocalRsync = rsync
	f.cfg.Default = f.host.Name
	f.cfg.ExcludeExtra = []string{"/target/private/"}
	fake := d.Exec
	d.Exec = func(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, syscall.Signal, error) {
		if argv[0] == rsync {
			return (Deps{}).ex()(ctx, argv, stdin, stdout, stderr)
		}
		return fake(ctx, argv, stdin, stdout, stderr)
	}
	write(t, filepath.Join(repo, "target", "private", "fixture"), "fixture")
	for _, verify := range []bool{false, true} {
		options := InputOptions{Artifacts: []string{"target/PRIVATE/fixture"}, AllowLarge: true}
		var err error
		if verify {
			err = d.Verify(t.Context(), f.cfg, VerifyOptions{Path: repo, Dirty: true, DryRun: true, Inputs: options})
		} else {
			err = d.Run(t.Context(), f.cfg, RunOptions{Path: repo, DryRun: true, Inputs: options})
		}
		if err == nil || !strings.Contains(err.Error(), `"target/private/fixture"`) {
			t.Fatalf("verify=%t: a case variant of an excluded artifact must be refused naming the on-disk spelling, got %v", verify, err)
		}
	}
}

func TestOnDiskSpelling(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "Build", "Out.bin"), "x")
	if got, ok := onDiskSpelling(root, "Build/Out.bin"); !ok || got != "Build/Out.bin" {
		t.Fatalf("exact spelling: %q %v", got, ok)
	}
	if got, ok := onDiskSpelling(root, "build/out.bin"); !ok || got != "Build/Out.bin" {
		t.Fatalf("case variant must resolve to the on-disk name: %q %v", got, ok)
	}
	if _, ok := onDiskSpelling(root, "Build/missing"); ok {
		t.Fatal("a missing file has no spelling")
	}
}

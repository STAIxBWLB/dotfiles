package aieval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRuntimeScript stands in for docker. It keeps containers as
// directories and runs their command on the test's own files: the shell script
// that dot sends, with the shell and tar of this machine. Files in its state
// directory change what it does.
const fakeRuntimeScript = `#!/bin/sh
root='@ROOT@'
printf '%s %s %s\n' "$1" "$2" "$3" >> "$root/calls"
env >> "$root/env"
case $1 in --host=*) shift ;; esac
case "$1 $2" in
"context inspect")
  [ -f "$root/endpoint-fails" ] && exit 1
  cat "$root/$1"
  exit ;;
"image inspect")
  [ -f "$root/image" ] || exit 1
  cat "$root/image"
  exit ;;
"container inspect")
  c=$root/containers/$5
  [ -f "$root/no-view" ] && exit 1
  state=$(cat "$c/state") limits=$(cat "$c/limits")
  if [ -f "$c/started" ]; then
    [ -f "$root/no-state" ] && exit 1
    [ -f "$root/state" ] && state=$(cat "$root/state")
  fi
  [ -f "$root/limits" ] && limits=$(cat "$root/limits")
  printf '{"Mounts":%s,"HostConfig":%s,"State":%s}\n' "$(cat "$root/mounts")" "$limits" "$state"
  exit ;;
esac
case $1 in
version) [ ! -f "$root/stopped" ] ;;
create)
  [ -f "$root/create-fails" ] && { echo "Error response from daemon: $(cat "$root/create-fails") $root" >&2; exit 1; }
  [ -f "$root/create-lost" ] && { echo "unexpected EOF" >&2; exit 1; }
  [ -f "$root/create-late" ] && exec sleep 60
  n=$(($(cat "$root/count") + 1))
  echo "$n" > "$root/count"
  id=$(printf '%064x' "$n")
  c=$root/containers/$id
  mkdir -p "$c/work"
  printf '%s\0' "$@" > "$root/create-$n"
  shift
  while :; do
    case $1 in
    --label=*) echo "${1#--label=}" > "$c/label" ;;
    --memory=*) memory=${1#*=} ;;
    --memory-swap=*) swap=${1#*=} ;;
    --cpus=*) cpus=${1#*=} ;;
    --pids-limit=*) pids=${1#*=} ;;
    --*) ;;
    *) break ;;
    esac
    shift
  done
  shift
  for word do
    printf "'%s' " "$(printf '%s' "$word" | sed "s/'/'\\\\''/g;s#/proc/self/smaps#$root/smaps#")"
  done > "$c/words"
  echo '{"Status":"created","Running":false,"OOMKilled":false,"ExitCode":0}' > "$c/state"
  echo '{"Memory":'$memory',"MemorySwap":'$swap',"NanoCpus":'$cpus'000000000,"PidsLimit":'$pids'}' > "$c/limits"
  [ -f "$root/create-hangs" ] && exec sleep 60
  echo "$id" ;;
start)
  c=$root/containers/$4
  echo $$ > "$c/started"
  [ -f "$root/start-fails" ] && { echo "cannot start $root" >&2; exit 1; }
  echo '{"Status":"running","Running":true,"OOMKilled":false,"ExitCode":0}' > "$c/state"
  cd "$c/work" || exit 1
  eval "set -- $(cat "$c/words")"
  env -i PATH="@PATH@" HOME="$c/work/home" TMPDIR="$c/work/tmp" @SHELL@ "$@"
  rc=$?
  oom=false
  [ -f "$root/oom" ] && oom=true
  [ -f "$root/other-exit" ] && rc=$((rc + 1))
  echo '{"Status":"exited","Running":false,"OOMKilled":'$oom',"ExitCode":'$rc'}' > "$c/state"
  exit "$rc" ;;
kill)
  # Docker waits until the output is taken.
  kill -0 "$(cat "$root/containers/$2/started")" 2>/dev/null && { touch "$root/kill-waits"; exit 1; }
  echo '{"Status":"exited","Running":false,"OOMKilled":false,"ExitCode":137}' > "$root/containers/$2/state" ;;
ps)
  [ -f "$root/ps-hangs" ] && exec sleep 60
  [ -f "$root/ps-fails" ] && exit 1
  for c in "$root"/containers/*; do
    [ -f "$c/label" ] && [ "--filter=label=$(cat "$c/label")" = "$5" ] && basename "$c"
  done
  exit 0 ;;
rm)
  [ -f "$root/rm-fails" ] && exit 1
  [ -f "$root/rm-slow" ] && sleep 4
  chmod -R u+w "$root/containers/$3"
  rm -rf "$root/containers/$3" ;;
*) exit 1 ;;
esac
`

const (
	fakeSocket  = "unix:///fake/runtime.sock"
	fakeImageID = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	fakeImage   = "example/checker@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

type fakeRuntime struct {
	t    *testing.T
	root string
}

// newFakeRuntime puts a fake docker first in PATH. shell runs what
// the containers run.
func newFakeRuntime(t *testing.T, shell string) fakeRuntime {
	t.Helper()
	f := fakeRuntime{t, t.TempDir()}
	bin := t.TempDir()
	script := strings.NewReplacer("@ROOT@", f.root, "@SHELL@", shell, "@PATH@", os.Getenv("PATH")).Replace(fakeRuntimeScript)
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, name := range []string{"DOCKER_HOST", "DOCKER_CONTEXT"} {
		t.Setenv(name, "")
	}
	f.set("count", "0")
	f.set("context", fakeSocket)
	f.set("smaps", "00400000-00401000 r-xp 00000000 00:00 0 /bin/sh\nSize: 4 kB\nKernelPageSize: 4 kB\nMMUPageSize: 4 kB")
	f.set("mounts", "[]")
	f.setImage(fakeImageID, "null")
	return f
}

func (f fakeRuntime) set(name, text string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.root, name), []byte(text+"\n"), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f fakeRuntime) unset(name string) {
	f.t.Helper()
	if err := os.Remove(filepath.Join(f.root, name)); err != nil {
		f.t.Fatal(err)
	}
}

func (f fakeRuntime) setImage(id, volumes string) {
	f.t.Helper()
	f.set("image", fmt.Sprintf(`[{"Id":%q,"Os":"linux","Architecture":"arm64","Config":{"Volumes":%s}}]`, id, volumes))
}

func (f fakeRuntime) read(name string) string {
	data, _ := os.ReadFile(filepath.Join(f.root, name))
	return string(data)
}

// left lists the labels of the containers that exist.
func (f fakeRuntime) left() []string {
	labels, _ := filepath.Glob(filepath.Join(f.root, "containers", "*", "label"))
	for i, name := range labels {
		data, _ := os.ReadFile(name)
		labels[i] = strings.TrimSpace(string(data))
	}
	return labels
}

// add leaves a container behind, as a process that died would.
func (f fakeRuntime) add(id, label string) {
	f.t.Helper()
	dir := filepath.Join(f.root, "containers", strings.Repeat(id, 64))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "label"), []byte(sandboxLabel+"="+label+"\n"), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f fakeRuntime) started() bool { return strings.Contains(f.read("calls"), " start ") }

// planned makes the plan of one repository case through a trial file and a plan
// file, as the commands do.
func planned(t *testing.T, r *testRepo, edit func(*TrialCase, *Trial)) Plan {
	t.Helper()
	plan, err := tryPlan(t, r, edit)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func tryPlan(t *testing.T, r *testRepo, edit func(*TrialCase, *Trial)) (Plan, error) {
	t.Helper()
	trial := r.trial()
	if edit != nil {
		edit(&trial.Cases[0], &trial)
	}
	data, err := json.Marshal(trial)
	if err != nil {
		t.Fatal(err)
	}
	if trial, err = DecodeTrial(data); err != nil {
		return Plan{}, err
	}
	made, err := NewPlan(ResolvedTrial{Trial: trial, Route: "direct", URL: trial.Endpoint.URL}, "dev")
	if err != nil {
		return Plan{}, err
	}
	name := filepath.Join(t.TempDir(), "trial.plan.json")
	if err := NewStore(t.TempDir()).WritePlan(name, made); err != nil {
		t.Fatal(err)
	}
	plan, err := ReadPlan(name)
	if err != nil {
		t.Fatal(err)
	}
	plan.Repositories = made.Repositories
	return plan, nil
}

type controlsReport struct {
	Controls []controlResult `json:"controls"`
}

func (r controlsReport) results() []string {
	var out []string
	for _, c := range r.Controls {
		out = append(out, c.Control+" "+c.Result)
	}
	return out
}

// controls runs the public entry point and returns its report.
func controls(t *testing.T, ctx context.Context, home string, plan Plan) (controlsReport, error) {
	t.Helper()
	var out bytes.Buffer
	runErr := RunControls(ctx, home, plan, RunOptions{Version: "dev", JSON: true, Out: &out})
	var report controlsReport
	if out.Len() > 0 {
		if err := json.Unmarshal(out.Bytes(), &report); err != nil {
			t.Fatalf("report %q: %v", out.String(), err)
		}
	}
	// Nothing but the lock directory may be in the store.
	err := filepath.WalkDir(home, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			t.Errorf("%s was written", path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return report, runErr
}

func shells(t *testing.T) []string {
	found := []string{"sh"}
	for _, name := range []string{"dash", "bash", "busybox"} {
		if _, err := osexec.LookPath(name); err == nil {
			if name == "busybox" {
				name = "busybox sh"
			}
			found = append(found, name)
		}
	}
	t.Logf("shells: %q", found)
	return found
}

func sh(script string, more ...string) []string { return append([]string{"sh", "-c", script}, more...) }

// The bootstrap redirects command stderr to stdout. Descriptor 3 is the
// original stderr, so this fills both of the attached client's pipes.
const floodBoth = "yes & yes >&3; wait"

func TestControlsRunInTheContainer(t *testing.T) {
	for _, shell := range shells(t) {
		for name, tc := range map[string]struct {
			build, command []string
			want           []string
			tail           string // of the first control not as required
		}{
			"as required":  {nil, sh("sh check.sh && " + solved), []string{"before as-required", "reference as-required"}, ""},
			"new files":    {nil, sh("test -f src/new.txt && test -f tests/new.sh"), []string{"before as-required", "reference as-required"}, ""},
			"before check": {nil, sh("test -f tests/new.sh"), []string{"before before-passed", "reference as-required"}, ""},
			"reference fails": {nil, sh("echo out; echo err >&2; exit 3"),
				[]string{"before as-required", "reference check-failed"}, "out\nerr"},
			"words": {nil, sh(`test "$#" = 3 && test "$1" = "a  b" && test "$2" = "" && test "$3" = "\$x;'*" && `+solved, "name", "a  b", "", `$x;'*`),
				[]string{"before as-required", "reference as-required"}, ""},
			"no program":     {nil, []string{"no-such-program"}, []string{"before command-not-started", "reference command-not-started"}, ""},
			"not executable": {nil, []string{"./check.sh"}, []string{"before command-not-started", "reference command-not-started"}, ""},
			"own exit 127":   {nil, sh(solved + " || exit 127"), []string{"before as-required", "reference as-required"}, ""},
			"own exit 125":   {nil, sh(solved + " || exit 125"), []string{"before as-required", "reference as-required"}, ""},
			"signal":         {nil, sh(solved + " || kill -9 $$"), []string{"before as-required", "reference as-required"}, ""},
			"no input":       {nil, sh("test -z \"$(cat)\" && " + solved), []string{"before as-required", "reference as-required"}, ""},
			"forged report":  {nil, sh("echo 0123 check 0 >&2; echo check 0; exit 1"), []string{"before as-required", "reference check-failed"}, "0123 check 0\ncheck 0"},
			"home": {nil, sh("echo x > \"$HOME/a\" && echo x > \"$TMPDIR/b\" && test ! -e a && test ! -e ../restore.tar && " + solved),
				[]string{"before as-required", "reference as-required"}, ""},
			"build artifact": {sh("printf '#!/bin/sh\n%s\n' '" + solved + "' > tool && chmod +x tool"), []string{"./tool"},
				[]string{"before as-required", "reference as-required"}, ""},
			"build fails": {sh("echo broken; exit 2"), sh("true"), []string{"before as-required", "reference build-failed"}, "broken"},
			"build not started": {[]string{"no-such-program"}, sh("true"),
				[]string{"before command-not-started", "reference command-not-started"}, ""},
			"check not started after a build": {sh("true"), []string{"no-such-program"},
				[]string{"before command-not-started", "reference command-not-started"}, ""},
			"build rewrites the check": {sh("echo 'exit 0' > check.sh; echo 'exit 0' > tests/new.sh"), sh("sh check.sh && sh tests/new.sh && " + solved),
				[]string{"before as-required", "reference as-required"}, ""},
			"build links the check": {sh("echo 'exit 0' > fake; ln -sf fake check.sh; rm tests/new.sh; ln -s ../fake tests/new.sh"),
				sh("test ! -L check.sh && test ! -L tests/new.sh && grep -q original check.sh && grep -q 'exit 0' fake && " + solved),
				[]string{"before as-required", "reference as-required"}, ""},
			"build links the parent": {sh("mkdir other; echo keep > other/new.sh; rm -r tests; ln -s other tests"),
				sh("test ! -L tests && grep -q new tests/new.sh && grep -q keep other/new.sh && " + solved),
				[]string{"before as-required", "reference as-required"}, ""},
			"build puts a file for the parent": {sh("rm -r tests; echo x > tests"), sh("grep -q new tests/new.sh && " + solved),
				[]string{"before as-required", "reference as-required"}, ""},
			"build puts a directory for the check": {sh("rm check.sh; mkdir -p check.sh/deep"), sh("test -f check.sh && " + solved),
				[]string{"before as-required", "reference as-required"}, ""},
			"too much output":            {nil, sh("yes | head -c 2000000; exit 1"), []string{"before check-output-too-large", "reference check-output-too-large"}, ""},
			"too much on another stream": {nil, sh("yes >&3; exit 1"), []string{"before check-output-too-large", "reference check-output-too-large"}, ""},
			"output below the limit":     {nil, printed(maxOutput - checkReport - 1), []string{"before as-required", "reference as-required"}, ""},
			"output at the limit":        {nil, printed(maxOutput - checkReport), []string{"before as-required", "reference as-required"}, ""},
			"output above the limit":     {nil, printed(maxOutput - checkReport + 1), []string{"before check-output-too-large", "reference check-output-too-large"}, ""},
			"flood both streams":         {nil, sh(floodBoth), []string{"before check-output-too-large", "reference check-output-too-large"}, ""},
			"too much on both streams together": {nil, sh("yes | head -c 600000 & yes | head -c 600000 >&3 & wait; exit 1"),
				[]string{"before check-output-too-large", "reference check-output-too-large"}, ""},
			"both streams below the limit": {nil, sh("yes | head -c 500000 & yes | head -c 500000 >&3 & wait; " + solved),
				[]string{"before as-required", "reference as-required"}, ""},
			"check files cannot be written": {sh("chmod 555 ."), sh("true"),
				[]string{"before check-files-not-restored", "reference check-files-not-restored"}, ""},
		} {
			t.Run(shell+"/"+name, func(t *testing.T) {
				if name == "check files cannot be written" && os.Geteuid() == 0 {
					t.Skip("root writes anywhere")
				}
				f := newFakeRuntime(t, shell)
				plan := planned(t, newTestRepo(t), func(c *TrialCase, _ *Trial) {
					c.Repository.Command, c.Repository.BuildCommand = tc.command, tc.build
					c.Check = "patch"
					if tc.build != nil {
						c.Check = "build"
					}
					c.Category = c.Check
				})
				report, err := controls(t, t.Context(), t.TempDir(), plan)
				if !slices.Equal(report.results(), tc.want) {
					t.Fatalf("results = %q, %v; report %+v", report.results(), err, report)
				}
				required := tc.want[0] == "before as-required" && tc.want[1] == "reference as-required"
				if required != (err == nil) {
					t.Errorf("error = %v", err)
				}
				for _, c := range report.Controls {
					if c.Result == controlAsRequired && c.OutputTail != "" {
						t.Errorf("output of a good control: %+v", c)
					}
				}
				if tc.tail != "" {
					if got := report.Controls[1].OutputTail; got != tc.tail {
						t.Errorf("tail = %q", got)
					}
					if strings.Contains(err.Error(), tc.tail) {
						t.Errorf("the error shows output: %v", err)
					}
				}
				if left := f.left(); len(left) != 0 {
					t.Errorf("containers left: %q", left)
				}
			})
		}
	}
}

func TestControlsNeedAConfirmedEnd(t *testing.T) {
	const (
		state  = `{"Running":false,"OOMKilled":false,"ExitCode":0}`
		limits = `{"Memory":4194304,"MemorySwap":4194304,"NanoCpus":1000000000,"PidsLimit":64}`
	)
	for name, tc := range map[string]struct{ file, text, want, hint string }{
		"memory kill":        {"oom", "", "check-out-of-memory", "sandbox.memory_bytes"},
		"no state":           {"no-state", "", "sandbox", ""},
		"no view":            {"no-view", "", "sandbox", ""},
		"empty state":        {"state", "{}", "sandbox", ""},
		"still running":      {"state", strings.Replace(state, `"Running":false`, `"Running":true`, 1), "sandbox", ""},
		"no running":         {"state", strings.Replace(state, `"Running":false,`, "", 1), "sandbox", ""},
		"no memory kill":     {"state", strings.Replace(state, `"OOMKilled":false,`, "", 1), "sandbox", ""},
		"no exit code":       {"state", strings.Replace(state, `,"ExitCode":0`, "", 1), "sandbox", ""},
		"start fails":        {"start-fails", "", "sandbox", ""},
		"other exit":         {"other-exit", "", "sandbox", ""},
		"mount":              {"mounts", `[{"Type":"bind"}]`, "sandbox", ""},
		"mounts unknown":     {"mounts", "null", "sandbox", ""},
		"limits unknown":     {"limits", "null", "sandbox", ""},
		"no memory limit":    {"limits", strings.Replace(limits, `"Memory":4194304`, `"Memory":0`, 1), "not-enforced-memory_bytes", "docker info"},
		"no swap limit":      {"limits", strings.Replace(limits, `"MemorySwap":4194304`, `"MemorySwap":-1`, 1), "not-enforced-swap", "docker info"},
		"no CPU limit":       {"limits", strings.Replace(limits, `"NanoCpus":1000000000`, `"NanoCpus":0`, 1), "not-enforced-cpus", "docker info"},
		"no PID limit":       {"limits", strings.Replace(limits, `"PidsLimit":64`, `"PidsLimit":null`, 1), "not-enforced-pids", "docker info"},
		"memory refused":     {"create-fails", "Minimum memory limit allowed is 6MB", "refused-memory_bytes", "sandbox.memory_bytes"},
		"CPUs refused":       {"create-fails", "Range of CPUs is from 0.01 to 2.00, as there are only 2 CPUs available", "refused-cpus", "sandbox.cpus"},
		"refused":            {"create-fails", "no space", "sandbox", ""},
		"larger pages":       {"smaps", "KernelPageSize: 1024 kB", "unsupported-page-size", "4 KiB"},
		"page size unknown":  {"smaps", "Size: 4 kB", "unsupported-page-size", "4 KiB"},
		"page size no count": {"smaps", "KernelPageSize: x kB", "unsupported-page-size", "4 KiB"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRuntime(t, "sh")
			plan := planned(t, newTestRepo(t), nil)
			f.set(tc.file, tc.text)
			report, err := controls(t, t.Context(), t.TempDir(), plan)
			if got := report.results(); err == nil || !slices.Equal(got, []string{"before " + tc.want, "reference " + tc.want}) || !strings.Contains(err.Error(), tc.hint) {
				t.Errorf("results = %q, %v", got, err)
			}
			if strings.Contains(fmt.Sprint(err, report), f.root) {
				t.Errorf("text of the runtime is shown: %v, %+v", err, report)
			}
			if ran := !slices.Contains([]string{"no-view", "mounts", "limits", "create-fails"}, tc.file); f.started() != ran {
				t.Errorf("started = %v", f.started())
			}
			if left := f.left(); len(left) != 0 {
				t.Errorf("containers left: %q", left)
			}
		})
	}
}

// cutRunner breaks off the archive of a control after a part of it.
type cutRunner struct{ containerRunner }

func (r cutRunner) run(ctx context.Context, spec containerSpec) (containerResult, error) {
	whole := spec.archive
	spec.archive = func(ctx context.Context, w io.Writer) error {
		var all bytes.Buffer
		if err := whole(ctx, &all); err != nil {
			return err
		}
		// At a border between files, where tar would take the end for the end.
		at := bytes.Index(all.Bytes(), []byte("tree/src/"))
		if at < 0 || at%512 != 0 {
			return fmt.Errorf("no border at %d", at)
		}
		_, err := w.Write(all.Bytes()[:at])
		return errors.Join(err, errBlob)
	}
	return r.containerRunner.run(ctx, spec)
}

func TestIncompleteArchiveIsNoResult(t *testing.T) {
	f := newFakeRuntime(t, "sh")
	plan := planned(t, newTestRepo(t), nil)
	runner, err := connectRuntime(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	repos, err := checkUnchanged(t.Context(), runner, plan)
	if err != nil {
		t.Fatal(err)
	}
	results, err := runControls(t.Context(), cutRunner{runner}, plan, repos)
	if err != nil || len(results) != 2 || results[0].Result != "sandbox" || results[1].Result != "sandbox" || len(f.left()) != 0 {
		t.Errorf("results = %+v, %v, left %q", results, err, f.left())
	}
}

// One byte more than allowed shows that there is too much. The rest stays unread.
func TestOutputAboveTheBudgetIsNotRead(t *testing.T) {
	from, to, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = from.Close() }()
	if _, err := to.Write(make([]byte, 1000)); err != nil {
		t.Fatal(err)
	}
	_ = to.Close()
	budget := &outputBudget{left: 10, over: make(chan struct{})}
	var got bytes.Buffer
	budget.copy(&got, from)
	rest, err := io.ReadAll(from)
	if err != nil || got.Len() != 10 || len(rest) != 989 {
		t.Errorf("read %d, left %d, %v", got.Len(), len(rest), err)
	}
}

// Both streams are read at once from one budget.
func TestOutputBudget(t *testing.T) {
	const limit = 100_000
	for extra := range 2 {
		for range 200 {
			budget := &outputBudget{left: limit, over: make(chan struct{})}
			var got [2]bytes.Buffer
			var both sync.WaitGroup
			for i, size := range []int{60_000, limit - 60_000 + extra} {
				from, to, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				both.Go(func() {
					_, _ = to.Write(make([]byte, size)) // It fails after the limit.
					_ = to.Close()
				})
				both.Go(func() {
					budget.copy(&got[i], from)
					_ = from.Close()
				})
			}
			both.Wait()
			over := false
			select {
			case <-budget.over:
				over = true
			default:
			}
			if n := got[0].Len() + got[1].Len(); over != (extra == 1) || n > limit || !over && n != limit {
				t.Fatalf("over = %v after %d bytes", over, n)
			}
		}
	}
}

func TestControlsEndAtTheirLimits(t *testing.T) {
	slow := func(timeout, total int64) func(*TrialCase, *Trial) {
		return func(c *TrialCase, trial *Trial) {
			c.Repository.Command = sh("sleep 60")
			c.Repository.TimeoutSecs, trial.TotalTimeoutSecs = &timeout, &total
		}
	}
	begin := time.Now()
	t.Run("one control", func(t *testing.T) {
		f := newFakeRuntime(t, "sh")
		report, err := controls(t, t.Context(), t.TempDir(), planned(t, newTestRepo(t), slow(1, 60)))
		if !slices.Equal(report.results(), []string{"before check-timeout", "reference check-timeout"}) || err == nil || !strings.Contains(err.Error(), "timeout_seconds") {
			t.Errorf("results = %q, %v", report.results(), err)
		}
		if left := f.left(); len(left) != 0 {
			t.Errorf("containers left: %q", left)
		}
	})
	t.Run("total", func(t *testing.T) {
		f := newFakeRuntime(t, "sh")
		plan := planned(t, newTestRepo(t), func(c *TrialCase, trial *Trial) {
			slow(60, 2)(c, trial)
			c.Repository.Command = sh("echo begun; sleep 60")
		})
		report, err := controls(t, t.Context(), t.TempDir(), plan)
		if err == nil || !strings.Contains(err.Error(), "total_timeout_seconds (2)") || len(f.left()) != 0 {
			t.Errorf("error = %v, left %q", err, f.left())
		}
		if !slices.Equal(report.results(), []string{"before total-timeout"}) || report.Controls[0].OutputTail != "begun" {
			t.Errorf("report = %+v", report)
		}
	})
	// The first call at a limit stops the container, before any question.
	for name, command := range map[string]string{"time": "sleep 60", "output": "yes"} {
		t.Run("stop at the limit of "+name, func(t *testing.T) {
			f := newFakeRuntime(t, "sh")
			one := int64(1)
			plan := planned(t, newTestRepo(t), func(c *TrialCase, _ *Trial) {
				c.Repository.Command, c.Repository.TimeoutSecs = sh(command), &one
			})
			if _, err := controls(t, t.Context(), t.TempDir(), plan); err == nil {
				t.Error("no error")
			}
			_, after, _ := strings.Cut(f.read("calls"), " start ")
			lines := strings.Split(after, "\n")
			if len(lines) < 3 || !strings.Contains(lines[1], " kill ") || !strings.Contains(lines[2], " container inspect") {
				t.Errorf("calls after the start = %q", lines)
			}
			if _, err := os.Stat(filepath.Join(f.root, "kill-waits")); err == nil {
				t.Error("kill had to wait for the client")
			}
		})
	}
	t.Run("total during the removal", func(t *testing.T) {
		f := newFakeRuntime(t, "sh")
		plan := planned(t, newTestRepo(t), func(_ *TrialCase, trial *Trial) { *trial.TotalTimeoutSecs = 3 })
		f.set("rm-slow", "")
		_, err := controls(t, t.Context(), t.TempDir(), plan)
		if err == nil || !strings.Contains(err.Error(), "total_timeout_seconds (3)") || f.read("count") != "1\n" || len(f.left()) != 0 {
			t.Errorf("error = %v, %s containers, left %q", err, f.read("count"), f.left())
		}
	})
	t.Run("interrupt during the removal", func(t *testing.T) {
		f := newFakeRuntime(t, "sh")
		plan := planned(t, newTestRepo(t), nil)
		f.set("rm-slow", "")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			for !strings.Contains(f.read("calls"), " rm ") && ctx.Err() == nil {
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
		}()
		_, err := controls(t, ctx, t.TempDir(), plan)
		if err == nil || !strings.Contains(err.Error(), "interrupted") || f.read("count") != "1\n" || len(f.left()) != 0 {
			t.Errorf("error = %v, %s containers, left %q", err, f.read("count"), f.left())
		}
	})
	t.Run("total during create", func(t *testing.T) {
		f := newFakeRuntime(t, "sh")
		plan := planned(t, newTestRepo(t), func(_ *TrialCase, trial *Trial) { *trial.TotalTimeoutSecs = 2 })
		f.set("create-hangs", "")
		start := time.Now()
		_, err := controls(t, t.Context(), t.TempDir(), plan)
		if err == nil || !strings.Contains(err.Error(), "total_timeout_seconds (2)") || time.Since(start) > 15*time.Second || len(f.left()) != 0 {
			t.Errorf("error = %v after %s, left %q", err, time.Since(start), f.left())
		}
	})
	// A create without an answer: the container may come later, or not at all.
	for name, tc := range map[string]struct {
		fault  string
		total  int64
		client time.Duration
		comes  bool
	}{
		"comes after the total timeout":     {"create-late", 2, time.Minute, true},
		"comes after the client limit":      {"create-late", 60, time.Second, true},
		"missing after the total timeout":   {"create-late", 2, time.Minute, false},
		"missing after the client limit":    {"create-late", 60, time.Second, false},
		"missing after a broken connection": {"create-lost", 60, time.Minute, false},
	} {
		t.Run("create "+name, func(t *testing.T) {
			f := newFakeRuntime(t, "sh")
			plan := planned(t, newTestRepo(t), func(_ *TrialCase, trial *Trial) { *trial.TotalTimeoutSecs = tc.total })
			f.set(tc.fault, "")
			client, settle := runtimeTimeout, createSettle
			runtimeTimeout, createSettle = tc.client, 1500*time.Millisecond
			defer func() { runtimeTimeout, createSettle = client, settle }()
			made := make(chan struct{})
			go func() {
				defer close(made)
				if !tc.comes {
					return
				}
				for !strings.Contains(f.read("calls"), " create ") {
					time.Sleep(10 * time.Millisecond)
				}
				time.Sleep(min(tc.client, time.Duration(tc.total)*time.Second) + 500*time.Millisecond)
				f.unset(tc.fault)
				f.add("d", plan.Checksum)
			}()
			report, err := controls(t, t.Context(), t.TempDir(), plan)
			<-made
			// Only the control whose container never ran does not behave.
			if tc.comes && tc.total > 2 && !slices.Equal(report.results(), []string{"before sandbox", "reference as-required"}) {
				t.Errorf("results = %q", report.results())
			}
			unresolved := err != nil && strings.Contains(err.Error(), sandboxLabel+"="+plan.Checksum) && strings.Contains(err.Error(), "run PLAN-FILE --close")
			if err == nil || unresolved == tc.comes || len(f.left()) != 0 {
				t.Errorf("error = %v, left %q", err, f.left())
			}
			if creates := strings.Count(f.read("calls"), " create "); !tc.comes && creates != 1 {
				t.Errorf("%d creates", creates)
			}
		})
	}
	t.Run("interrupt", func(t *testing.T) {
		f := newFakeRuntime(t, "sh")
		plan := planned(t, newTestRepo(t), slow(60, 60))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			for !f.started() && ctx.Err() == nil {
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
		}()
		report, err := controls(t, ctx, t.TempDir(), plan)
		if err == nil || !strings.Contains(err.Error(), "interrupted") || strings.Contains(err.Error(), "context") || len(f.left()) != 0 || !slices.Equal(report.results(), []string{"before interrupted"}) {
			t.Errorf("report = %+v, error = %v, left %q", report, err, f.left())
		}
	})
	if took := time.Since(begin); took > 90*time.Second {
		t.Errorf("took %s", took)
	}
}

func TestContainersOfThePlanAreRemoved(t *testing.T) {
	old := runtimeTimeout
	t.Cleanup(func() { runtimeTimeout = old })
	other := strings.Repeat("0", 64)
	for name, call := range map[string]func(t *testing.T, home string, plan Plan) error{
		"controls": func(t *testing.T, home string, plan Plan) error {
			_, err := controls(t, t.Context(), home, plan)
			return err
		},
		"close": func(_ *testing.T, home string, plan Plan) error { return NewStore(home).CloseRun(plan) },
	} {
		t.Run(name, func(t *testing.T) {
			f, home := newFakeRuntime(t, "sh"), t.TempDir()
			plan := planned(t, newTestRepo(t), nil)
			f.add("b", plan.Checksum)
			f.add("c", other)
			for _, fault := range []string{"rm-fails", "ps-fails", "ps-hangs"} {
				f.set(fault, "")
				runtimeTimeout = time.Second
				err := call(t, home, plan)
				runtimeTimeout = old
				if err == nil || !strings.Contains(err.Error(), sandboxLabel+"="+plan.Checksum) || !strings.Contains(err.Error(), "run PLAN-FILE --close") || !errors.Is(err, errRuntime) {
					t.Errorf("%s: error = %v", fault, err)
				}
				f.unset(fault)
			}
			if f.started() || len(f.left()) != 2 {
				t.Errorf("left = %q, calls %s", f.left(), f.read("calls"))
			}
			// The lock is free again, and another plan keeps its container.
			if err := call(t, home, plan); err != nil {
				t.Fatal(err)
			}
			if got := f.left(); !slices.Equal(got, []string{sandboxLabel + "=" + other}) {
				t.Errorf("left = %q", got)
			}
			if err := NewStore(home).CloseRun(plan); err != nil { // Again, with nothing to do.
				t.Error(err)
			}
		})
	}
	t.Run("after a control", func(t *testing.T) {
		f := newFakeRuntime(t, "sh")
		plan := planned(t, newTestRepo(t), nil)
		f.add("b", plan.Checksum)
		runner, err := connectRuntime(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		repos, err := checkUnchanged(t.Context(), runner, plan)
		if err != nil {
			t.Fatal(err)
		}
		f.set("rm-fails", "")
		if results, err := runControls(t.Context(), runner, plan, repos); err == nil || len(results) != 1 || results[0].Result != controlAsRequired || f.read("count") != "1\n" {
			t.Errorf("results = %+v, %v, %s containers", results, err, f.read("count"))
		}
	})
	t.Run("lock", func(t *testing.T) {
		f, home := newFakeRuntime(t, "sh"), t.TempDir()
		plan := planned(t, newTestRepo(t), nil)
		release, err := NewStore(home).lockRun(plan.Trial.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		calls := f.read("calls")
		if err := RunControls(t.Context(), home, plan, RunOptions{Version: "dev", Out: &bytes.Buffer{}}); err == nil || !strings.Contains(err.Error(), "still running") {
			t.Errorf("controls: %v", err)
		}
		if err := NewStore(home).CloseRun(plan); err == nil || !strings.Contains(err.Error(), "still running") {
			t.Errorf("close: %v", err)
		}
		if f.read("calls") != calls {
			t.Error("the runtime was called without the lock")
		}
	})
}

// The exact command line: nothing may be added to it without a look at the
// contract.
func TestCreateArguments(t *testing.T) {
	f := newFakeRuntime(t, "sh")
	plan := planned(t, newTestRepo(t), func(c *TrialCase, _ *Trial) {
		c.Check, c.Category = "build", "build"
		c.Repository.BuildCommand, c.Repository.Command = sh("true"), sh(solved)
	})
	if _, err := controls(t, t.Context(), t.TempDir(), plan); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"create", "--interactive", "--pull=never", "--label=dot.ai.eval.plan=" + plan.Checksum, "--network=none", "--ipc=none", "--read-only",
		"--tmpfs=/work:rw,exec,nosuid,nodev,mode=1777,size=1048576", "--workdir=/work", "--user=65534:65534", "--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--memory=4194304", "--memory-swap=4194304", "--cpus=1", "--pids-limit=64", "--log-driver=none", "--no-healthcheck",
		"--env=HOME=/work/home", "--env=TMPDIR=/work/tmp",
		"--env=HTTP_PROXY=", "--env=http_proxy=", "--env=HTTPS_PROXY=", "--env=https_proxy=", "--env=FTP_PROXY=", "--env=ftp_proxy=",
		"--env=ALL_PROXY=", "--env=all_proxy=", "--env=NO_PROXY=", "--env=no_proxy=",
		"--entrypoint=sh", fakeImageID, "-c", bootstrap, "dot", "3", "3", fmt.Sprint(pageSize() >> 10), "sh", "-c", "true", "sh", "-c", solved, "check.sh", "tests/new.sh",
	}
	for _, n := range []string{"1", "2"} {
		if got := strings.Split(strings.TrimSuffix(f.read("create-"+n), "\x00"), "\x00"); !slices.Equal(got, want) {
			t.Errorf("container %s:\n got %q\nwant %q", n, got, want)
		}
	}
}

// No call of the client gets the key of the trial, a proxy or anything else of
// the environment that it does not need. That holds for the call that finds the
// endpoint too.
func TestClientEnvironment(t *testing.T) {
	t.Run("empty allowlist", func(t *testing.T) {
		for _, name := range []string{"HOME", "DOCKER_CONFIG", "DOCKER_CONTEXT"} {
			t.Setenv(name, "")
			if err := os.Unsetenv(name); err != nil {
				t.Fatal(err)
			}
		}
		if env := dockerEnv("PATH"); env == nil || len(env) != 0 {
			t.Fatal("the client needs an explicit empty environment")
		}
	})
	for _, key := range []string{"EVAL_TEST_KEY", "DOCKER_CONFIG"} {
		t.Run(key, func(t *testing.T) {
			f, home := newFakeRuntime(t, "sh"), t.TempDir()
			t.Setenv("HTTP_PROXY", "http://user:secret@proxy.invalid")
			t.Setenv("DOCKER_CONTEXT", "here")
			t.Setenv(key, "secret-key")
			plan := planned(t, newTestRepo(t), func(_ *TrialCase, trial *Trial) { trial.Endpoint.KeyEnv = key })
			_, verifyErr := VerifyRepositories(t.Context(), plan)
			_, controlsErr := controls(t, t.Context(), home, plan)
			if err := errors.Join(verifyErr, controlsErr, NewStore(home).CloseRun(plan)); err != nil {
				t.Fatal(err)
			}
			text := f.read("env")
			if strings.Contains(text, "secret") || !strings.Contains(text, "DOCKER_CONTEXT=here\n") {
				t.Errorf("environment = %s", text)
			}
			for line := range strings.Lines(text) {
				name, _, _ := strings.Cut(line, "=")
				// The shell of the fake adds the last ones.
				if !slices.Contains([]string{"PATH", "HOME", "DOCKER_CONFIG", "DOCKER_CONTEXT", "PWD", "OLDPWD", "SHLVL", "_"}, name) {
					t.Errorf("the client got %s", name)
				}
			}
		})
	}
}

func TestOnlyALocalRuntimeIsUsed(t *testing.T) {
	const local, remote = "unix:///run/other.sock", "ssh://user@host.invalid/run/docker.sock"
	for name, tc := range map[string]struct {
		files  map[string]string
		env    string // DOCKER_HOST
		pinned string // the flag of every later call, or empty for a refusal
	}{
		"context":               {nil, "", "--host=" + fakeSocket},
		"remote context":        {map[string]string{"context": "tcp://192.0.2.7:2375"}, "", ""},
		"loopback is no socket": {map[string]string{"context": "tcp://127.0.0.1:2375"}, "", ""},
		"unreadable":            {map[string]string{"endpoint-fails": ""}, "", ""},
		"variable":              {map[string]string{"context": remote}, local, "--host=" + local},
		"remote variable":       {nil, remote, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f, home := newFakeRuntime(t, "sh"), t.TempDir()
			plan := planned(t, newTestRepo(t), nil)
			for name, text := range tc.files {
				f.set(name, text)
			}
			t.Setenv("DOCKER_HOST", tc.env)
			f.set("calls", "")
			f.set("env", "")
			_, controlsErr := controls(t, t.Context(), home, plan)
			closeErr := NewStore(home).CloseRun(plan)
			_, verifyErr := VerifyRepositories(t.Context(), plan)
			for i, err := range []error{controlsErr, closeErr, verifyErr} {
				if (err == nil) != (tc.pinned != "") {
					t.Errorf("error = %v", err)
				}
				// Without the runtime, dot cannot know whether containers are left.
				if tc.pinned == "" && i < 2 && (!strings.Contains(err.Error(), sandboxLabel+"="+plan.Checksum) || !strings.Contains(err.Error(), "run PLAN-FILE --close")) {
					t.Errorf("no way to recover: %v", err)
				}
				if err != nil && strings.Contains(err.Error(), "invalid") {
					t.Errorf("the error shows the address: %v", err)
				}
			}
			for line := range strings.Lines(f.read("calls")) {
				if !strings.HasPrefix(line, "context ") && strings.TrimSpace(line) != "" && (tc.pinned == "" || !strings.HasPrefix(line, tc.pinned+" ")) {
					t.Errorf("call %q is not pinned", line)
				}
			}
			if text := f.read("env"); strings.Contains(text, "DOCKER_HOST=") {
				t.Errorf("the endpoint is also in the environment: %s", text)
			}
		})
	}
	t.Run("not installed", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		if _, err := connectRuntime(t.Context(), ""); err == nil || !strings.Contains(err.Error(), "not installed") {
			t.Errorf("error = %v", err)
		}
	})
}

func TestImagesAreLocalAndPinned(t *testing.T) {
	f := newFakeRuntime(t, "sh")
	repo := newTestRepo(t)
	plan := planned(t, repo, nil)
	if want := (ResolvedImage{Case: "fix", ID: fakeImageID, Platform: "linux/arm64"}); len(plan.Images) != 1 || plan.Images[0] != want {
		t.Fatalf("images = %+v", plan.Images)
	}
	for name, tc := range map[string]struct {
		change func()
		plan   string // in the error of plan
	}{
		"missing": {func() { f.unset("image") }, fakeImage},
		"volume":  {func() { f.setImage(fakeImageID, `{"/data":{}}`) }, "volume"},
		"no id":   {func() { f.setImage("", "null") }, "no usable ID"},
		"stopped": {func() { f.set("stopped", "") }, "docker does not answer"},
		"moved":   {func() { f.setImage("sha256:"+strings.Repeat("b", 64), "null") }, ""},
	} {
		f.setImage(fakeImageID, "null")
		tc.change()
		if _, err := tryPlan(t, repo, nil); (err == nil) != (tc.plan == "") || err != nil && !strings.Contains(err.Error(), tc.plan) {
			t.Errorf("%s: plan: %v", name, err)
		}
		_, controlsErr := controls(t, t.Context(), t.TempDir(), plan)
		_, previewErr := VerifyRepositories(t.Context(), plan)
		for _, err := range []error{controlsErr, previewErr} {
			if err == nil || !strings.Contains(err.Error(), "case fix: the image") || strings.Contains(err.Error(), "example/checker") {
				t.Errorf("%s: run: %v", name, err)
			}
		}
		if name == "stopped" {
			f.unset("stopped")
		}
	}
	if f.read("count") != "0\n" {
		t.Error("a container was created")
	}
}

func TestOutputTail(t *testing.T) {
	var lines []string
	for i := range 30 {
		lines = append(lines, fmt.Sprint("line ", i))
	}
	if got := outputTail([]byte(strings.Join(lines, "\n") + "\n\n")); got != strings.Join(lines[10:], "\n") {
		t.Errorf("lines = %q", got)
	}
	if got := outputTail([]byte("a\x1b[31mb\tc\u009bd\u202ee\xfff\r\n")); got != "a [31mb c d e\uFFFDf" {
		t.Errorf("control characters = %q", got)
	}
	if got := outputTail([]byte("x" + strings.Repeat("é", 4000))); len(got) > 4096 || len(got) < 4090 || strings.Trim(got, "é") != "" {
		t.Errorf("%d bytes", len(got))
	}
	var tail tailWriter
	for i := range 3 {
		n, err := tail.Write([]byte(strings.Repeat(fmt.Sprint(i), maxOutputKept-1)))
		if n != maxOutputKept-1 || err != nil {
			t.Fatal(n, err)
		}
	}
	_, _ = tail.Write([]byte("end"))
	if len(tail.kept) != maxOutputKept || !bytes.HasSuffix(tail.kept, []byte("2end")) {
		t.Errorf("kept %d bytes", len(tail.kept))
	}
}

func TestControlsRefuseIneligiblePlans(t *testing.T) {
	f, home := newFakeRuntime(t, "sh"), t.TempDir()
	plan := planned(t, newTestRepo(t), nil)
	calls := f.read("calls")
	other := plan
	other.Harness = "v0"
	if _, err := controls(t, t.Context(), home, other); err == nil || !strings.Contains(err.Error(), "harness") {
		t.Errorf("other harness: %v", err)
	}
	if err := RunPlan(t.Context(), home, plan, RunOptions{Version: "dev", Out: &bytes.Buffer{}}); err == nil || !strings.Contains(err.Error(), "--controls") {
		t.Errorf("send: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".local")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused --send wrote something: %v", err)
	}
	if f.read("calls") != calls {
		t.Error("the runtime was called")
	}
	service, err := NewPlan(resolvedDirect(t, mustTrial(t, baseTrialJSON)), "dev")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := controls(t, t.Context(), home, service); err == nil || !strings.Contains(err.Error(), "Omit --controls") {
		t.Errorf("no repository case: %v", err)
	}
}

// solved is a check that passes only with the solution.
const solved = "grep -q solved src/main.txt"

// checkReport is the length of the report of a check: the token, " check ", an
// exit code of one digit and the end of the line. It counts as output too.
const checkReport = 32 + len(" check 0\n")

// printed is a command that prints n bytes and passes with the solution.
func printed(n int) []string {
	return sh(fmt.Sprintf("yes | head -c %d; %s", n, solved))
}

// TestRealSandbox runs a control in a real container. Name a local image with
// sh, tar, rm, git, id, env and grep in DOT_TEST_SANDBOX_IMAGE, as
// name@sha256:... or sha256:...
func TestRealSandbox(t *testing.T) {
	image := os.Getenv("DOT_TEST_SANDBOX_IMAGE")
	if image == "" {
		t.Skip("DOT_TEST_SANDBOX_IMAGE names no local image")
	}
	t.Setenv("HTTPS_PROXY", "http://user:secret@proxy.invalid")
	const check = `fail() { echo "$1"; exit 1; }
read_only() { case $options in ro | ro,*) ;; *) fail "$target is mounted $options" ;; esac; }
[ "$(id -u)" = 65534 ] || fail "user $(id -u)"
[ "$(wc -l < /proc/net/route)" -le 1 ] || fail "has a route"
[ "$(ls /sys/class/net)" = lo ] || fail "network $(ls /sys/class/net)"
env | grep -i '_proxy=.' && fail "proxy variable"
for dir in / /tmp /run /var/tmp /dev/shm /etc; do
  (echo x > "$dir/dot-test") 2>/dev/null && fail "$dir is writable"
done
while read -r _ target _ options _; do
  case $target in
  / | /work | /proc | /proc/* | /sys | /sys/* | /dev | /dev/*) ;;
  # Files that the runtime makes for each container.
  /etc/resolv.conf | /etc/hostname | /etc/hosts) read_only ;;
  *) fail "mount $target" ;;
  esac
done < /proc/mounts
grep -q original check.sh && ./tool && grep -q solved src/main.txt`
	plan := planned(t, newTestRepo(t), func(c *TrialCase, trial *Trial) {
		*trial.Sandbox.MemoryBytes = 256 << 20
		c.Check, c.Category = "build", "build"
		c.Repository.Image = image
		c.Repository.BuildCommand = sh("printf '#!/bin/sh\\nexit 0\\n' > tool && chmod +x tool && echo changed > check.sh")
		c.Repository.Command = sh(check)
		*c.Repository.TimeoutSecs = 60
	})
	if report, err := controls(t, t.Context(), t.TempDir(), plan); err != nil {
		t.Errorf("report = %+v, %v", report, err)
	}
	// What the fake can only imitate: the words of a refusal, and the stop of a
	// container at a limit.
	one := int64(1)
	for want, edit := range map[string]func(*TrialCase, *Trial){
		"refused-memory_bytes":   func(_ *TrialCase, trial *Trial) { *trial.Sandbox.MemoryBytes = 4 << 20 },
		"refused-cpus":           func(_ *TrialCase, trial *Trial) { *trial.Sandbox.CPUs = 100_000 },
		"check-timeout":          func(c *TrialCase, _ *Trial) { c.Repository.Command, c.Repository.TimeoutSecs = sh("sleep 60"), &one },
		"check-output-too-large": func(c *TrialCase, _ *Trial) { c.Repository.Command = sh(floodBoth) },
	} {
		plan := planned(t, newTestRepo(t), func(c *TrialCase, trial *Trial) {
			*trial.Sandbox.MemoryBytes = 256 << 20
			c.Repository.Image = image
			edit(c, trial)
		})
		report, err := controls(t, t.Context(), t.TempDir(), plan)
		if err == nil || !slices.Equal(report.results(), []string{"before " + want, "reference " + want}) {
			t.Errorf("%s: report = %+v, %v", want, report, err)
		}
	}
}

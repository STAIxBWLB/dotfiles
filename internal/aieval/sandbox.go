package aieval

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// sandboxLabel is the key of the label that names the plan of a container.
	sandboxLabel = "dot.ai.eval.plan"
	// sandboxDir is the one writable directory of a container.
	sandboxDir = "/work"
	// maxOutput bounds what dot reads of one container, both streams together.
	// A container that prints more is stopped.
	maxOutput = 1 << 20
	// maxOutputKept bounds what dot keeps of the output, in memory only. It is
	// the end, which the report shows.
	maxOutputKept = 64 << 10
)

// runtimeTimeout bounds each call of the container runtime except the run of a
// container, so a runtime that does not answer cannot hold dot.
var runtimeTimeout = time.Minute

// createSettle is how long dot looks for the container of a create that got no
// answer. The runtime may still make it.
var createSettle = 5 * time.Second

// errRuntime stands for each failure of the runtime. Its own text is untrusted
// and may hold paths, so it is not shown.
var errRuntime = errors.New("the container runtime did not do what was asked. Check that it is running and retry")

// containerRunner is what the plan and the controls need of the container
// runtime on this machine.
type containerRunner interface {
	// resolveImage finds a local image. It never pulls.
	resolveImage(ctx context.Context, image string) (ResolvedImage, error)
	// run creates, runs and removes one container. Without an outcome it did not
	// start one. An error means that a container may be left.
	run(ctx context.Context, spec containerSpec) (containerResult, error)
	// remove removes the containers with the label and no others.
	remove(ctx context.Context, label string) error
}

type containerSpec struct {
	sandbox Sandbox
	image   string // the resolved ID
	label   string // the plan checksum
	timeout time.Duration
	// build runs before command, and restore names the files that are written
	// again between them.
	build, command, restore []string
	edits                   []string
	// archive writes the input with the files, see repository.writeArchive.
	archive func(ctx context.Context, w io.Writer) error
}

// outcome is how a container ended.
type outcome string

const (
	outcomeOutside    outcome = "patch-outside-paths"
	outcomePatch      outcome = "patch-does-not-apply"
	outcomePassed     outcome = "passed"
	outcomeFailed     outcome = "check-failed"
	outcomeBuild      outcome = "build-failed"
	outcomeRestore    outcome = "check-files-not-restored"
	outcomeNotStarted outcome = "command-not-started"
	outcomeTimeout    outcome = "check-timeout"
	outcomeMemory     outcome = "check-out-of-memory"
	outcomeOutput     outcome = "check-output-too-large"
	outcomeTotal      outcome = "total-timeout"
	outcomeInterrupt  outcome = "interrupted"
	outcomePages      outcome = "unsupported-page-size"
	outcomeSandbox    outcome = "sandbox"
	// These two go before the name of a limit.
	outcomeRefused = "refused-"
	outcomeIgnored = "not-enforced-"
)

type containerResult struct {
	outcome outcome
	output  []byte // the end of what the commands printed
}

// dockerClient calls the docker command line client. Every call reaches the
// endpoint that was checked and gets the same small environment.
type dockerClient struct {
	host string
	env  []string
}

// dockerEnv is what the client gets of the environment of dot: enough to find
// the active context. keyEnv, the variable with the key of the trial, is never
// part of it.
func dockerEnv(keyEnv string) []string {
	env := []string{} // A nil Cmd.Env would inherit every variable.
	for _, name := range []string{"PATH", "HOME", "DOCKER_CONFIG", "DOCKER_CONTEXT"} {
		if value, ok := os.LookupEnv(name); ok && name != keyEnv {
			env = append(env, name+"="+value)
		}
	}
	return env
}

// connectRuntime finds the endpoint that docker would use, refuses one that is
// not a local socket and pins it for every later call.
func connectRuntime(ctx context.Context, keyEnv string) (containerRunner, error) {
	if _, err := osexec.LookPath("docker"); err != nil {
		return nil, errors.New("docker is not installed. Install it to plan or run repository cases")
	}
	client := &dockerClient{env: dockerEnv(keyEnv)}
	// The client reads the variable first, then the context.
	host := os.Getenv("DOCKER_HOST")
	if host == "" {
		out, err := client.call(ctx, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
		if err != nil {
			return nil, errors.New("cannot read the active docker context. Check docker context show, or set DOCKER_HOST to a local unix:// socket")
		}
		host = strings.TrimSpace(string(out))
	}
	if !isLocalSocket(host) {
		return nil, errors.New("docker does not use a local socket, and dot runs containers only on this machine. Set DOCKER_HOST to a local unix:// socket, or choose a local context with docker context use")
	}
	client.host = host
	return client, nil
}

func isLocalSocket(endpoint string) bool { return strings.HasPrefix(endpoint, "unix:///") }

// command prepares a call. The child leads its own process group: an interrupt
// in the terminal reaches dot alone, which then stops the child and removes the
// container.
func (c *dockerClient) command(ctx context.Context, args ...string) *osexec.Cmd {
	if c.host != "" {
		args = append([]string{"--host=" + c.host}, args...)
	}
	cmd := osexec.CommandContext(ctx, "docker", args...)
	cmd.Env = c.env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

func (c *dockerClient) call(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, runtimeTimeout)
	defer cancel()
	return c.command(ctx, args...).Output()
}

var validImageID = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func (c *dockerClient) resolveImage(ctx context.Context, image string) (ResolvedImage, error) {
	if _, err := c.call(ctx, "version"); err != nil {
		return ResolvedImage{}, errors.New("docker does not answer. Start it and retry")
	}
	out, err := c.call(ctx, "image", "inspect", image)
	if err != nil {
		return ResolvedImage{}, fmt.Errorf("image %s is not on this machine. dot never pulls an image: load it with docker and retry", image)
	}
	var found []struct {
		ID           string `json:"Id"`
		OS           string `json:"Os"`
		Architecture string
		Config       struct{ Volumes map[string]any }
	}
	if json.Unmarshal(out, &found) != nil || len(found) != 1 {
		return ResolvedImage{}, fmt.Errorf("cannot read image %s. Check docker image inspect", image)
	}
	id := found[0].ID
	if !validImageID.MatchString(id) || found[0].OS == "" || found[0].Architecture == "" {
		return ResolvedImage{}, fmt.Errorf("image %s has no usable ID or platform. Check docker image inspect", image)
	}
	if len(found[0].Config.Volumes) > 0 {
		return ResolvedImage{}, fmt.Errorf("image %s declares a volume, which the runtime would mount. Use an image without VOLUME", image)
	}
	return ResolvedImage{ID: id, Platform: found[0].OS + "/" + found[0].Architecture}, nil
}

// proxyVariables are empty in every container. Without a value given here the
// docker client fills them in from its own configuration, credentials included.
var proxyVariables = []string{"HTTP_PROXY", "HTTPS_PROXY", "FTP_PROXY", "ALL_PROXY", "NO_PROXY"}

// createArgs is the whole command line of a new container. Every flag is one
// word, so the image is the first word after create without a dash.
func createArgs(spec containerSpec) []string {
	memory := strconv.FormatInt(*spec.sandbox.MemoryBytes, 10)
	// exec, because a check may run what a build made.
	tmpfs := sandboxDir + ":rw,exec,nosuid,nodev,mode=1777,size=" + strconv.FormatInt(*spec.sandbox.WorkBytes, 10)
	args := []string{
		"create",
		"--interactive",
		"--pull=never",
		"--label=" + sandboxLabel + "=" + spec.label,
		"--network=none",
		"--ipc=none", // else /dev/shm is a second writable directory
		"--read-only",
		"--tmpfs=" + tmpfs,
		"--workdir=" + sandboxDir,
		"--user=65534:65534",
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--memory=" + memory,
		"--memory-swap=" + memory,
		"--cpus=" + strconv.FormatInt(*spec.sandbox.CPUs, 10),
		"--pids-limit=" + strconv.FormatInt(*spec.sandbox.PIDs, 10),
		"--log-driver=none", // else the runtime keeps the output on the host
		"--no-healthcheck",
		"--env=HOME=" + sandboxDir + "/home",
		"--env=TMPDIR=" + sandboxDir + "/tmp",
	}
	for _, name := range proxyVariables {
		args = append(args, "--env="+name+"=", "--env="+strings.ToLower(name)+"=")
	}
	args = append(args, "--entrypoint=sh", spec.image, "-c", bootstrap, "dot",
		strconv.Itoa(len(spec.build)), strconv.Itoa(len(spec.command)), strconv.FormatInt(pageSize()>>10, 10))
	if len(spec.edits) > 0 {
		args = append(args, strconv.Itoa(len(spec.edits)))
		for _, p := range spec.edits {
			// git -c core.quotePath=false still quotes a quote or backslash.
			printed := p
			if strings.ContainsAny(p, `"\`) {
				printed = strconv.Quote(p)
			}
			args = append(args, p, printed)
		}
	}
	return slices.Concat(args, spec.build, spec.command, spec.restore)
}

// bootstrap runs in the container. Its input is a line with a random token and
// then the archive. What the commands print goes to standard output. Standard
// error carries reports that begin with the token, so nothing a command prints
// is taken for one. The arguments are the lengths of the two commands, the page
// size in KiB that the plan counted with, the words of the commands and the
// files to write again after a build.
//
// It uses the POSIX shell, tar and rm, and looks for git, which the cases need.
const bootstrap = `umask 022
IFS= read -r token || exit 125
exec 3>&2 2>/dev/null
say() { printf '%s %s\n' "$token" "$1" >&3; }
# The files take whole pages of this kernel.
page=
while read -r key size _; do
  [ "$key" = KernelPageSize: ] && { page=$size; break; }
done </proc/self/smaps
[ "${page:-none}" -le "$3" ] || { say pages; exit 1; }
command -v git >/dev/null && tar -xmof - && cd tree || exit 125
nb=$1 nc=$2
shift 3
# run SKIP COUNT WORDS: no word is split or read as shell text.
run() {
  skip=$1 count=$2
  shift 2
  shift "$skip"
  n=$#
  while [ "$n" -gt 0 ]; do
    if [ "$count" -gt 0 ]; then
      set -- "$@" "$1"
      count=$((count - 1))
    fi
    shift
    n=$((n - 1))
  done
  # Nothing after exec happens once the command has started. When it cannot
  # start, bash goes on because of execfail, which a subshell would ignore,
  # and other shells run the trap.
  sh -c 'token=$1
shift
command -v shopt >/dev/null && shopt -s execfail
trap "echo $token nostart >&3" 0
exec "$@"
echo $token nostart >&3
exit 126' dot "$token" "$@" </dev/null 2>&1 4<&-
}
# restore SKIP WORDS: replaces whatever the build left at the check files.
restore() {
  skip=$1
  shift
  shift "$skip"
  for p do
    d=. rest=$p
    while :; do
      case $rest in */*) ;; *) break ;; esac
      d=$d/${rest%%/*} rest=${rest#*/}
      if [ -L "$d" ] || { [ -e "$d" ] && [ ! -d "$d" ]; }; then
        rm -rf "$d" || return 1
      fi
    done
    rm -rf "./$p" || return 1
  done
  tar -xmof - <&4 || return 1
  for p do
    [ -f "./$p" ] && [ ! -L "./$p" ] || return 1
  done
}
# Apply in a directory containing only base edit files. Git parses the
# paths, and only named regular files can enter the tree that runs.
outside() { say outside; exit 1; }
badpatch() { say badpatch; exit 1; }
allowed() {
  name=$1 count=$2
  shift 2
  while [ "$count" -gt 0 ]; do
    [ "$name" = "$2" ] && return 0
    shift 2
    count=$((count - 1))
  done
  return 1
}
pick() {
  count=$1
  shift
  n=$#
  while [ "$n" -gt 0 ]; do
    if [ "$count" -gt 0 ]; then
      [ ! -L "./$1" ] || outside
      if [ -f "./$1" ]; then set -- "$@" "./$1"; elif [ -e "./$1" ]; then outside; fi
      shift 2
      n=$((n - 2))
      count=$((count - 1))
    else
      shift
      n=$((n - 1))
    fi
  done
  if [ "$#" -gt 0 ]; then
    tar -cf ../picked.tar "$@" || exit 125
    (cd ../tree && tar -xmof ../picked.tar) || exit 125
    rm -f ../picked.tar || exit 125
  fi
}
if [ -f ../answer ]; then
  cd ../editable || exit 125
  for reverse in "" "-R"; do
    git -c core.quotePath=false apply $reverse --numstat ../answer >../names || badpatch
    while IFS= read -r record; do
      name=${record#*"	"}
      name=${name#*"	"}
      allowed "$name" "$@" || outside
    done <../names
  done
  git apply --whitespace=nowarn ../answer || badpatch
  pick "$@"
  shift "$((1 + 2 * $1))"
  cd ../tree || exit 125
  rm -rf ../editable ../names ../answer || exit 125
fi
checks=../restore.tar
if [ -f ../checks.tar ]; then
  checks=../checks.tar
  restore "$((nb + nc))" "$@" 4<"$checks" || exit 125
  if [ "$nb" -eq 0 ]; then rm -f "$checks" || exit 125; fi
fi
if [ "$nb" -gt 0 ]; then
  exec 4<"$checks"
  rm -f "$checks" || exit 125
  run 0 "$nb" "$@"
  rc=$?
  say "build $rc"
  [ "$rc" -eq 0 ] || exit "$rc"
  restore "$((nb + nc))" "$@" || { say norestore; exit 1; }
fi
run "$nb" "$nc" "$@"
rc=$?
say "check $rc"
exit "$rc"`

// reports collects the reports of the bootstrap from standard error.
type reports struct {
	token string
	line  []byte
	found map[string]string
}

func (r *reports) Write(p []byte) (int, error) {
	for _, b := range p {
		if b != '\n' {
			if len(r.line) < 256 {
				r.line = append(r.line, b)
			}
			continue
		}
		if words := strings.Fields(string(r.line)); len(words) > 1 && words[0] == r.token {
			r.found[words[1]] = strings.Join(words[2:], " ")
		}
		r.line = r.line[:0]
	}
	return len(p), nil
}

// outcome reads the reports. They must agree with the exit code in the state.
func (r *reports) outcome(exit int) outcome {
	has := func(phase string) bool { _, ok := r.found[phase]; return ok }
	is := func(phase string) bool { return r.found[phase] == strconv.Itoa(exit) }
	switch {
	case has("outside"):
		return outcomeOutside
	case has("badpatch"):
		return outcomePatch
	case has("pages"):
		return outcomePages
	case has("nostart"):
		return outcomeNotStarted
	case has("norestore"):
		return outcomeRestore
	case is("check") && exit == 0:
		return outcomePassed
	case is("check"):
		return outcomeFailed
	case !has("check") && is("build") && exit != 0:
		return outcomeBuild
	}
	return outcomeSandbox
}

// tailWriter keeps the end of what is written.
type tailWriter struct{ kept []byte }

func (t *tailWriter) Write(p []byte) (int, error) {
	t.kept = append(t.kept, p[max(0, len(p)-maxOutputKept):]...)
	if over := len(t.kept) - maxOutputKept; over > 0 {
		t.kept = append(t.kept[:0], t.kept[over:]...)
	}
	return len(p), nil
}

var validContainerID = regexp.MustCompile(`^[0-9a-f]{12,64}$`)

// outputBudget is what may still be read of a container. Its streams share it,
// so a read takes its bytes from the budget while no other one can.
type outputBudget struct {
	mu   sync.Mutex
	left int
	over chan struct{} // closed when there was more
}

// copy reads a stream until its end, or until there is more than the budget.
func (b *outputBudget) copy(w io.Writer, from *os.File) {
	raw, err := from.SyscallConn()
	if err != nil {
		return
	}
	buf := make([]byte, 32<<10)
	for {
		n := 0
		err := raw.Read(func(fd uintptr) bool {
			b.mu.Lock()
			defer b.mu.Unlock()
			if b.left < 0 {
				return true
			}
			// The descriptor does not block. With nothing left, one byte shows
			// that there is more.
			err := error(syscall.EINTR)
			for errors.Is(err, syscall.EINTR) {
				n, err = syscall.Read(int(fd), buf[:min(len(buf), max(1, b.left))])
			}
			if err != nil {
				n = 0
				return !errors.Is(err, syscall.EAGAIN)
			}
			if n > b.left {
				n, b.left = 0, -1
				close(b.over)
				return true
			}
			b.left -= n
			return true
		})
		if err != nil || n <= 0 {
			return
		}
		_, _ = w.Write(buf[:n]) // It never fails.
	}
}

// limitNames are the fields of the sandbox, in the words that docker uses when
// it refuses one.
var limitNames = []struct{ word, field string }{{"cpu", "cpus"}, {"memory", "memory_bytes"}, {"pids", "pids"}}

// create makes a container. It returns its ID, or why there is none. An error
// means that dot does not know whether there is one.
func (c *dockerClient) create(ctx context.Context, spec containerSpec) (string, outcome, error) {
	out, err := c.call(ctx, createArgs(spec)...)
	if id := strings.TrimSpace(string(out)); err == nil && validContainerID.MatchString(id) {
		return id, "", nil
	}
	exit, ok := errors.AsType[*osexec.ExitError](err)
	if !ok || !exit.Exited() {
		return "", "", errRuntime
	}
	// Only the daemon itself can say that it made nothing.
	_, refusal, answered := strings.Cut(strings.ToLower(string(exit.Stderr)), "error response from daemon:")
	if !answered {
		return "", "", errRuntime
	}
	for _, limit := range limitNames {
		if strings.Contains(refusal, limit.word) {
			return "", outcomeRefused + outcome(limit.field), nil
		}
	}
	return "", outcomeSandbox, nil
}

// reconcile finds and removes the container of a create without an answer. When
// none shows up, it may still come: that is an error.
func (c *dockerClient) reconcile(ctx context.Context, label string) error {
	ctx = context.WithoutCancel(ctx)
	for end := time.Now().Add(createSettle); ; time.Sleep(200 * time.Millisecond) {
		ids, err := c.find(ctx, label)
		if err == nil && len(ids) > 0 {
			return c.remove(ctx, label)
		}
		if err != nil || time.Now().After(end) {
			return errRuntime
		}
	}
}

func (c *dockerClient) run(ctx context.Context, spec containerSpec) (containerResult, error) {
	if ctx.Err() != nil {
		return containerResult{}, nil
	}
	// An interrupt does not cut create short: its answer says what to remove.
	// The total timeout does.
	setup, done := context.WithoutCancel(ctx), context.CancelFunc(func() {})
	if end, ok := ctx.Deadline(); ok {
		setup, done = context.WithDeadline(setup, end)
	}
	defer done()
	id, refused, err := c.create(setup, spec)
	if err != nil {
		result := containerResult{outcome: outcomeSandbox}
		if ctx.Err() != nil {
			result = containerResult{}
		}
		return result, c.reconcile(ctx, spec.label)
	}
	if refused != "" {
		return containerResult{outcome: refused}, c.remove(ctx, spec.label)
	}
	result := containerResult{outcome: outcomeSandbox}
	if view, err := c.inspect(setup, id); err == nil {
		result.outcome = view.differs(spec.sandbox)
	}
	switch {
	case ctx.Err() != nil:
		result = containerResult{} // It never started.
	case result.outcome == "":
		result = c.attach(ctx, id, spec)
	}
	return result, c.remove(ctx, spec.label)
}

// attach starts a container, feeds it, reads its output and waits for its end
// or for the first limit, at which it stops the container.
func (c *dockerClient) attach(ctx context.Context, id string, spec containerSpec) containerResult {
	broken := containerResult{outcome: outcomeSandbox}
	limited, cancel := context.WithTimeout(ctx, spec.timeout)
	defer cancel()
	raw := make([]byte, 16)
	_, _ = rand.Read(raw) // It never fails.
	seen, output := &reports{token: hex.EncodeToString(raw), found: map[string]string{}}, &tailWriter{}
	budget := &outputBudget{left: maxOutput, over: make(chan struct{})}

	// An interrupt does not end the client, the code below does.
	client, detach := context.WithCancel(context.WithoutCancel(ctx))
	defer detach()
	cmd := c.command(client, "start", "--attach", "--interactive", id)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return broken
	}
	var pipes [4]*os.File
	defer func() {
		for _, f := range pipes {
			_ = f.Close() // Some are closed already, or were never opened.
		}
	}()
	for i := range 2 {
		if pipes[i], pipes[i+2], err = os.Pipe(); err != nil {
			return broken
		}
	}
	cmd.Stdout, cmd.Stderr = pipes[2], pipes[3]
	if cmd.Start() != nil {
		return broken
	}
	_, _ = pipes[2].Close(), pipes[3].Close() // The client has its own.
	var readers sync.WaitGroup
	readers.Go(func() { budget.copy(output, pipes[0]) })
	readers.Go(func() { budget.copy(seen, pipes[1]) })
	sent, ended := make(chan error, 1), make(chan struct{})
	go func() {
		_, err := io.WriteString(stdin, seen.token+"\n")
		if err == nil {
			err = spec.archive(limited, stdin)
		}
		// Without the whole archive the input stays open, so that tar does not
		// take what it has for all of it.
		if err == nil {
			_ = stdin.Close() // The client may have ended meanwhile.
		}
		sent <- err
	}()
	go func() {
		_ = cmd.Wait() // The state of the container counts, not the client.
		close(ended)
	}()

	complete, running := false, true
	for running {
		select {
		case err := <-sent:
			complete, sent = err == nil, nil
			running = complete
		case <-ended:
			running = false
		case <-budget.over:
			running = false
		case <-limited.Done():
			running = false
		}
	}
	expired := limited.Err() != nil
	select {
	case <-ended:
	default:
		// The client goes first: docker confirms the end of a container only
		// after its output is taken, and nobody reads it any more. When the
		// container has ended by itself, kill fails, and the state says so.
		detach()
		<-ended
		_, _ = c.call(context.WithoutCancel(ctx), "kill", id)
	}
	cancel()
	// The client is gone, so what it wrote is there. Something that it left
	// behind could keep a stream open.
	for _, from := range pipes[:2] {
		_ = from.SetReadDeadline(time.Now().Add(cmd.WaitDelay))
	}
	readers.Wait()
	if sent != nil {
		complete = <-sent == nil
	}
	tooMuch := false
	select {
	case <-budget.over:
		tooMuch = true
	default:
	}

	result := containerResult{outcome: outcomeSandbox, output: output.kept}
	view, err := c.inspect(context.WithoutCancel(ctx), id)
	known := err == nil && view.State.known()
	switch {
	case known && *view.State.OOMKilled:
		result.outcome = outcomeMemory
	case tooMuch:
		result.outcome = outcomeOutput
	case expired && errors.Is(ctx.Err(), context.DeadlineExceeded):
		result.outcome = outcomeTotal
	case expired && ctx.Err() != nil:
		result.outcome = outcomeInterrupt
	case expired:
		result.outcome = outcomeTimeout
	case known && !*view.State.Running && seen.outcome(*view.State.ExitCode) == outcomePages:
		result.outcome = outcomePages // It took no archive.
	case known && !*view.State.Running && complete:
		result.outcome = seen.outcome(*view.State.ExitCode)
	}
	return result
}

// containerView is what dot reads of a container. A field that is not there is
// no confirmation of anything.
type containerView struct {
	Mounts     *[]struct{ Type string }
	HostConfig *struct {
		Memory, MemorySwap, NanoCpus, PidsLimit *int64
	}
	State containerState
}

type containerState struct {
	Running, OOMKilled *bool
	ExitCode           *int
}

func (s containerState) known() bool {
	return s.Running != nil && s.OOMKilled != nil && s.ExitCode != nil
}

func (c *dockerClient) inspect(ctx context.Context, id string) (containerView, error) {
	var view containerView
	out, err := c.call(ctx, "container", "inspect", "--format", "{{json .}}", id)
	if err != nil || json.Unmarshal(out, &view) != nil {
		return containerView{}, errRuntime
	}
	return view, nil
}

// differs says what the new container has other than dot asked for, or nothing.
// Docker makes a container also when it has to leave a limit out.
func (v containerView) differs(want Sandbox) outcome {
	if v.Mounts == nil || v.HostConfig == nil {
		return outcomeSandbox
	}
	for _, m := range *v.Mounts {
		if m.Type != "tmpfs" {
			return outcomeSandbox
		}
	}
	for _, limit := range []struct {
		field string
		have  *int64
		want  int64
	}{
		{"memory_bytes", v.HostConfig.Memory, *want.MemoryBytes},
		{"swap", v.HostConfig.MemorySwap, *want.MemoryBytes},
		{"cpus", v.HostConfig.NanoCpus, *want.CPUs * 1e9},
		{"pids", v.HostConfig.PidsLimit, *want.PIDs},
	} {
		if limit.have == nil || *limit.have != limit.want {
			return outcomeIgnored + outcome(limit.field)
		}
	}
	return ""
}

func (c *dockerClient) find(ctx context.Context, label string) ([]string, error) {
	out, err := c.call(ctx, "ps", "--all", "--quiet", "--no-trunc", "--filter=label="+sandboxLabel+"="+label)
	if err != nil {
		return nil, errRuntime
	}
	ids := strings.Fields(string(out))
	if slices.ContainsFunc(ids, func(id string) bool { return !validContainerID.MatchString(id) }) {
		return nil, errRuntime
	}
	return ids, nil
}

func (c *dockerClient) remove(ctx context.Context, label string) error {
	// An interrupt must not stop the removal.
	ctx = context.WithoutCancel(ctx)
	ids, err := c.find(ctx, label)
	for _, id := range ids {
		if _, failed := c.call(ctx, "rm", "--force", id); failed != nil {
			err = errRuntime
		}
	}
	return err
}

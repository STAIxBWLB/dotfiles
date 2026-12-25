package aieval

import (
	"bytes"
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
	"sync/atomic"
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

// createSettle is how long dot waits after a create without an answer. The
// runtime may still make the container, and the removal must find it.
var createSettle = 2 * time.Second

// errRuntime stands for each failure of the runtime. Its own text is untrusted
// and may hold paths, so it is not shown.
var errRuntime = errors.New("the container runtime did not do what was asked. Check that it is running and retry")

// containerRunner is what the plan and the controls need of a container
// runtime on this machine.
type containerRunner interface {
	// resolveImage finds a local image. It never pulls.
	resolveImage(ctx context.Context, image string) (ResolvedImage, error)
	// run creates and runs one container. An error means that ctx has ended.
	// The caller removes the container by its label.
	run(ctx context.Context, spec containerSpec) (containerResult, error)
	// removeByLabel removes the containers with the label and no others.
	removeByLabel(ctx context.Context, label string) error
}

type containerSpec struct {
	sandbox Sandbox
	image   string // the resolved ID
	label   string // the plan checksum
	timeout time.Duration
	// build runs before command, and restore names the files that are written
	// again between them.
	build, command, restore []string
	// archive writes the input with the files, see repository.writeArchive.
	archive func(ctx context.Context, w io.Writer) error
}

// outcome is how a container ended.
type outcome string

const (
	outcomePassed     outcome = "passed"
	outcomeFailed     outcome = "check-failed"
	outcomeBuild      outcome = "build-failed"
	outcomeRestore    outcome = "check-files-not-restored"
	outcomeNotStarted outcome = "command-not-started"
	outcomeTimeout    outcome = "check-timeout"
	outcomeMemory     outcome = "check-out-of-memory"
	outcomeOutput     outcome = "check-output-too-large"
	outcomeSandbox    outcome = "sandbox"
)

type containerResult struct {
	outcome outcome
	output  []byte // the end of what the commands printed
}

// runtimeClient calls the command line client of a runtime. global holds the
// flags that pin the endpoint, so every call reaches the one that was checked.
type runtimeClient struct {
	name   string
	global []string
	env    []string
}

// runtimeEnv is what the client gets of the environment of dot. The endpoint
// variables are left out: the endpoint is a flag.
func runtimeEnv() []string {
	var env []string
	for _, name := range []string{
		"PATH", "HOME", "USER", "LOGNAME", "TMPDIR", "XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME",
		"DBUS_SESSION_BUS_ADDRESS", "DOCKER_CONFIG", "CONTAINERS_STORAGE_CONF",
	} {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	return env
}

// connectRuntime finds the endpoint that the client would use, refuses one that
// is not a local socket and pins it for every later call.
func connectRuntime(ctx context.Context, name string) (containerRunner, error) {
	if _, err := osexec.LookPath(name); err != nil {
		return nil, fmt.Errorf("sandbox runtime %s is not installed. Install %s, or set sandbox.runtime to the one you have", name, name)
	}
	if name == "podman" {
		return connectPodman(ctx)
	}
	// The client reads the variable first, then the context.
	host := os.Getenv("DOCKER_HOST")
	if host == "" {
		asIs := &runtimeClient{name: name, env: os.Environ()}
		out, err := asIs.call(ctx, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
		if err != nil {
			return nil, errors.New("cannot read the active docker context. Check docker context show, or set DOCKER_HOST to a local unix:// socket")
		}
		host = strings.TrimSpace(string(out))
	}
	if !isLocalSocket(host) {
		return nil, errors.New("docker does not use a local socket, and dot runs containers only on this machine. Set DOCKER_HOST to a local unix:// socket, or choose a local context with docker context use")
	}
	return &runtimeClient{name: name, global: []string{"--host=" + host}, env: runtimeEnv()}, nil
}

func connectPodman(ctx context.Context) (containerRunner, error) {
	client := &runtimeClient{
		name: "podman",
		// containers.conf can add host variables, mounts and devices to every
		// container.
		env: append(runtimeEnv(), "CONTAINERS_CONF="+os.DevNull),
	}
	asIs := &runtimeClient{name: "podman", env: os.Environ()}
	host, connection := os.Getenv("CONTAINER_HOST"), os.Getenv("CONTAINER_CONNECTION")
	if host != "" && connection != "" {
		return nil, errors.New("both CONTAINER_HOST and CONTAINER_CONNECTION are set. Unset one, so it is clear which podman is used")
	}
	if host == "" && connection == "" {
		out, err := asIs.call(ctx, "info", "--format", "{{.Host.ServiceIsRemote}}")
		if err != nil {
			return nil, errors.New("podman does not answer. Check podman info")
		}
		if strings.TrimSpace(string(out)) == "false" {
			client.global = []string{"--remote=false"}
			return client, nil
		}
	}
	if host == "" {
		out, err := asIs.call(ctx, "system", "connection", "list", "--format", "json")
		var list []struct {
			Name    string
			URI     string
			Default bool
		}
		if err != nil || json.Unmarshal(out, &list) != nil {
			return nil, errors.New("cannot read the podman connections. Check podman system connection list")
		}
		for _, c := range list {
			if c.Name == connection || connection == "" && c.Default {
				host = c.URI
			}
		}
	}
	if !isLocalSocket(host) {
		return nil, errors.New("podman does not use a local socket, and dot runs containers only on this machine. Set CONTAINER_HOST to a local unix:// socket, or choose a local connection with podman system connection default")
	}
	client.global = []string{"--url=" + host}
	return client, nil
}

func isLocalSocket(endpoint string) bool { return strings.HasPrefix(endpoint, "unix:///") }

// command prepares a call. The child leads its own process group: an interrupt
// in the terminal reaches dot alone, which then stops the child and removes the
// container.
func (c *runtimeClient) command(ctx context.Context, args ...string) *osexec.Cmd {
	cmd := osexec.CommandContext(ctx, c.name, append(slices.Clone(c.global), args...)...)
	cmd.Env = c.env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

func (c *runtimeClient) call(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, runtimeTimeout)
	defer cancel()
	return c.command(ctx, args...).Output()
}

// imageName is how the client takes an image. Podman knows IDs without the
// algorithm.
func (c *runtimeClient) imageName(image string) string {
	if c.name == "podman" {
		return strings.TrimPrefix(image, "sha256:")
	}
	return image
}

var validImageID = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func (c *runtimeClient) resolveImage(ctx context.Context, image string) (ResolvedImage, error) {
	if _, err := c.call(ctx, "version"); err != nil {
		return ResolvedImage{}, fmt.Errorf("%s does not answer. Start it and retry", c.name)
	}
	out, err := c.call(ctx, "image", "inspect", c.imageName(image))
	if err != nil {
		return ResolvedImage{}, fmt.Errorf("image %s is not on this machine. dot never pulls an image: load it with %s and retry", image, c.name)
	}
	var found []struct {
		ID           string `json:"Id"`
		OS           string `json:"Os"`
		Architecture string
		Config       struct{ Volumes map[string]any }
	}
	if json.Unmarshal(out, &found) != nil || len(found) != 1 {
		return ResolvedImage{}, fmt.Errorf("cannot read image %s. Check %s image inspect", image, c.name)
	}
	id := "sha256:" + strings.TrimPrefix(found[0].ID, "sha256:")
	if !validImageID.MatchString(id) || found[0].OS == "" || found[0].Architecture == "" {
		return ResolvedImage{}, fmt.Errorf("image %s has no usable ID or platform. Check %s image inspect", image, c.name)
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
func (c *runtimeClient) createArgs(spec containerSpec) []string {
	memory := strconv.FormatInt(*spec.sandbox.MemoryBytes, 10)
	// exec, because a check may run what a build made.
	tmpfs := sandboxDir + ":rw,exec,nosuid,nodev,mode=1777,size=" + strconv.FormatInt(*spec.sandbox.WorkBytes, 10)
	if c.name == "podman" {
		tmpfs += ",notmpcopyup"
	}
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
	if c.name == "podman" {
		args = append(args, "--read-only-tmpfs=false", "--http-proxy=false")
	}
	args = append(args, "--entrypoint=sh", c.imageName(spec.image), "-c", bootstrap, "dot",
		strconv.Itoa(len(spec.build)), strconv.Itoa(len(spec.command)))
	return slices.Concat(args, spec.build, spec.command, spec.restore)
}

// bootstrap runs in the container. Its input is a line with a random token and
// then the archive. What the commands print goes to standard output. Standard
// error carries reports that begin with the token, so nothing a command prints
// is taken for one. The arguments are the lengths of the two commands, their
// words and the files to write again after a build.
//
// It uses the POSIX shell, tar and rm, and looks for git, which the cases need.
const bootstrap = `umask 022
IFS= read -r token || exit 125
exec 3>&2 2>/dev/null
say() { printf '%s %s\n' "$token" "$1" >&3; }
command -v git >/dev/null && tar -xmof - && cd tree || exit 125
nb=$1 nc=$2
shift 2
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
if [ "$nb" -gt 0 ]; then
  exec 4<../restore.tar
  rm -f ../restore.tar || exit 125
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

// readOutput copies a stream of a container until its end, or until total, which
// the streams share, is above the limit. Then it calls over and reads no more.
func readOutput(w io.Writer, from io.Reader, total *atomic.Int64, over func()) {
	buf := make([]byte, 32<<10)
	for {
		// One byte above the limit shows that there is more.
		n, err := from.Read(buf[:min(int64(len(buf)), max(1, maxOutput+1-total.Load()))])
		_, _ = w.Write(buf[:n]) // It never fails.
		if total.Add(int64(n)) > maxOutput {
			over()
			return
		}
		if err != nil {
			return
		}
	}
}

func (c *runtimeClient) run(ctx context.Context, spec containerSpec) (containerResult, error) {
	broken := containerResult{outcome: outcomeSandbox}
	if err := ctx.Err(); err != nil {
		return broken, err
	}
	apart := context.WithoutCancel(ctx)
	// An interrupt does not cut create short: the runtime could still make the
	// container after dot has looked for it. The total timeout does.
	setup, done := apart, context.CancelFunc(func() {})
	if end, ok := ctx.Deadline(); ok {
		setup, done = context.WithDeadline(apart, end)
	}
	defer done()
	out, err := c.call(setup, c.createArgs(spec)...)
	id := strings.TrimSpace(string(out))
	if err != nil {
		// A client that was stopped did not answer.
		if exit, ok := errors.AsType[*osexec.ExitError](err); !ok || !exit.Exited() {
			time.Sleep(createSettle)
		}
		return broken, ctx.Err()
	}
	if !validContainerID.MatchString(id) || !c.unmounted(setup, id) || ctx.Err() != nil {
		return broken, ctx.Err()
	}
	limited, cancel := context.WithTimeout(ctx, spec.timeout)
	defer cancel()
	raw := make([]byte, 16)
	_, _ = rand.Read(raw) // It never fails.
	seen, output := &reports{token: hex.EncodeToString(raw), found: map[string]string{}}, &tailWriter{}
	cmd := c.command(limited, "start", "--attach", "--interactive", id)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return broken, ctx.Err()
	}
	var total atomic.Int64
	var tooMuch atomic.Bool
	over := func() { tooMuch.Store(true); cancel() }
	var readers sync.WaitGroup
	var pipes []*os.File
	for _, stream := range []struct {
		to   *io.Writer
		into io.Writer
	}{{&cmd.Stdout, output}, {&cmd.Stderr, seen}} {
		from, to, err := os.Pipe()
		if err != nil {
			closeAll(pipes)
			return broken, ctx.Err()
		}
		*stream.to = to
		pipes = append(pipes, to, from)
		readers.Go(func() { readOutput(stream.into, from, &total, over) })
	}
	err = cmd.Start()
	_, _ = pipes[0].Close(), pipes[2].Close() // The child has its own.
	if err != nil {
		readers.Wait()
		closeAll(pipes)
		return broken, ctx.Err()
	}
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		defer func() { _ = stdin.Close() }()
		// A container that gets only a part of the archive cannot read it.
		if _, err := io.WriteString(stdin, seen.token+"\n"); err == nil {
			_ = spec.archive(limited, stdin)
		}
	}()
	_ = cmd.Wait() // The state of the container counts, not the client.
	expired := limited.Err() != nil
	// The client is gone, so what it wrote is there. Something that it left
	// behind could keep a stream open.
	for _, from := range []*os.File{pipes[1], pipes[3]} {
		_ = from.SetReadDeadline(time.Now().Add(cmd.WaitDelay))
	}
	readers.Wait()
	closeAll(pipes)
	cancel()
	<-sent
	if err := ctx.Err(); err != nil {
		return broken, err
	}
	result := containerResult{outcome: outcomeSandbox, output: output.kept}
	state, err := c.state(apart, id)
	switch {
	case err == nil && state.OOMKilled:
		result.outcome = outcomeMemory
	case tooMuch.Load():
		result.outcome = outcomeOutput
	case expired:
		result.outcome = outcomeTimeout
	case err == nil && !state.Running:
		result.outcome = seen.outcome(state.ExitCode)
	}
	return result, nil
}

func closeAll(files []*os.File) {
	for _, f := range files {
		_ = f.Close() // Some are closed already.
	}
}

// unmounted reports whether the runtime added no mount of its own.
func (c *runtimeClient) unmounted(ctx context.Context, id string) bool {
	out, err := c.call(ctx, "container", "inspect", "--format", "{{json .Mounts}}", id)
	var mounts []struct{ Type string }
	if err != nil || json.Unmarshal(bytes.TrimSpace(out), &mounts) != nil {
		return false
	}
	for _, m := range mounts {
		if m.Type != "tmpfs" {
			return false
		}
	}
	return true
}

type containerState struct {
	Running   bool
	OOMKilled bool
	ExitCode  int
}

func (c *runtimeClient) state(ctx context.Context, id string) (containerState, error) {
	var state *containerState
	out, err := c.call(ctx, "container", "inspect", "--format", "{{json .State}}", id)
	if err != nil || json.Unmarshal(out, &state) != nil || state == nil {
		return containerState{}, errRuntime
	}
	return *state, nil
}

func (c *runtimeClient) removeByLabel(ctx context.Context, label string) error {
	// An interrupt must not stop the removal.
	ctx = context.WithoutCancel(ctx)
	out, err := c.call(ctx, "ps", "--all", "--quiet", "--no-trunc", "--filter=label="+sandboxLabel+"="+label)
	if err != nil {
		return errRuntime
	}
	for _, id := range strings.Fields(string(out)) {
		if !validContainerID.MatchString(id) {
			return errRuntime
		}
		if _, failed := c.call(ctx, "rm", "--force", id); failed != nil {
			err = errRuntime
		}
	}
	return err
}

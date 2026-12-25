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
	"strings"
	"time"
)

// maxContainerOutput bounds what dot reads from one container run.
// The output is untrusted and is never stored.
const maxContainerOutput = 1 << 20

// proxyVariables are set to the empty string in every container, in
// upper and lower case, so a docker client configuration cannot copy
// its own proxy settings, credentials included.
var proxyVariables = []string{
	"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "FTP_PROXY",
	"http_proxy", "https_proxy", "all_proxy", "no_proxy", "ftp_proxy",
}

// containerRunner runs one disposable container per control or case
// and removes it afterwards. It is an interface so tests drive a
// fake; the real implementation shells out to the local runtime.
type containerRunner interface {
	checkLocal(ctx context.Context) error
	inspectImage(ctx context.Context, image string) (ResolvedImage, error)
	// start creates, runs and removes one container, reading its
	// state before removal. The archive goes in on standard input.
	start(ctx context.Context, spec ContainerSpec) (ContainerResult, error)
	// removeByLabel removes every container carrying the label and
	// no others. failed reports any removal that did not happen.
	removeByLabel(ctx context.Context, label string) (failed bool, err error)
}

type ContainerSpec struct {
	Sandbox *Sandbox
	Image   string // resolved image ID
	Label   string // plan checksum
	Archive []byte
	Workdir string
	Env     []string // extra KEY=VALUE pairs, all non-proxy
	Command []string
	Timeout time.Duration
	// RestoreArchive, when non-nil, is a second tar stream fed on
	// stdin after Archive. The bootstrap runs Command, then
	// removes RestorePaths and extracts RestoreArchive, then runs
	// CheckCommand in the same container. Build controls use it to
	// restore check files after the build.
	RestoreArchive []byte
	RestorePaths   []string
	CheckCommand   []string
}

type ContainerResult struct {
	ExitCode  int
	OOMKilled bool
	Signal    int
	TimedOut  bool
	// Started reports a confirmed terminal state: the container ran
	// and its state was read. A container that never started is not
	// a completed check.
	Started bool
	Output  []byte
}

type execRunner struct{ runtime string }

// runtimeEnvFor returns the environment the runtime client itself
// runs in: the host's proxy and runtime-connection variables are
// stripped, and no context override is added, so the client talks
// to its own default endpoint. checkLocal pins that endpoint as
// local before any operation.
func (r *execRunner) runtimeEnv() []string {
	blocked := map[string]bool{
		"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true, "FTP_PROXY": true,
		"http_proxy": true, "https_proxy": true, "all_proxy": true, "no_proxy": true, "ftp_proxy": true,
		"DOCKER_CONFIG": true, "DOCKER_CONTEXT": true, "DOCKER_HOST": true,
		"CONTAINER_CONNECTION": true, "CONTAINER_HOST": true,
	}
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if !blocked[name] {
			env = append(env, kv)
		}
	}
	return env
}

func newRuntimeRunner(runtime string) containerRunner {
	return &execRunner{runtime: runtime}
}

// checkLocal pins the effective runtime endpoint as local. The
// client runs with its connection overrides stripped, so the
// endpoint that matters is the client's own default: the active
// docker context (DOCKER_CONTEXT or the stored current context)
// and the podman default connection. A remote endpoint is refused
// before any operation, including removal.
func (r *execRunner) checkLocal(ctx context.Context) error {
	if r.runtime == "docker" {
		if host := os.Getenv("DOCKER_HOST"); host != "" && !isLocalSocket(host) {
			return errors.New("DOCKER_HOST does not lead to a local socket. Unset it or point it at a local socket")
		}
		name := os.Getenv("DOCKER_CONTEXT")
		if name == "" {
			out, err := r.output(ctx, "context", "ls", "--format", "{{.Name}}", "--active")
			if err != nil {
				return errors.New("cannot read the active docker context. Check the docker client")
			}
			name = strings.TrimSpace(string(out))
		}
		if name != "" {
			out, err := r.output(ctx, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}", name)
			if err != nil || !isLocalSocket(strings.TrimSpace(string(out))) {
				return errors.New("the docker context does not lead to a local socket. Unset DOCKER_CONTEXT or use a local context")
			}
		}
		return nil
	}
	if host := os.Getenv("CONTAINER_HOST"); host != "" && !isLocalSocket(host) {
		return errors.New("CONTAINER_HOST does not lead to a local socket. Unset it or point it at a local socket")
	}
	if os.Getenv("CONTAINER_CONNECTION") != "" {
		out, err := r.output(ctx, "system", "connection", "show", "--format", "{{.Address}}")
		if err != nil || !isLocalSocket(strings.TrimSpace(string(out))) {
			return errors.New("the podman connection does not lead to a local socket. Unset CONTAINER_CONNECTION or use a local connection")
		}
	}
	return nil
}

func isLocalSocket(addr string) bool {
	if strings.HasPrefix(addr, "unix://") || strings.HasPrefix(addr, "/") {
		return true
	}
	if strings.HasPrefix(addr, "tcp://") {
		host := strings.TrimPrefix(addr, "tcp://")
		host, _, _ = strings.Cut(host, "/")
		if h, _, ok := strings.Cut(host, ":"); ok {
			return h == "localhost" || h == "127.0.0.1" || h == "::1"
		}
	}
	return false
}

const labelKey = "dot.ai.eval.plan"

// createArgs builds the argument list for `runtime create`. No
// network, no mount, no device, no published port, no capability,
// no privilege gain, a non-root user, a read-only root file system
// and one writable in-memory directory. The entrypoint is a
// bootstrap that extracts the archive from stdin into the work
// directory and then execs the command with its argv preserved
// through the environment, so argument boundaries survive.
func createArgs(spec ContainerSpec) []string {
	args := []string{"create",
		"--pull=never",
		"--network=none",
		"--read-only",
		"--user=65534:65534",
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--security-opt=label=disable",
		"--pids-limit=" + fmt.Sprint(*spec.Sandbox.PIDs),
		"--memory=" + fmt.Sprint(*spec.Sandbox.MemoryBytes),
		"--memory-swap=" + fmt.Sprint(*spec.Sandbox.MemoryBytes),
		"--cpus=" + fmt.Sprint(*spec.Sandbox.CPUs),
		"--tmpfs=" + spec.Workdir + ":rw,noexec,nosuid,nodev,size=" + fmt.Sprint(*spec.Sandbox.WorkBytes),
		"--label=" + labelKey + "=" + spec.Label,
		"-i", "-w", spec.Workdir,
	}
	if spec.Sandbox.Runtime == "podman" {
		// Podman adds writable tmpfs directories under /tmp, /run
		// and /var/tmp by default with --read-only; disable them so
		// the work directory is the only writable place.
		args = append(args, "--read-only-tmpfs=false")
	}
	for _, name := range proxyVariables {
		args = append(args, "-e", name+"=")
	}
	args = append(args, "-e", "HOME="+spec.Workdir, "-e", "TMPDIR="+spec.Workdir)
	for _, pair := range spec.Env {
		args = append(args, "-e", pair)
	}
	for i, arg := range spec.Command {
		args = append(args, "-e", fmt.Sprintf("DOT_ARG_%d=%s", i, arg))
	}
	args = append(args, "-e", "DOT_ARGC="+fmt.Sprint(len(spec.Command)))
	if spec.RestoreArchive != nil {
		for i, p := range spec.RestorePaths {
			args = append(args, "-e", fmt.Sprintf("DOT_RPATH_%d=%s", i, p))
		}
		args = append(args, "-e", "DOT_RPATHS="+fmt.Sprint(len(spec.RestorePaths)))
		for i, arg := range spec.CheckCommand {
			args = append(args, "-e", fmt.Sprintf("DOT_CHECK_ARG_%d=%s", i, arg))
		}
		args = append(args, "-e", "DOT_CHECK_ARGC="+fmt.Sprint(len(spec.CheckCommand)))
		args = append(args, "-e", "DOT_RESTORE=1")
	}
	args = append(args, "--entrypoint", "sh", spec.Image, "-c", bootstrapScript)
	return args
}

// bootstrapScript extracts the tar archive from stdin into the
// working directory, then runs the command named by the DOT_ARG
// variables. With DOT_RESTORE it then removes the restore paths
// and every non-directory ancestor, extracts a second archive
// from stdin, and execs the DOT_CHECK_ARG command in the same
// container, so a build cannot change the check files the
// judgement reads. Extraction failure exits 125, a code no
// command of a control is expected to produce, and is judged as
// a sandbox failure. The script is executed by the image's sh,
// so it uses only POSIX shell and tar; tar stops at each
// archive's end marker, leaving the next archive on stdin.
const bootstrapScript = `tar -C "$PWD" -xf - || exit 125
set --
n=0
while [ "$n" -lt "$DOT_ARGC" ]; do
  eval "v=\${DOT_ARG_$n}"
  set -- "$@" "$v"
  n=$((n + 1))
done
if [ "${DOT_RESTORE:-}" != "1" ]; then
  exec "$@"
fi
"$@"
rc=$?
if [ "$rc" -ne 0 ]; then
  # 200 marks a build failure: the check never ran, so a
  # non-zero check exit is never confused with it.
  exit 200
fi
n=0
while [ "$n" -lt "$DOT_RPATHS" ]; do
  eval "p=\${DOT_RPATH_$n}"
  d=$(dirname -- "$p")
  while [ "$d" != "." ] && [ "$d" != "/" ]; do
    if [ -e "$d" ] || [ -L "$d" ]; then
      if [ ! -d "$d" ] || [ -L "$d" ]; then
        rm -rf -- "$d"
        break
      fi
    fi
    d=$(dirname -- "$d")
  done
  rm -rf -- "$p"
  n=$((n + 1))
done
tar -C "$PWD" -xf - || exit 125
set --
n=0
while [ "$n" -lt "$DOT_CHECK_ARGC" ]; do
  eval "v=\${DOT_CHECK_ARG_$n}"
  set -- "$@" "$v"
  n=$((n + 1))
done
exec "$@"`

// start creates the container, starts it with the archive on
// standard input, reads its state, and removes it. The per-command
// timeout bounds the run; a deadline on the caller context does
// too. Removal is bounded and reported, never silently dropped.
func (r *execRunner) start(ctx context.Context, spec ContainerSpec) (ContainerResult, error) {
	runCtx := ctx
	cancel := context.CancelFunc(func() {})
	if spec.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, spec.Timeout)
	}
	defer cancel()
	rawID, err := r.output(runCtx, createArgs(spec)...)
	if err != nil {
		return ContainerResult{}, errors.New("the container runtime could not create a container")
	}
	id := strings.TrimSpace(string(rawID))
	cmd := osexec.CommandContext(runCtx, r.runtime, "start", "-a", "-i", id)
	cmd.Env = r.runtimeEnv()
	stdin := spec.Archive
	if spec.RestoreArchive != nil {
		stdin = append(append([]byte{}, stdin...), spec.RestoreArchive...)
	}
	cmd.Stdin = bytes.NewReader(stdin)
	out := &boundedBuffer{limit: maxContainerOutput}
	cmd.Stdout = out
	cmd.Stderr = out
	runErr := cmd.Run()
	res := ContainerResult{Output: out.Bytes()}
	if runCtx.Err() != nil && runCtx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
	}
	state, stateErr := r.inspectState(context.Background(), id)
	removeErr := r.removeOne(context.Background(), id)
	if stateErr != nil {
		// No confirmed terminal state: the container may not have
		// run at all. Report it as not started, never as a check.
		res.Started = false
		if removeErr != nil {
			return res, fmt.Errorf("the container runtime failed to remove the container and its state could not be read")
		}
		if runErr != nil && !errors.As(runErr, new(*osexec.ExitError)) {
			return res, errors.New("the container runtime failed to start the container")
		}
		return res, errors.New("the container runtime did not confirm the container ran")
	}
	res.Started = true
	res.ExitCode = state.ExitCode
	res.OOMKilled = state.OOMKilled
	if removeErr != nil {
		return res, fmt.Errorf("the container runtime failed to remove the container")
	}
	return res, nil
}

type boundedBuffer struct {
	limit int
	buf   bytes.Buffer
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	// Always consume the input so the writer is not stalled; keep
	// only the first limit bytes.
	room := b.limit - b.buf.Len()
	if room > 0 {
		if room > len(p) {
			room = len(p)
		}
		if _, err := b.buf.Write(p[:room]); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) Bytes() []byte { return b.buf.Bytes() }

type containerState struct {
	ExitCode  int  `json:"exitCode"`
	OOMKilled bool `json:"oomKilled"`
	Running   bool `json:"running"`
}

func (r *execRunner) inspectState(ctx context.Context, id string) (containerState, error) {
	out, err := r.output(ctx, "inspect", "--format", `{{json .State}}`, id)
	if err != nil {
		return containerState{}, err
	}
	var state containerState
	if err := json.Unmarshal(out, &state); err != nil {
		return containerState{}, err
	}
	if state.Running {
		return containerState{}, errors.New("the container is still running")
	}
	return state, nil
}

func (r *execRunner) removeOne(ctx context.Context, id string) error {
	_, err := r.output(ctx, "rm", "-f", id)
	return err
}

func (r *execRunner) output(ctx context.Context, args ...string) ([]byte, error) {
	cmd := osexec.CommandContext(ctx, r.runtime, args...)
	cmd.Env = r.runtimeEnv()
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}


// imageInspect is the decoded subset of `image inspect` JSON. Both
// runtimes emit Id, Architecture, Os and Config.Volumes.
type imageInspect struct {
	ID           string `json:"Id"`
	Architecture string `json:"Architecture"`
	OS           string `json:"Os"`
	Config       struct {
		Volumes map[string]struct{} `json:"Volumes"`
	} `json:"Config"`
}

// inspectImage resolves an image reference to its ID and platform.
// A missing image is refused by name. An image that declares a
// volume is refused.
func (r *execRunner) inspectImage(ctx context.Context, image string) (ResolvedImage, error) {
	out, err := r.output(ctx, "image", "inspect", image)
	if err != nil {
		return ResolvedImage{}, fmt.Errorf("image %s is not present locally. dot never pulls; load it first", image)
	}
	var images []imageInspect
	if err := json.Unmarshal(out, &images); err != nil || len(images) != 1 || images[0].ID == "" {
		return ResolvedImage{}, fmt.Errorf("cannot read image %s. Check the image", image)
	}
	img := images[0]
	if len(img.Config.Volumes) > 0 {
		return ResolvedImage{}, fmt.Errorf("image %s declares a volume. Use an image without volumes", image)
	}
	return ResolvedImage{ID: img.ID, Platform: img.Architecture + "/" + img.OS}, nil
}

// removeByLabel removes every container carrying the label, and no
// others. A runtime that does not answer is reported, not swallowed.
// The caller reports the label and the --close recovery command.
func (r *execRunner) removeByLabel(ctx context.Context, label string) (bool, error) {
	out, err := r.output(ctx, "ps", "-aq", "--filter", "label="+labelKey+"="+label)
	if err != nil {
		return false, errors.New("the container runtime does not answer. dot cannot remove the containers of this plan")
	}
	failed := false
	for _, id := range strings.Fields(string(out)) {
		if err := r.removeOne(ctx, id); err != nil {
			failed = true
		}
	}
	return failed, nil
}

// cleanupError formats a removal failure with the label and the
// --close recovery command, per the interruption contract.
func cleanupError(label, planFile string) error {
	return fmt.Errorf("cannot remove containers with label %s=%s. Run dot ai eval run %s --close and retry", labelKey, label, planFile)
}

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
	"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
	"http_proxy", "https_proxy", "all_proxy", "no_proxy",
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
}

type ContainerResult struct {
	ExitCode  int
	OOMKilled bool
	Signal    int
	TimedOut  bool
	Output    []byte
}

type execRunner struct{ runtime string }

func newRuntimeRunner(runtime string) containerRunner {
	return &execRunner{runtime: runtime}
}

// checkLocal refuses a runtime that does not lead to a local socket.
// Docker context, DOCKER_HOST and podman connection settings that
// name a remote endpoint are refused before any container runs.
func (r *execRunner) checkLocal(ctx context.Context) error {
	if r.runtime == "docker" {
		if host := os.Getenv("DOCKER_HOST"); host != "" && !isLocalSocket(host) {
			return errors.New("DOCKER_HOST does not lead to a local socket. Unset it or point it at a local socket")
		}
		if name := os.Getenv("DOCKER_CONTEXT"); name != "" {
			out, err := r.output(ctx, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}", name)
			if err != nil || !isLocalSocket(strings.TrimSpace(string(out))) {
				return errors.New("the docker context does not lead to a local socket. Unset DOCKER_CONTEXT or use a local context")
			}
		}
		return nil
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
// and one writable in-memory directory. The command runs through
// sh -c so a control's argv list is one invocation.
func createArgs(spec ContainerSpec) []string {
	args := []string{"create",
		"--network=none",
		"--read-only",
		"--user=65534:65534",
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--pids-limit=" + fmt.Sprint(*spec.Sandbox.PIDs),
		"--memory=" + fmt.Sprint(*spec.Sandbox.MemoryBytes),
		"--memory-swap=" + fmt.Sprint(*spec.Sandbox.MemoryBytes),
		"--cpus=" + fmt.Sprint(*spec.Sandbox.CPUs),
		"--tmpfs=" + spec.Workdir + ":rw,noexec,nosuid,nodev,size=" + fmt.Sprint(*spec.Sandbox.WorkBytes),
		"--label=" + labelKey + "=" + spec.Label,
		"-i", "-w", spec.Workdir,
	}
	for _, name := range proxyVariables {
		args = append(args, "-e", name+"=")
	}
	args = append(args, "-e", "HOME="+spec.Workdir, "-e", "TMPDIR="+spec.Workdir)
	for _, pair := range spec.Env {
		args = append(args, "-e", pair)
	}
	args = append(args, "--entrypoint", "sh", spec.Image, "-c", strings.Join(spec.Command, " "))
	return args
}

// start creates the container, starts it with the archive on
// standard input, reads its state, and removes it. The timeout is
// enforced by the caller context; a dead context ends the run.
func (r *execRunner) start(ctx context.Context, spec ContainerSpec) (ContainerResult, error) {
	rawID, err := r.output(ctx, createArgs(spec)...)
	if err != nil {
		return ContainerResult{}, errors.New("the container runtime could not create a container")
	}
	id := strings.TrimSpace(string(rawID))
	defer func() {
		_ = r.removeOne(context.Background(), id)
	}()
	cmd := osexec.CommandContext(ctx, r.runtime, "start", "-a", "-i", id)
	cmd.Env = runtimeEnv()
	cmd.Stdin = bytes.NewReader(spec.Archive)
	out := &boundedBuffer{limit: maxContainerOutput}
	cmd.Stdout = out
	cmd.Stderr = io.Discard
	runErr := cmd.Run()
	res := ContainerResult{Output: out.Bytes()}
	if ctx.Err() != nil {
		res.TimedOut = true
		return res, nil
	}
	if state, err := r.inspectState(ctx, id); err == nil {
		res.ExitCode = state.ExitCode
		res.OOMKilled = state.OOMKilled
	}
	if runErr != nil {
		var exitErr *osexec.ExitError
		if !errors.As(runErr, &exitErr) {
			return res, errors.New("the container runtime failed to start the container")
		}
		res.ExitCode = exitErr.ExitCode()
	}
	return res, nil
}

type boundedBuffer struct {
	limit int
	buf   bytes.Buffer
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len() < b.limit {
		if b.buf.Len()+len(p) > b.limit {
			p = p[:b.limit-b.buf.Len()]
		}
		if _, err := b.buf.Write(p); err != nil {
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
	return state, nil
}

func (r *execRunner) removeOne(ctx context.Context, id string) error {
	_, err := r.output(ctx, "rm", "-f", id)
	return err
}

func (r *execRunner) output(ctx context.Context, args ...string) ([]byte, error) {
	cmd := osexec.CommandContext(ctx, r.runtime, args...)
	cmd.Env = runtimeEnv()
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// runtimeEnv strips the host's proxy and runtime-connection
// variables from the environment the runtime client itself runs in,
// so a client configuration cannot redirect the run.
func runtimeEnv() []string {
	blocked := map[string]bool{
		"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true,
		"http_proxy": true, "https_proxy": true, "all_proxy": true, "no_proxy": true,
		"DOCKER_CONFIG": true, "DOCKER_CONTEXT": true, "DOCKER_HOST": true,
		"CONTAINER_CONNECTION": true,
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

// inspectImage resolves an image reference to its ID and platform.
// A missing image is refused by name. An image that declares a
// volume is refused.
func (r *execRunner) inspectImage(ctx context.Context, image string) (ResolvedImage, error) {
	out, err := r.output(ctx, "image", "inspect", "--format", `{{.Id}}|{{.Architecture}}/{{.OS}}|{{json .Config.Volumes}}`, image)
	if err != nil {
		return ResolvedImage{}, fmt.Errorf("image %s is not present locally. dot never pulls; load it first", image)
	}
	parts := strings.Split(strings.TrimSpace(string(out)), "|")
	if len(parts) != 3 {
		return ResolvedImage{}, fmt.Errorf("cannot read image %s. Check the image", image)
	}
	var volumes map[string]struct{}
	if err := json.Unmarshal([]byte(parts[2]), &volumes); err != nil || len(volumes) > 0 {
		return ResolvedImage{}, fmt.Errorf("image %s declares a volume. Use an image without volumes", image)
	}
	return ResolvedImage{ID: parts[0], Platform: parts[1]}, nil
}

// removeByLabel removes every container carrying the label, and no
// others. A runtime that does not answer is reported, not swallowed.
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

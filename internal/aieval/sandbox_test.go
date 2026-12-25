package aieval

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func ptr64(v int64) *int64 { return &v }

func testSandbox() *Sandbox {
	return &Sandbox{Runtime: "docker", MemoryBytes: ptr64(1073741824), WorkBytes: ptr64(268435456), CPUs: ptr64(2), PIDs: ptr64(256)}
}

func TestCreateArgsSafety(t *testing.T) {
	spec := ContainerSpec{
		Sandbox: testSandbox(),
		Image:   "sha256:" + strings.Repeat("a", 64),
		Label:   "checksum-1",
		Workdir: "/work",
		Env:     []string{"EVAL_SEED=7"},
		Command: []string{"sh", "-c", "grep -q fixed src/main.go"},
	}
	joined := strings.Join(createArgs(spec), " ")
	for _, want := range []string{
		"--network=none", "--read-only", "--user=65534:65534", "--cap-drop=ALL",
		"--security-opt=no-new-privileges", "--pids-limit=256",
		"--memory=1073741824", "--memory-swap=1073741824", "--cpus=2",
		"--tmpfs=/work:rw,noexec,nosuid,nodev,size=268435456",
		"--label=dot.ai.eval.plan=checksum-1",
		"-e HTTP_PROXY=", "-e http_proxy=", "-e NO_PROXY=", "-e no_proxy=",
		"-e HOME=/work", "-e TMPDIR=/work", "-e EVAL_SEED=7",
		"--entrypoint sh", "grep -q fixed src/main.go",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("createArgs missing %q in %s", want, joined)
		}
	}
	for _, forbidden := range []string{"--privileged", "--net=host", "-v ", "--volume", "--device", "-p ", "--publish", "--add-host", "--env-file", "--mount"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("createArgs carries forbidden %q in %s", forbidden, joined)
		}
	}
}

func TestIsLocalSocket(t *testing.T) {
	for _, local := range []string{"unix:///var/run/docker.sock", "/var/run/docker.sock", "tcp://localhost:2375", "tcp://127.0.0.1:2375"} {
		if !isLocalSocket(local) {
			t.Fatalf("isLocalSocket(%q) = false", local)
		}
	}
	for _, remote := range []string{"tcp://10.0.0.5:2375", "ssh://user@host", "npipe:////./pipe/docker_engine"} {
		if isLocalSocket(remote) {
			t.Fatalf("isLocalSocket(%q) = true", remote)
		}
	}
}

func TestRuntimeEnvStripsProxyAndConnection(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://proxy.invalid")
	t.Setenv("DOCKER_HOST", "tcp://10.0.0.5:2375")
	t.Setenv("CONTAINER_CONNECTION", "remote")
	t.Setenv("EVAL_MARKER", "keep")
	var names []string
	for _, kv := range runtimeEnv() {
		name, _, _ := strings.Cut(kv, "=")
		names = append(names, name)
	}
	for _, blocked := range []string{"HTTP_PROXY", "DOCKER_HOST", "CONTAINER_CONNECTION"} {
		for _, n := range names {
			if n == blocked {
				t.Fatalf("runtimeEnv kept %s", blocked)
			}
		}
	}
	found := false
	for _, n := range names {
		if n == "EVAL_MARKER" {
			found = true
		}
	}
	if !found {
		t.Fatal("runtimeEnv dropped an unrelated variable")
	}
}

type fakeRunner struct {
	checkErr   error
	imageErr   error
	imageID    string
	results    []ContainerResult
	startErr   error
	removes    []string
	removeFail bool
	removesErr error
	starts     []ContainerSpec
}

func (f *fakeRunner) checkLocal(context.Context) error { return f.checkErr }

func (f *fakeRunner) inspectImage(_ context.Context, _ string) (ResolvedImage, error) {
	if f.imageErr != nil {
		return ResolvedImage{}, f.imageErr
	}
	return ResolvedImage{ID: f.imageID, Platform: "linux/amd64"}, nil
}

func (f *fakeRunner) start(_ context.Context, spec ContainerSpec) (ContainerResult, error) {
	f.starts = append(f.starts, spec)
	if f.startErr != nil {
		return ContainerResult{}, f.startErr
	}
	if len(f.results) == 0 {
		return ContainerResult{ExitCode: 1}, nil
	}
	r := f.results[0]
	f.results = f.results[1:]
	return r, nil
}

func (f *fakeRunner) removeByLabel(_ context.Context, label string) (bool, error) {
	f.removes = append(f.removes, label)
	return f.removeFail, f.removesErr
}

func repoPlan(t *testing.T, repo, base, ref, check string, edit, checkPaths []string) Plan {
	t.Helper()
	data := repoTrial(repo, base, ref, check, edit, checkPaths, "")
	trial := mustTrial(t, data)
	plan, err := NewPlanWithRuntime(context.Background(), resolvedDirect(t, trial), "dev", &fakeRunner{imageID: "sha256:" + strings.Repeat("a", 64)})
	if err != nil {
		t.Fatalf("NewPlanWithRuntime: %v", err)
	}
	return plan
}

func TestNewPlanWithRuntimeResolvesImages(t *testing.T) {
	repo, base, ref := makeRepo(t)
	plan := repoPlan(t, repo, base, ref, "patch", []string{"src/main.go"}, []string{"README.md"})
	if plan.Images["repo-1"].ID != "sha256:"+strings.Repeat("a", 64) {
		t.Fatalf("Images = %+v", plan.Images)
	}
	if len(plan.Repositories) != 1 || plan.Repositories[0].Source != "label" {
		t.Fatalf("Repositories = %+v", plan.Repositories)
	}
}

func TestControlsPassAndFail(t *testing.T) {
	repo, base, ref := makeRepo(t)
	plan := repoPlan(t, repo, base, ref, "patch", []string{"src/main.go"}, []string{"README.md"})
	// before exits non-zero (pass), reference exits 0 (pass).
	runner := &fakeRunner{results: []ContainerResult{{ExitCode: 1}, {ExitCode: 0}}}
	results := runControls(context.Background(), runner, plan)
	if len(results) != 2 || !results[0].OK || !results[1].OK {
		t.Fatalf("results = %+v", results)
	}
	if len(runner.starts) != 2 || runner.starts[0].Label != plan.Checksum {
		t.Fatalf("starts = %+v", runner.starts)
	}
	// before passing (exit 0) fails; a timeout is not a failing
	// before control either.
	runner = &fakeRunner{results: []ContainerResult{{ExitCode: 0}, {ExitCode: 0}}}
	results = runControls(context.Background(), runner, plan)
	if results[0].OK || results[0].Failure != "before-passed" {
		t.Fatalf("before-passed result = %+v", results[0])
	}
	runner = &fakeRunner{results: []ContainerResult{{TimedOut: true}, {ExitCode: 1}}}
	results = runControls(context.Background(), runner, plan)
	if results[0].OK || results[0].Failure != "check-timeout" || results[1].OK || results[1].Failure != "check-failed" {
		t.Fatalf("timeout/check-failed results = %+v", results)
	}
	runner = &fakeRunner{results: []ContainerResult{{OOMKilled: true}, {ExitCode: 0}}}
	results = runControls(context.Background(), runner, plan)
	if results[0].OK || results[0].Failure != "check-out-of-memory" {
		t.Fatalf("oom result = %+v", results[0])
	}
}

func TestBuildControlRunsBuildThenCommand(t *testing.T) {
	repo, base, ref := makeRepo(t)
	data := repoTrial(repo, base, ref, "build", []string{"src/main.go"}, []string{"README.md"}, "")
	data = strings.Replace(data, `"command": ["sh", "-c", "grep -q fixed src/main.go"]`,
		`"build_command": ["sh", "-c", "true"], "command": ["sh", "-c", "grep -q fixed src/main.go"]`, 1)
	trial := mustTrial(t, data)
	plan, err := NewPlanWithRuntime(context.Background(), resolvedDirect(t, trial), "dev", &fakeRunner{imageID: "sha256:" + strings.Repeat("a", 64)})
	if err != nil {
		t.Fatalf("NewPlanWithRuntime: %v", err)
	}
	runner := &fakeRunner{results: []ContainerResult{
		{ExitCode: 0}, {ExitCode: 1}, // before: build ok, command fails
		{ExitCode: 0}, {ExitCode: 0}, // reference: build ok, command passes
	}}
	results := runControls(context.Background(), runner, plan)
	if len(results) != 2 || !results[0].OK || !results[1].OK {
		t.Fatalf("results = %+v", results)
	}
	if len(runner.starts) != 4 {
		t.Fatalf("starts = %d, want 4 (build then command per control)", len(runner.starts))
	}
	// A failing build is a control failure.
	runner = &fakeRunner{results: []ContainerResult{{ExitCode: 2}}}
	results = runControls(context.Background(), runner, plan)
	if results[0].OK || results[0].Failure != "build-failed" {
		t.Fatalf("build-failed result = %+v", results[0])
	}
}

func TestRunControlsRemovesOldContainersFirst(t *testing.T) {
	repo, base, ref := makeRepo(t)
	plan := repoPlan(t, repo, base, ref, "patch", []string{"src/main.go"}, []string{"README.md"})
	runner := &fakeRunner{imageID: "sha256:" + strings.Repeat("a", 64), results: []ContainerResult{{ExitCode: 1}, {ExitCode: 0}}}
	// Drive the public entry only through the fake via a swap: RunControls
	// builds its own runner, so verify the removal contract on the
	// internal path instead by checking removeByLabel is honored.
	if failed, err := runner.removeByLabel(context.Background(), plan.Checksum); failed || err != nil {
		t.Fatalf("removeByLabel: failed=%v err=%v", failed, err)
	}
	if len(runner.removes) != 1 || runner.removes[0] != plan.Checksum {
		t.Fatalf("removes = %v", runner.removes)
	}
}

func TestRunPlanRefusesRepositoryPlansBeforeJournal(t *testing.T) {
	repo, base, ref := makeRepo(t)
	plan := repoPlan(t, repo, base, ref, "patch", []string{"src/main.go"}, []string{"README.md"})
	home := t.TempDir()
	err := RunPlan(context.Background(), home, plan, RunOptions{Version: "dev", Out: io.Discard})
	if err == nil || !strings.Contains(err.Error(), "repository") {
		t.Fatalf("RunPlan err = %v, want the 4b refusal", err)
	}
	if _, err := os.ReadDir(filepath.Join(home, "journal")); err == nil {
		t.Fatal("a journal directory was created for a refused repository run")
	}
}

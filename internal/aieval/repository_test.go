package aieval

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const imageDigest = "sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
const commitA = "0123456789abcdef0123456789abcdef01234567"

func sandboxJSON(runtime string) string {
	return fmt.Sprintf(`"sandbox": {"runtime": %q, "memory_bytes": 1073741824, "work_bytes": 268435456, "cpus": 2, "pids": 256}`, runtime)
}

// repoTrial builds a trial JSON with one repository case over the
// given local repository, using the given check and paths.
func repoTrial(repo, base, ref, check string, edit, checkPaths []string, extra string) string {
	editJSON, _ := jsonStringList(edit)
	checkJSON, _ := jsonStringList(checkPaths)
	return fmt.Sprintf(`{
  "schema": "dot.ai.eval.trial/v1",
  "id": "repo-trial",
  "cache_state": "cold",
  "endpoint": {"url": "http://127.0.0.1:9000/v1"},
  "model": "served-model",
  "accept_served": ["served-model"],
  "max_output_tokens": 64,
  "request_timeout_seconds": 5,
  "total_timeout_seconds": 30,
  %s,
  "cases": [{
    "id": "repo-1", "kind": "repository", "check": %q, "category": %q,
    "repository": {
      "source": "label", "repository": %q, "base": %q, "reference": %q,
      "prompt": "fix it", "edit_paths": %s, "check_paths": %s,
      "image": %q, "command": ["sh", "-c", "grep -q fixed src/main.go"],
      "timeout_seconds": 10
    }
  }]
}`, sandboxJSON("docker"), check, check, repo, base, ref, editJSON, checkJSON, "test/image@"+imageDigest)
}

func jsonStringList(items []string) (string, error) {
	var b strings.Builder
	b.WriteByte('[')
	for i, s := range items {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%q", s)
	}
	b.WriteByte(']')
	return b.String(), nil
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := osexec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append([]string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0"}, os.Environ()...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// makeRepo creates a local Git repository with a base commit holding
// src/main.go (broken) and a reference commit fixing it, plus a
// context file. It returns the repo path, base and reference commits.
func makeRepo(t *testing.T) (string, string, string) {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(filepath.Join(repo, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "init", "-q")
	gitRun(t, repo, "config", "user.email", "test@example.invalid")
	gitRun(t, repo, "config", "user.name", "Test")
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("src/main.go", "package main\n// broken\n")
	write("README.md", "context\n")
	write("CONTEXT.md", "context\n")
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-qm", "base")
	base := gitRun(t, repo, "rev-parse", "HEAD")
	write("src/main.go", "package main\n// fixed\n")
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-qm", "reference")
	ref := gitRun(t, repo, "rev-parse", "HEAD")
	return repo, base, ref
}

func TestDecodeTrialRepositoryCase(t *testing.T) {
	repo, base, ref := makeRepo(t)
	data := repoTrial(repo, base, ref, "function", []string{"src/main.go"}, []string{"src/main.go"}, "")
	if _, err := DecodeTrial([]byte(data)); err == nil {
		t.Fatal("DecodeTrial accepted edit_paths and check_paths sharing a file")
	}
	data = repoTrial(repo, base, ref, "function", []string{"src/main.go"}, []string{"README.md"}, "")
	data = strings.Replace(data, `"check": "function"`, `"check": "text"`, 1)
	if _, err := DecodeTrial([]byte(data)); err == nil {
		t.Fatal("DecodeTrial accepted a repository case with check text")
	}
	// Missing-from-reference is a plan-time check, not decode-time:
	// the path rules only need the shape. check_paths must be in the
	// reference tree, which planRepositoryChecks refuses.
	data = repoTrial(repo, base, ref, "patch", []string{"src/main.go"}, []string{"README.md"}, "")
	trial := mustTrial(t, data)
	if got := trial.Requests(); got != 1 {
		t.Fatalf("Requests() = %d, want 1", got)
	}
	if trial.Sandbox == nil || *trial.Sandbox.MemoryBytes <= *trial.Sandbox.WorkBytes {
		t.Fatalf("sandbox = %+v", trial.Sandbox)
	}
}

func TestDecodeTrialSandboxRules(t *testing.T) {
	repo, base, ref := makeRepo(t)
	data := repoTrial(repo, base, ref, "patch", []string{"src/main.go"}, []string{"README.md"}, "")
	if _, err := DecodeTrial([]byte(strings.Replace(data, sandboxJSON("docker"), "", 1))); err == nil {
		t.Fatal("accepted a repository trial without sandbox")
	}
	if _, err := DecodeTrial([]byte(strings.Replace(data, `"memory_bytes": 1073741824`, `"memory_bytes": 268435456`, 1))); err == nil {
		t.Fatal("accepted memory_bytes not larger than work_bytes")
	}
	if _, err := DecodeTrial([]byte(strings.Replace(data, `"runtime": "docker"`, `"runtime": "nerdctl"`, 1))); err == nil {
		t.Fatal("accepted a non-docker/podman runtime")
	}
}

func TestPlanRepositoryChecksReadsGitObjects(t *testing.T) {
	repo, base, ref := makeRepo(t)
	data := repoTrial(repo, base, ref, "patch", []string{"src/main.go"}, []string{"README.md"}, "")
	data = strings.Replace(data, `"edit_paths": ["src/main.go"], "check_paths": ["README.md"]`,
		`"context_paths": ["CONTEXT.md"], "edit_paths": ["src/main.go"], "check_paths": ["README.md"]`, 1)
	trial := mustTrial(t, data)
	infos, err := planRepositoryChecks(context.Background(), trial)
	if err != nil {
		t.Fatalf("planRepositoryChecks: %v", err)
	}
	if len(infos) != 1 || len(infos[0].Context) != 1 || infos[0].Context[0].Size != 8 {
		t.Fatalf("infos = %+v", infos)
	}
}

func TestPlanRepositoryChecksMissingPath(t *testing.T) {
	repo, base, ref := makeRepo(t)
	data := repoTrial(repo, base, ref, "patch", []string{"src/main.go"}, []string{"no-such-check.sh"}, "")
	trial := mustTrial(t, data)
	if _, err := planRepositoryChecks(context.Background(), trial); err == nil {
		t.Fatal("planRepositoryChecks accepted a check_paths entry missing from reference")
	} else if strings.Contains(err.Error(), repo) {
		t.Fatalf("error leaks the repository path: %v", err)
	}
}

func TestPlanRepositoryChecksMissingCommit(t *testing.T) {
	repo, _, ref := makeRepo(t)
	data := repoTrial(repo, commitA, ref, "patch", []string{"src/main.go"}, []string{"README.md"}, "")
	trial := mustTrial(t, data)
	if _, err := planRepositoryChecks(context.Background(), trial); err == nil {
		t.Fatal("planRepositoryChecks accepted a missing base commit")
	} else if strings.Contains(err.Error(), repo) {
		t.Fatalf("error leaks the repository path: %v", err)
	}
}

func TestBuildArchiveOverridesFromReference(t *testing.T) {
	repo, base, ref := makeRepo(t)
	gitDir, err := repoGitDir(repo)
	if err != nil {
		t.Fatal(err)
	}
	rc := &RepositoryCase{Repository: repo, Base: base, Reference: ref}
	e, err := fileAt(context.Background(), rc, gitDir, ref, "src/main.go")
	if err != nil {
		t.Fatal(err)
	}
	archive, err := buildArchive(context.Background(), rc, gitDir, base, map[string]treeEntry{"src/main.go": e}, 0)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	r := tar.NewReader(bytes.NewReader(archive))
	for {
		hdr, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(r)
		seen[hdr.Name] = string(body)
	}
	if !strings.Contains(seen["src/main.go"], "fixed") {
		t.Fatalf("archive src/main.go = %q, want the reference content", seen["src/main.go"])
	}
	if _, ok := seen[".git/HEAD"]; ok {
		t.Fatal("archive carries .git")
	}
}

func TestRepositoryImageRefRules(t *testing.T) {
	if !validImageRef("test/image@"+imageDigest) || !validImageRef(imageDigest) {
		t.Fatal("valid digest refs refused")
	}
	for _, bad := range []string{"test/image:latest", "test/image", "test/image@sha256:abc", "sha256:zz"} {
		if validImageRef(bad) {
			t.Fatalf("validImageRef(%q) = true", bad)
		}
	}
}

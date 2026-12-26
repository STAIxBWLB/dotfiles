package aieval

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
)

// testRepo is a repository with a base and a reference commit. reference solves
// the task in src/main.txt, adds src/new.txt and has the check files.
type testRepo struct {
	t               *testing.T
	dir             string
	base, reference string
}

func (r *testRepo) git(args ...string) string {
	r.t.Helper()
	cmd := osexec.Command("git", args...)
	cmd.Dir = r.dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.invalid", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %q: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *testRepo) write(name, text string) {
	r.t.Helper()
	path := filepath.Join(r.dir, name)
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(text), 0o644)); err != nil {
		r.t.Fatal(err)
	}
}

func (r *testRepo) commit() string {
	r.t.Helper()
	r.git("add", "--all")
	r.git("commit", "--quiet", "--allow-empty", "--message=x")
	return r.git("rev-parse", "HEAD")
}

// repoTemplate is copied by newTestRepo, which saves most of the time of git.
var repoTemplate struct {
	sync.Once
	files           fs.FS
	base, reference string
}

func newTestRepo(t *testing.T) *testRepo {
	t.Helper()
	repoTemplate.Do(func() {
		r := makeTestRepo(t)
		files := fstest.MapFS{}
		err := filepath.WalkDir(r.dir, func(name string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			data, err := os.ReadFile(name)
			rel, _ := filepath.Rel(r.dir, name)
			files[filepath.ToSlash(rel)] = &fstest.MapFile{Data: data, Mode: 0o644}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		repoTemplate.files, repoTemplate.base, repoTemplate.reference = files, r.base, r.reference
	})
	r := &testRepo{t: t, dir: t.TempDir(), base: repoTemplate.base, reference: repoTemplate.reference}
	if err := errors.Join(os.CopyFS(r.dir, repoTemplate.files), os.MkdirAll(filepath.Join(r.dir, ".git", "refs"), 0o755)); err != nil {
		t.Fatal(err)
	}
	r.git("update-index", "-q", "--refresh")
	return r
}

func makeTestRepo(t *testing.T) *testRepo {
	t.Helper()
	r := &testRepo{t: t, dir: t.TempDir()}
	r.git("init", "--quiet")
	fillTestRepo(r)
	return r
}

func fillTestRepo(r *testRepo) {
	r.write("src/main.txt", "broken\n")
	r.write("README.md", "context\n")
	r.write("check.sh", "# old\n")
	r.base = r.commit()
	r.write("src/main.txt", "solved\n")
	r.write("src/new.txt", "added\n")
	r.write("check.sh", "# original\n")
	r.write("tests/new.sh", "# new\n")
	r.write("unrelated.txt", "not in base\n")
	r.reference = r.commit()
}

func (r *testRepo) trial() Trial {
	number := func(n int64) *int64 { return &n }
	return Trial{
		Schema: TrialSchema, ID: "repository-trial", CacheState: "cold", Endpoint: TrialEndpoint{URL: "http://127.0.0.1:9/v1"},
		Model: "served-model", AcceptServed: []string{"served-model"},
		MaxOutputTokens: number(64), RequestTimeoutSecs: number(5), TotalTimeoutSecs: number(60),
		Sandbox: &Sandbox{Runtime: "docker", MemoryBytes: number(4 << 20), WorkBytes: number(1 << 20), CPUs: number(1), PIDs: number(64)},
		Cases: []TrialCase{{
			ID: "fix", Kind: "repository", Check: "patch", Category: "patch",
			Repository: &RepositoryCase{
				Source: "example", Repository: r.dir, Base: r.base, Reference: r.reference, Prompt: "Solve it.",
				ContextPaths: []string{"README.md", "src/main.txt"}, EditPaths: []string{"src/main.txt", "src/new.txt"},
				CheckPaths: []string{"check.sh", "tests/new.sh"}, Image: fakeImage,
				Command: sh("grep -q solved src/main.txt"), TimeoutSecs: number(30),
			},
		}},
	}
}

func TestRepositoryFieldsAreChecked(t *testing.T) {
	repo := &testRepo{t: t, dir: "/repo", base: strings.Repeat("a", 40), reference: strings.Repeat("b", 64)}
	type edit func(c *TrialCase, r *RepositoryCase, trial *Trial)
	for want, edits := range map[string][]edit{
		"": {func(*TrialCase, *RepositoryCase, *Trial) {},
			func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.Image = fakeImageID },
			func(c *TrialCase, r *RepositoryCase, _ *Trial) {
				c.Check, c.Category, r.EditPaths = "function", "function", []string{"src/main.txt"}
			}},
		"use function, patch or build": {func(c *TrialCase, _ *RepositoryCase, _ *Trial) { c.Check, c.Category = "test", "test" }},
		"must equal category":          {func(c *TrialCase, _ *RepositoryCase, _ *Trial) { c.Category = "build" }},
		"need a repository object":     {func(c *TrialCase, _ *RepositoryCase, _ *Trial) { c.Repository = nil }},
		"field prompt does not apply":  {func(c *TrialCase, _ *RepositoryCase, _ *Trial) { c.Prompt = "x" }},
		"source is required":           {func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.Source = "" }},
		"must be absolute":             {func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.Repository = "repo" }},
		"full commit IDs": {func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.Base = "abc123" },
			func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.Reference = "main" }},
		"prompt is required": {func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.Prompt = "" }},
		"add the digest": {func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.Image = "example/checker:latest" },
			func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.Image = "--privileged@" + fakeImageID },
			func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.Image = "sha256:abc" }},
		"build_command is only used":   {func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.BuildCommand = []string{"make"} }},
		"build_command must be a list": {func(c *TrialCase, _ *RepositoryCase, _ *Trial) { c.Check, c.Category = "build", "build" }},
		"repository command must be a list": {func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.Command = nil },
			func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.Command = []string{"", "x"} }},
		"NUL character": {func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.Command = []string{"sh", "a\x00b"} }},
		fmt.Sprintf("from 1 to %d", maxTimeoutSecs): {func(_ *TrialCase, r *RepositoryCase, _ *Trial) { *r.TimeoutSecs = 0 },
			func(_ *TrialCase, r *RepositoryCase, _ *Trial) { *r.TimeoutSecs = maxTimeoutSecs + 1 },
			func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.TimeoutSecs = nil }},
		"edit_paths must name":  {func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.EditPaths = nil }},
		"exactly one file":      {func(c *TrialCase, _ *RepositoryCase, _ *Trial) { c.Check, c.Category = "function", "function" }},
		"check_paths must name": {func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.CheckPaths = nil }},
		"without . or .. parts": {
			func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.EditPaths[0] = "../x" },
			func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.EditPaths[0] = "a/../../x" },
			func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.EditPaths[0] = "/x" },
			func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.EditPaths[0] = "src/" },
			func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.EditPaths[0] = "." },
			func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.EditPaths[0] = "a\nb" },
		},
		"repeats": {func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.EditPaths[1] = r.EditPaths[0] }},
		"neither sent nor edited": {func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.EditPaths[0] = "check.sh" },
			func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.ContextPaths[0] = "check.sh" }},
		"is a parent directory":  {func(_ *TrialCase, r *RepositoryCase, _ *Trial) { r.CheckPaths[0] = "src" }},
		"sandbox is required":    {func(_ *TrialCase, _ *RepositoryCase, trial *Trial) { trial.Sandbox = nil }},
		"must be docker":         {func(_ *TrialCase, _ *RepositoryCase, trial *Trial) { trial.Sandbox.Runtime = "podman" }},
		"larger than work_bytes": {func(_ *TrialCase, _ *RepositoryCase, trial *Trial) { *trial.Sandbox.MemoryBytes = 1 << 20 }},
		"sandbox pids":           {func(_ *TrialCase, _ *RepositoryCase, trial *Trial) { *trial.Sandbox.PIDs = 0 }},
		"sandbox cpus":           {func(_ *TrialCase, _ *RepositoryCase, trial *Trial) { trial.Sandbox.CPUs = nil }},
	} {
		for i, change := range edits {
			trial := repo.trial()
			change(&trial.Cases[0], trial.Cases[0].Repository, &trial)
			data, err := json.Marshal(trial)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeTrial(data); (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
				t.Errorf("%q, edit %d: %v", want, i, err)
			}
		}
	}
	trial := repo.trial()
	if trial.Requests() != 1 || trial.TokenBudget() != 64 {
		t.Errorf("cold: %d requests, %d tokens", trial.Requests(), trial.TokenBudget())
	}
	trial.CacheState = "warm"
	if trial.Requests() != 2 || trial.TokenBudget() != 128 {
		t.Errorf("warm: %d requests, %d tokens", trial.Requests(), trial.TokenBudget())
	}
}

func TestPlanRefusesRepositories(t *testing.T) {
	newFakeRuntime(t, "sh")
	link := func(target, name string) func(r *testRepo) {
		return func(r *testRepo) {
			if err := os.Symlink(target, filepath.Join(r.dir, name)); err != nil {
				r.t.Fatal(err)
			}
		}
	}
	submodule := func(name string) func(r *testRepo) {
		return func(r *testRepo) {
			r.git("update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("c", 40)+","+name)
		}
	}
	// inBase makes a base with one more entry; its reference has none.
	for name, tc := range map[string]struct {
		inBase, inReference func(r *testRepo)
		edit                func(c *RepositoryCase, r *testRepo)
		want                string
	}{
		"no repository":      {edit: func(c *RepositoryCase, _ *testRepo) { c.Repository = "/no-such-directory" }, want: "the repository cannot be read"},
		"below a repository": {edit: func(c *RepositoryCase, r *testRepo) { c.Repository = filepath.Join(r.dir, "src") }, want: "the repository cannot be read"},
		"missing base":       {edit: func(c *RepositoryCase, _ *testRepo) { c.Base = strings.Repeat("d", 40) }, want: "base dddd"},
		"missing reference":  {edit: func(c *RepositoryCase, _ *testRepo) { c.Reference = strings.Repeat("d", 40) }, want: "reference dddd"},
		"no commit":          {edit: func(c *RepositoryCase, r *testRepo) { c.Base = r.git("rev-parse", r.base+"^{tree}") }, want: "is not the full ID of a commit"},
		"missing context":    {edit: func(c *RepositoryCase, _ *testRepo) { c.ContextPaths = []string{"unrelated.txt"} }, want: `"unrelated.txt" is missing in base`},
		"missing check":      {edit: func(c *RepositoryCase, _ *testRepo) { c.CheckPaths = []string{"no.sh"} }, want: `"no.sh" is missing in reference`},
		"missing edit":       {edit: func(c *RepositoryCase, _ *testRepo) { c.EditPaths = []string{"no.txt"} }, want: `"no.txt" is missing in reference`},
		"directory":          {edit: func(c *RepositoryCase, _ *testRepo) { c.EditPaths, c.ContextPaths = []string{"src"}, nil }, want: `"src" is a directory`},
		"edit is a link in base": {inBase: link("README.md", "l"), inReference: func(r *testRepo) { r.git("rm", "-qf", "l"); r.write("l", "x") },
			edit: func(c *RepositoryCase, _ *testRepo) { c.EditPaths = []string{"l"} }, want: "link or a submodule in base"},
		"check is a link in reference": {inReference: link("check.sh", "l"),
			edit: func(c *RepositoryCase, _ *testRepo) { c.CheckPaths = []string{"l"} }, want: "link or a submodule in reference"},
		"context is a link in reference": {inBase: func(r *testRepo) { r.write("l", "x") }, inReference: func(r *testRepo) { r.git("rm", "-qf", "l"); link("README.md", "l")(r) },
			edit: func(c *RepositoryCase, _ *testRepo) { c.ContextPaths = []string{"l"} }, want: "link or a submodule in reference"},
		"new edit below a link in base": {inBase: link("src", "l"), inReference: func(r *testRepo) { r.git("rm", "-qf", "l"); r.write("l/new", "x") },
			edit: func(c *RepositoryCase, _ *testRepo) { c.EditPaths = []string{"l/new"} }, want: `lies below "l"`},
		"new edit below a submodule in base": {inBase: submodule("sub"), inReference: func(r *testRepo) { r.git("rm", "-q", "--cached", "sub"); r.write("sub/new", "x") },
			edit: func(c *RepositoryCase, _ *testRepo) { c.EditPaths = []string{"sub/new"} }, want: `lies below "sub"`},
		"check is a submodule": {inReference: submodule("sub"),
			edit: func(c *RepositoryCase, _ *testRepo) { c.CheckPaths = []string{"sub"} }, want: "link or a submodule in reference"},
		"base too large": {inBase: func(r *testRepo) { r.write("big", strings.Repeat("x", 1<<20)) }, want: "the files of base need"},
		"reference too large": {inReference: func(r *testRepo) { r.write("src/new.txt", strings.Repeat("x", 1<<20)) },
			want: "the files of the reference control need"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newTestRepo(t)
			if tc.inBase != nil {
				r.git("checkout", "--quiet", "--detach", r.base)
				tc.inBase(r)
				r.git("commit", "--quiet", "--allow-empty", "--message=x")
				if r.git("status", "--porcelain") != "" && !strings.Contains(name, "submodule") {
					r.commit()
				}
				r.base = r.git("rev-parse", "HEAD")
				r.git("read-tree", "-u", "--reset", r.reference)
				if tc.inReference != nil {
					for _, f := range strings.Fields(r.git("diff", "--name-only", r.reference, r.base, "--", "l", "sub")) {
						r.git("restore", "--quiet", "--source="+r.base, "--staged", "--", f)
					}
				}
			}
			if tc.inReference != nil {
				tc.inReference(r)
				if !strings.Contains(name, "submodule") || strings.Contains(name, "new edit") {
					r.git("add", "--all")
				}
				r.git("commit", "--quiet", "--message=x")
				r.reference = r.git("rev-parse", "HEAD")
			}
			_, err := tryPlan(t, r, func(c *TrialCase, _ *Trial) {
				if tc.edit != nil {
					tc.edit(c.Repository, r)
				}
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "case fix: ") {
				t.Errorf("error = %v", err)
			}
			if err != nil && strings.Contains(err.Error(), r.dir) {
				t.Errorf("the error shows the path of the repository: %v", err)
			}
		})
	}
}

// entries reads an archive: the content of files, the target of links after
// "->", and "dir" for directories.
func entries(t *testing.T, archive []byte) map[string]string {
	t.Helper()
	out := map[string]string{}
	for tr := tar.NewReader(bytes.NewReader(archive)); ; {
		head, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		switch head.Typeflag {
		case tar.TypeSymlink:
			out[head.Name] = "->" + head.Linkname
		case tar.TypeDir:
			out[head.Name] = "dir"
		default:
			out[head.Name] = string(data)
			if head.Mode&0o111 != 0 {
				out[head.Name] = "x:" + string(data)
			}
		}
	}
}

func TestArchiveHoldsWhatGitStores(t *testing.T) {
	r := newTestRepo(t)
	r.git("checkout", "--quiet", "--detach", r.base)
	long := strings.Repeat("deep/", 30) + "näme with space"
	r.write(long, "long\n")
	r.write("run.sh", "run\n")
	r.write("empty", "")
	r.write(".gitattributes", "*.txt filter=touch text eol=crlf\n")
	marker := filepath.Join(t.TempDir(), "ran")
	if err := errors.Join(os.Chmod(filepath.Join(r.dir, "run.sh"), 0o755), os.Symlink("/etc/passwd", filepath.Join(r.dir, "link"))); err != nil {
		t.Fatal(err)
	}
	r.git("add", "--all")
	r.git("update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("c", 40)+",vendor/sub")
	r.git("commit", "--quiet", "--message=x")
	r.base = r.git("rev-parse", "HEAD")
	// Anything of these that runs or counts would show.
	r.git("config", "filter.touch.smudge", "touch '"+marker+"'; cat")
	r.write(".git/hooks/post-checkout", "#!/bin/sh\ntouch '"+marker+"'\n")
	r.write("replacement", "replaced\n")
	r.git("replace", r.git("rev-parse", r.base+":src/main.txt"), r.git("hash-object", "-w", "replacement"))

	trial := r.trial()
	trial.Cases[0].Check = "build"
	repo, err := readRepository(t.Context(), trial.Cases[0], 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	for _, solved := range []bool{false, true} {
		var archive bytes.Buffer
		if err := repo.writeArchive(t.Context(), &archive, solved); err != nil {
			t.Fatal(err)
		}
		got := entries(t, archive.Bytes())
		again := entries(t, []byte(got["restore.tar"]))
		delete(got, "restore.tar")
		want := map[string]string{
			"home/": "dir", "tmp/": "dir", "tree/": "dir",
			"tree/README.md": "context\n", "tree/" + long: "long\n", "tree/run.sh": "x:run\n", "tree/empty": "",
			"tree/.gitattributes": "*.txt filter=touch text eol=crlf\n", "tree/link": "->/etc/passwd", "tree/vendor/sub/": "dir",
			"tree/check.sh": "# original\n", "tree/tests/new.sh": "# new\n", "tree/src/main.txt": "broken\n",
		}
		if solved {
			want["tree/src/main.txt"], want["tree/src/new.txt"] = "solved\n", "added\n"
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("solved %v:\n got %q\nwant %q", solved, got, want)
		}
		if fmt.Sprint(again) != fmt.Sprint(map[string]string{"check.sh": "# original\n", "tests/new.sh": "# new\n"}) {
			t.Errorf("check files = %q", again)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a hook or filter ran")
	}
}

// A file takes whole pages of the kernel, so small files fill the directory
// sooner on a kernel with larger ones.
func TestFilesAreCountedInPages(t *testing.T) {
	newFakeRuntime(t, "sh")
	r := newTestRepo(t)
	for i := range 17 {
		r.write(fmt.Sprintf("small/%d.txt", i), "x")
	}
	r.base = r.commit()
	r.reference = r.base
	planned(t, r, func(c *TrialCase, _ *Trial) { c.Repository.Reference = r.base })
	old := pageSize
	t.Cleanup(func() { pageSize = old })
	pageSize = func() int64 { return 64 << 10 }
	if _, err := tryPlan(t, r, nil); err == nil || !strings.Contains(err.Error(), "sandbox.work_bytes (1048576)") {
		t.Errorf("error = %v", err)
	}
}

// Git resolves more than full IDs. A name that can move must not be a commit of
// a plan.
func TestOnlyFullCommitIDs(t *testing.T) {
	newFakeRuntime(t, "sh")
	r := newTestRepo(t)
	branch := strings.Repeat("e", 64)
	r.git("update-ref", "refs/heads/"+branch, r.base)
	refused := func(r *testRepo, id string) {
		t.Helper()
		for _, field := range []string{"base", "reference"} {
			_, err := tryPlan(t, r, func(c *TrialCase, _ *Trial) {
				if field == "base" {
					c.Repository.Base = id
				} else {
					c.Repository.Reference = id
				}
			})
			if err == nil || !strings.Contains(err.Error(), field+" "+id+" is not the full ID of a commit") {
				t.Errorf("%s: %v", field, err)
			}
		}
	}
	refused(r, branch)

	long := &testRepo{t: t, dir: t.TempDir()}
	long.git("init", "--quiet", "--object-format=sha256")
	fillTestRepo(long)
	planned(t, long, nil)
	refused(long, long.base[:40])
}

// A partial clone has the commits, but not the files. dot must not fetch them.
func TestPartialCloneIsNotFilled(t *testing.T) {
	newFakeRuntime(t, "sh")
	r := newTestRepo(t)
	r.git("config", "uploadpack.allowFilter", "true")
	clone := &testRepo{t: t, dir: filepath.Join(t.TempDir(), "clone"), base: r.base, reference: r.reference}
	r.git("clone", "--quiet", "--no-checkout", "--filter=blob:none", "file://"+r.dir, clone.dir)
	objects := func() string { return clone.git("count-objects", "-v") }
	before := objects()
	if _, err := tryPlan(t, clone, nil); err == nil || !strings.Contains(err.Error(), "dot fetches nothing") {
		t.Errorf("error = %v", err)
	}
	if after := objects(); after != before {
		t.Errorf("objects were fetched: %s, before %s", after, before)
	}
}

func TestRepositoryIsCheckedAgain(t *testing.T) {
	f := newFakeRuntime(t, "sh")
	r := newTestRepo(t)
	plan := planned(t, r, nil)
	shown, err := VerifyRepositories(t.Context(), plan)
	if err != nil || fmt.Sprint(shown) != fmt.Sprint(plan.Repositories) {
		t.Fatalf("details = %+v, %v; at plan %+v", shown, err, plan.Repositories)
	}
	if err := os.Rename(filepath.Join(r.dir, ".git", "objects"), filepath.Join(r.dir, "gone")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(r.dir, ".git", "objects"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, controlsErr := controls(t, t.Context(), t.TempDir(), plan)
	_, previewErr := VerifyRepositories(t.Context(), plan)
	for _, err := range []error{controlsErr, previewErr} {
		if err == nil || !strings.Contains(err.Error(), "case fix: ") || !strings.Contains(err.Error(), "dot ai eval plan again") {
			t.Fatalf("error = %v", err)
		}
		for _, secret := range []string{r.dir, r.base, r.reference, "main.txt", "check.sh"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("the error shows %s: %v", secret, err)
			}
		}
	}
	if f.read("count") != "0\n" {
		t.Error("a container was created")
	}
}

func TestPlanShowsRepositories(t *testing.T) {
	newFakeRuntime(t, "sh")
	r := newTestRepo(t)
	plan := planned(t, r, func(c *TrialCase, _ *Trial) {
		c.Check, c.Category = "build", "build"
		c.Repository.BuildCommand = []string{"make", "a b"}
	})
	data, err := json.Marshal(plan.Summary(false))
	if err != nil {
		t.Fatal(err)
	}
	var text, preview, previewJSON bytes.Buffer
	show := func(s string) string { return s }
	if err := errors.Join(PrintRepositories(&text, plan, show), Preview(plan, RunOptions{Out: &preview, Show: show}),
		Preview(plan, RunOptions{Out: &previewJSON, JSON: true})); err != nil {
		t.Fatal(err)
	}
	for name, out := range map[string]string{"summary": string(data), "text": text.String(), "preview": preview.String(), "preview JSON": previewJSON.String()} {
		plain := strings.Join(strings.Fields(out), "")
		for _, want := range []string{"example", r.base, r.reference, fakeImageID, "linux/arm64", `["make","ab"]`, "grep-qsolvedsrc/main.txt", "README.md", "src/main.txt", "sent"} {
			if !strings.Contains(plain, want) {
				t.Errorf("%s has no %s: %s", name, want, out)
			}
		}
		if strings.Contains(out, r.dir) {
			t.Errorf("%s shows the path of the repository", name)
		}
	}
	if !strings.Contains(preview.String(), "Use --send") || !strings.Contains(preview.String(), "Add --controls") {
		t.Errorf("preview = %s", preview.String())
	}
}

func TestPlanImagesMustFitTheCases(t *testing.T) {
	newFakeRuntime(t, "sh")
	plan := planned(t, newTestRepo(t), nil)
	image := plan.Images[0]
	for name, images := range map[string][]ResolvedImage{
		"none": nil, "two": {image, image}, "other case": {{"other", image.ID, image.Platform}},
		"bad id": {{image.Case, "sha256:x", image.Platform}}, "no platform": {{image.Case, image.ID, ""}},
	} {
		changed := plan
		changed.Images = images
		var err error
		if changed.Checksum, err = changed.checksum(); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(changed)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecodePlan(data); err == nil || !strings.Contains(err.Error(), "images") {
			t.Errorf("%s: %v", name, err)
		}
	}
	data, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range [][2]string{{`"platform":`, `"platform":"x","platform":`}, {`"platform":`, `"note":"x","platform":`}} {
		if _, err := DecodePlan(bytes.Replace(data, []byte(change[0]), []byte(change[1]), 1)); err == nil {
			t.Errorf("accepted %s", change[1])
		}
	}
	if !slices.Equal(plan.Images, []ResolvedImage{image}) {
		t.Error("the plan changed")
	}
}

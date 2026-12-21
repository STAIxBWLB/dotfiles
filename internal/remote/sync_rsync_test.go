package remote

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// syncFixture is one local checkout and a local stand-in for its mirror. The
// two-pass sync takes any rsync destination, and a local path needs no ssh
// host, so the passes run for real against the installed rsync.
type syncFixture struct {
	t      *testing.T
	root   string
	source string
	dest   string
	rsync  string
	host   Host
	rel    string
	deps   Deps
	// errs is what the run reported on stderr, warnings about the sent listing
	// included.
	errs strings.Builder
	// gitEnv pins git to the fixture, so the person's global ignores cannot
	// decide what this checkout lists.
	gitEnv []string
}

func newSyncFixture(t *testing.T) *syncFixture {
	t.Helper()
	rsync, err := exec.LookPath("rsync")
	if err != nil {
		t.Skip("rsync not installed")
	}
	banner, err := exec.Command(rsync, "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("rsync --version: %v", err)
	}
	if _, err := CheckRsyncVersion(string(banner)); err != nil {
		t.Skipf("the installed rsync cannot run the two-pass sync: %v", err)
	}
	f := &syncFixture{t: t, root: t.TempDir(), rsync: rsync, host: testHost(), rel: "one"}
	f.source = filepath.Join(f.root, "workspace", "one")
	f.dest = filepath.Join(f.root, "home", "dot-remote", "one")
	for _, dir := range []string{f.source, f.dest} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The sent listing lives in the state directory a run uses beside the
	// admission root, here a directory of the fixture's own. The mirror's own
	// file list is what a run over ssh would read, so the fixture reads it from
	// the local destination; git is the real one, its global configuration
	// pinned so the person's ignores cannot decide what the fixture calls
	// ignored.
	f.deps = Deps{
		SentRoot: filepath.Join(f.root, "state", "dot", "remote-sent"),
		Err:      &f.errs,
		MirrorFiles: func(_ context.Context, _ Host, _ string) ([]byte, error) {
			return f.mirrorFiles(), nil
		},
		ClearReplaced: func(_ context.Context, _ Host, _ string, paths []byte) ([]byte, error) {
			return f.clearReplaced(paths)
		},
	}
	f.pinGitEnv()
	return f
}

func TestTaggedCacheIsNotShippedAndMirrorOutputsSurvive(t *testing.T) {
	f := newSyncFixture(t)
	f.gitInit()
	f.sourceFile("alternate build/source.txt", "tracked")
	f.gitRun("add", "alternate build/source.txt")
	f.sourceFile("alternate build/CACHEDIR.TAG", cacheTagSignature+"\n")
	f.sourceFile("alternate build/deep/cache.bin", "local cache")
	f.sourceFile("bad/CACHEDIR.TAG", "invalid")
	f.sourceFile("bad/input.txt", "input")
	f.sourceFile("linked/input.txt", "input")
	if err := os.Symlink("../alternate build/CACHEDIR.TAG", filepath.Join(f.source, "linked/CACHEDIR.TAG")); err != nil {
		t.Fatal(err)
	}
	f.sourceFile("untagged/input.txt", "input")
	f.destFile("alternate build/deep/cache.bin", "remote cache")
	f.destFile("alternate build/remote.bin", "remote build")
	// Simulate a previous release recording cache files before tags were filtered.
	f.deps.recordSent(f.host, f.dest, f.rel, f.source, []byte("alternate build/remote.bin\x00"))
	for range 2 {
		ctx := context.Background()
		listing, policy, _, _, err := f.deps.runInputs(ctx, Config{}, f.source, f.rsync, InputOptions{})
		if err != nil {
			t.Fatal(err)
		}
		decision := f.deps.syncInput(ctx, f.host, f.dest, f.rel, f.source, SyncInput{Listing: listing, Excludes: BuiltinExcludes()})
		decision.Input.Deletes = policy.filterTagged(decision.Input.Deletes)
		f.runPlan(decision.Input)
		f.deps.recordSent(f.host, f.dest, f.rel, f.source, listing)
	}
	if f.read("alternate build/source.txt") != "tracked" ||
		f.read("alternate build/deep/cache.bin") != "remote cache" ||
		f.read("alternate build/remote.bin") != "remote build" {
		t.Fatal("tracked source or remote build products changed incorrectly")
	}
	f.missing("alternate build/CACHEDIR.TAG")
	for _, rel := range []string{"bad/input.txt", "linked/input.txt", "untagged/input.txt"} {
		if f.read(rel) != "input" {
			t.Fatalf("unsafe or absent tag hid %q", rel)
		}
	}
}

// pinGitEnv keeps the real git calls inside the fixture's own configuration.
func (f *syncFixture) pinGitEnv() {
	f.t.Helper()
	f.t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	f.t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	f.t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	f.t.Setenv("XDG_CONFIG_HOME", filepath.Join(f.root, "xdg"))
}

// mirrorFiles is what the host would print, using the production listing
// command with HOME pointed at the fixture's home rather than a walk of its own:
// what the reconcile sees is then exactly what `find` on the host reports,
// pruning and symlinks included.
func (f *syncFixture) mirrorFiles() []byte {
	f.t.Helper()
	command := mirrorFindCommand(filepath.ToSlash(filepath.Join(f.host.Root, f.rel)))
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Env = append(os.Environ(), "HOME="+filepath.Join(f.root, "home"))
	out, err := cmd.Output()
	if err != nil {
		f.t.Fatalf("listing the mirror with %q: %v", command, err)
	}
	return out
}

func (f *syncFixture) write(root, rel, content string) {
	f.t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *syncFixture) sourceFile(rel, content string) { f.write(f.source, rel, content) }
func (f *syncFixture) destFile(rel, content string)   { f.write(f.dest, rel, content) }

func (f *syncFixture) read(rel string) string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dest, filepath.FromSlash(rel)))
	if err != nil {
		f.t.Fatalf("read %s from the mirror: %v", rel, err)
	}
	return string(data)
}

func (f *syncFixture) missing(rel string) {
	f.t.Helper()
	_, err := os.Stat(filepath.Join(f.dest, filepath.FromSlash(rel)))
	if err == nil {
		f.t.Errorf("%s reached the mirror", rel)
	}
}

// present lists every file under the mirror, as slash paths.
func (f *syncFixture) present() []string {
	f.t.Helper()
	var files []string
	err := filepath.WalkDir(f.dest, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, relErr := filepath.Rel(f.dest, path)
		if relErr != nil {
			return relErr
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
	slices.Sort(files)
	return files
}

// gitInit turns the source into a checkout, once per fixture.
func (f *syncFixture) gitInit() {
	f.t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		f.t.Skip("git not installed")
	}
	f.gitEnv = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	f.git(git, "-c", "init.defaultBranch=main", "init", "--quiet", ".")
}

// gitRun runs one git command in the fixture, looking the client up again.
func (f *syncFixture) gitRun(args ...string) []byte {
	f.t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		f.t.Skip("git not installed")
	}
	return f.git(git, args...)
}

// gitList is git's own listing of the checkout, which is exactly what a run
// feeds the ship pass.
func (f *syncFixture) gitList() []byte {
	f.t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		f.t.Skip("git not installed")
	}
	return f.git(git, gitListArgs()...)
}

// gitListing turns the source into a checkout and answers its listing, for the
// one-run tests.
func (f *syncFixture) gitListing() []byte {
	f.t.Helper()
	f.gitInit()
	return f.gitList()
}

// git runs one git command in the fixture's checkout and returns stdout.
func (f *syncFixture) git(git string, args ...string) []byte {
	f.t.Helper()
	env := f.gitEnv
	if env == nil {
		// A git call before gitInit (an added file, say) still has to ignore the
		// person's global configuration.
		env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	}
	cmd := exec.Command(git, args...)
	cmd.Dir = f.source
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// clearReplaced runs the production removal command the way the host would, with
// HOME pointed at the fixture's home.
func (f *syncFixture) clearReplaced(paths []byte) ([]byte, error) {
	f.t.Helper()
	command := replacedDirsCommand(filepath.ToSlash(filepath.Join(f.host.Root, f.rel)))
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Env = append(os.Environ(), "HOME="+filepath.Join(f.root, "home"))
	cmd.Stdin = bytes.NewReader(paths)
	return cmd.Output()
}

// runAsRun does what a run does for a checkout: decide the sync input for this
// checkout, run the plan, then record what was sent - the same three steps Run
// performs, through the same functions.
func (f *syncFixture) runAsRun(listing []byte) {
	f.t.Helper()
	f.runAsRunExcludes((Config{}).Excludes(), listing)
}

// runAsRunExcludes is the same, with an operator exclude list.
func (f *syncFixture) runAsRunExcludes(excludes []string, listing []byte) {
	f.t.Helper()
	if listing != nil {
		kept, err := f.deps.withoutExcludedParents(context.Background(), f.rsync, f.source, excludes, listing)
		if err != nil {
			f.t.Fatalf("filtering the listing: %v", err)
		}
		listing = kept
	}
	decision := f.deps.syncInput(context.Background(), f.host, f.dest, f.rel, f.source, SyncInput{
		Excludes: excludes,
		Listing:  listing,
	})
	replaced := f.deps.sendable(context.Background(), f.rsync, f.source, excludes, decision.Replaced)
	if err := f.deps.clearReplaced(context.Background(), f.host, f.dest, replaced); err != nil {
		f.t.Fatalf("removing the directories the checkout replaced: %v", err)
	}
	f.runPlan(decision.Input)
	if !decision.Record {
		// A path that is not a checkout has no listing to record, and a run that
		// could not reconcile writes none either, which is what Run does too.
		return
	}
	f.deps.recordSent(f.host, f.dest, f.rel, f.source, listing)
}

func (f *syncFixture) runPlan(in SyncInput) {
	f.t.Helper()
	steps := SyncPlan(f.rsync, f.source, f.dest, in)
	if len(steps) == 0 {
		f.t.Fatal("the plan is empty")
	}
	for _, step := range steps {
		runSyncStep(f.t, step)
	}
}

// runSyncStep runs one step against the local mirror and fails the test through
// the same rule a run applies, so the tolerated status is whatever
// stepError says it is rather than something this fixture decides.
func runSyncStep(t *testing.T, step Step) {
	t.Helper()
	cmd := exec.Command(step.Argv[0], step.Argv[1:]...)
	if step.Stdin != nil {
		cmd.Stdin = strings.NewReader(string(step.Stdin))
	}
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	exit := 0
	if errors.As(err, &exitErr) {
		exit = exitErr.ExitCode()
	}
	if ferr := stepError(step, exit, err); ferr != nil {
		t.Fatalf("rsync %v: %v\n%s", step.Argv[1:], ferr, out)
	}
}

// The two-pass sync against the installed rsync: git's listing ships, the
// second pass prunes what the checkout dropped, and the host's own build
// outputs survive it.
func TestTwoPassSyncShipsGitFilesAndPrunesTheMirror(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile(".gitignore", ".env.local\nnode_modules/\nbuild/\n")
	f.sourceFile("main.go", "package main\n")
	f.sourceFile("docs/a.md", "# one\n")
	f.sourceFile(".env.example", "API_URL=\n")
	// Ignored locally, so git never lists them.
	f.sourceFile(".env.local", "API_URL=secret\n")
	f.sourceFile("node_modules/pkg/index.js", "module.exports = 1\n")
	f.sourceFile("build/local.bin", "local build output\n")

	// The mirror carries a build output of its own and one file the checkout
	// no longer has.
	f.destFile(".gitignore", "build/\n")
	f.destFile("build/out.bin", "compiled on the host\n")
	f.destFile("stale.txt", "deleted locally\n")
	f.destFile("main.go", "package main // stale\n")

	listing := f.gitListing()
	for _, want := range []string{".env.example", ".gitignore", "docs/a.md", "main.go"} {
		if !strings.Contains(string(listing), want+"\x00") {
			t.Fatalf("git's listing does not name %s: %q", want, listing)
		}
	}
	for _, ignored := range []string{".env.local", "node_modules", "build/"} {
		if strings.Contains(string(listing), ignored) {
			t.Errorf("git's listing names the ignored path %s: %q", ignored, listing)
		}
	}

	f.runAsRun(listing)

	want := []string{".env.example", ".gitignore", "build/out.bin", "docs/a.md", "main.go"}
	if got := f.present(); !slices.Equal(got, want) {
		t.Errorf("mirror holds %v, want %v", got, want)
	}
	if got := f.read("main.go"); got != "package main\n" {
		t.Errorf("main.go = %q, want the local content", got)
	}
	if got := f.read("build/out.bin"); got != "compiled on the host\n" {
		t.Errorf("the host's build output changed to %q", got)
	}
	if got := f.read("docs/a.md"); got != "# one\n" {
		t.Errorf("docs/a.md = %q", got)
	}
	f.missing("stale.txt")
}

// Only the ship pass sends. The delete pass has to leave what the checkout
// dropped in place, because it is the pass that cannot tell a stale file from a
// build output the host made.
func TestTheShipPassAloneDeletesNothing(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile("main.go", "package main\n")
	f.destFile("stale.txt", "deleted locally\n")
	steps := SyncPlan(f.rsync, f.source, f.dest, SyncInput{
		Excludes: (Config{}).Excludes(),
		Listing:  []byte("main.go\x00"),
		Deletes:  []byte("stale.txt\x00"),
	})
	if len(steps) != 2 {
		t.Fatalf("steps = %d, want the delete pass and the ship pass", len(steps))
	}
	runSyncStep(t, steps[1])
	want := []string{"main.go", "stale.txt"}
	if got := f.present(); !slices.Equal(got, want) {
		t.Errorf("after the ship pass the mirror holds %v, want %v", got, want)
	}
}

// The listing can name a file removed between the git call and rsync, so the
// ship pass has to tolerate a path that is already gone.
func TestTheShipPassToleratesAListedFileThatIsGone(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile("keep.txt", "keep\n")
	f.runAsRun([]byte("keep.txt\x00removed.txt\x00"))
	if got := f.present(); !slices.Equal(got, []string{"keep.txt"}) {
		t.Errorf("mirror holds %v, want only keep.txt", got)
	}
}

// A path that is not a checkout gets one mirroring pass: the exclude list
// stands in for git's listing and --delete keeps the two sides equal.
func TestSyncOfAPathThatIsNotACheckoutMirrorsAndDeletes(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile("notes.md", "# notes\n")
	f.sourceFile(".env", "TOKEN=secret\n")
	f.sourceFile("node_modules/pkg/index.js", "module.exports = 1\n")
	f.sourceFile("secrets/server.pem", "-----BEGIN KEY-----\n")
	f.destFile("gone.txt", "removed locally\n")
	f.destFile("notes.md", "old\n")

	f.runAsRun(nil)

	if got := f.present(); !slices.Equal(got, []string{"notes.md"}) {
		t.Errorf("mirror holds %v, want only notes.md", got)
	}
	if got := f.read("notes.md"); got != "# notes\n" {
		t.Errorf("notes.md = %q, want the local content", got)
	}
}

// The operator's extra excludes reach rsync as filters, so a large local
// directory nobody configured is still skipped.
func TestExtraExcludesReachRsync(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile("notes.md", "# notes\n")
	f.sourceFile("datasets/imagenet.bin", "huge\n")
	f.runAsRunExcludes((Config{ExcludeExtra: []string{"datasets"}}).Excludes(), nil)
	if got := f.present(); !slices.Equal(got, []string{"notes.md"}) {
		t.Errorf("mirror holds %v, want the extra exclude to keep datasets out", got)
	}
}

// A mirror path can hold a space, a semicolon or a '$(' - a checkout named
// "notes; v2" is enough. rsync has to move the tree into such a path intact.
//
// The plan passes -s (--secluded-args), which sends the paths over rsync's own
// channel instead of letting the far side's shell parse them. rsync 3.2.3 is the
// accepted floor here and it does not protect by default (3.2.4 and later do),
// which is why the flag is explicit; this test is what proves the transfer still
// works with the flag on a path that would otherwise need quoting. The flag's
// presence in the argv is pinned separately in the plan test.
func TestAPathWithShellCharactersMirrorsIntact(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile("main.go", "package main\n")
	f.dest = filepath.Join(f.root, "home", "dot-remote", "weird name; $(echo hi)")
	if err := os.MkdirAll(f.dest, 0o755); err != nil {
		t.Fatal(err)
	}
	f.runAsRun(nil)
	if got := f.present(); !slices.Equal(got, []string{"main.go"}) {
		t.Errorf("mirror holds %v, want the tree intact under the odd path", got)
	}
	if got := f.read("main.go"); got != "package main\n" {
		t.Errorf("main.go = %q", got)
	}
	// Nothing the shell would have run made it to the filesystem.
	if entries, err := os.ReadDir(f.root); err != nil {
		t.Fatal(err)
	} else {
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "hi") || strings.Contains(entry.Name(), "echo") {
				t.Errorf("the path was evaluated by a shell: %s", entry.Name())
			}
		}
	}
}

// gitignore is not git's only ignore source. The reconcile asks git, so a rule
// in .git/info/exclude keeps what the host built when an adopted mirror is
// cleaned, while a file git does not claim leaves.
func TestAFirstRunKeepsWhatTheOtherIgnoreFilesCover(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile(".gitignore", "build/\n")
	f.sourceFile("main.go", "package main\n")
	f.gitInit()

	exclude := filepath.Join(f.source, ".git", "info", "exclude")
	if err := os.MkdirAll(filepath.Dir(exclude), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exclude, []byte("artifacts/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.destFile("main.go", "package main\n")
	f.destFile("artifacts/out.tar", "built on the host\n")
	f.destFile("stale.txt", "an older checkout's file\n")

	f.runAsRun(f.gitList())

	f.missing("stale.txt")
	if got := f.read("artifacts/out.tar"); got != "built on the host\n" {
		t.Errorf("the reconcile removed a file .git/info/exclude covers: %q", got)
	}
}

// The global excludes file is the third source, and git answers for it too.
func TestAFirstRunKeepsWhatTheGlobalExcludesFileCovers(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile("main.go", "package main\n")
	f.gitInit()

	globalIgnore := filepath.Join(f.root, "gitignore-global")
	if err := os.WriteFile(globalIgnore, []byte("vendor/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	globalConfig := filepath.Join(f.root, "gitconfig")
	if err := os.WriteFile(globalConfig, []byte("[core]\n\texcludesFile = "+globalIgnore+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", globalConfig)

	f.destFile("main.go", "package main\n")
	f.destFile("vendor/lib.a", "vendored on the host\n")
	f.destFile("stale.txt", "an older checkout's file\n")

	f.runAsRun(f.gitList())

	f.missing("stale.txt")
	if got := f.read("vendor/lib.a"); got != "vendored on the host\n" {
		t.Errorf("the reconcile removed a globally ignored file: %q", got)
	}
}

// The first run of a mirror this machine has no record of is where the old
// ignore-file prune could keep a file for good: it protected what `*.lock`
// matched, the run then recorded a listing without the deleted lock file, and
// the file was never a candidate again. The reconcile asks git instead, and git
// says the negation re-includes Cargo.lock, so it goes - while the ignored build
// output beside it stays.
func TestAFirstRunDeletesAStaleFileGitDoesNotIgnore(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile(".gitignore", "*.lock\n!Cargo.lock\nbuild/\n")
	f.sourceFile("main.go", "package main\n")
	f.gitInit()

	// An adopted mirror: a lock file that was sent once and is deleted here, and
	// a build output the host made under a rule git does cover.
	f.destFile("Cargo.lock", "name = \"one\"\n")
	f.destFile("build/app.o", "compiled there\n")

	f.runAsRun(f.gitList())

	f.missing("Cargo.lock")
	if got := f.read("build/app.o"); got != "compiled there\n" {
		t.Errorf("the reconcile removed the host's build output: %q", got)
	}
}

// A path git still lists but this machine no longer has on disk is gone: `rm
// old.go` without staging the deletion leaves it in `git ls-files --cached`, so
// the ship pass skips it with --ignore-missing-args and the mirror keeps the
// copy an earlier checkout sent. On a first run nothing else names it either,
// because a candidate is a path this checkout does not list.
func TestAFirstRunDeletesATrackedFileThatIsGoneFromDisk(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile("main.go", "package main\n")
	f.sourceFile("old.go", "package main\n")
	f.gitInit()
	f.gitRun("add", "old.go", "main.go")
	if listing := f.gitList(); !slices.Contains(strings.Split(string(listing), "\x00"), "old.go") {
		t.Fatalf("git does not list old.go, so the case under test is not here: %q", listing)
	}

	// The file leaves the disk and stays in git's listing.
	if err := os.Remove(filepath.Join(f.source, "old.go")); err != nil {
		t.Fatal(err)
	}
	f.destFile("old.go", "package main\n")
	f.destFile("main.go", "package main\n")

	f.runAsRun(f.gitList())

	f.missing("old.go")
	if got := f.read("main.go"); got != "package main\n" {
		t.Errorf("the run removed a file this machine still has: %q", got)
	}
}

// A symlink this checkout sent and then deleted leaves an adopted mirror too:
// the listing has to ask for links as well as files, and has to leave them
// un-followed so a mirror link pointing at a directory cannot walk the reconcile
// somewhere else.
func TestAFirstRunDeletesAStaleSymlink(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile("main.go", "package main\n")
	f.gitInit()

	link := filepath.Join(f.dest, "current")
	if err := os.Symlink("releases/one", link); err != nil {
		t.Skipf("symlinks unavailable here: %v", err)
	}
	f.destFile("main.go", "package main\n")

	f.runAsRun(f.gitList())

	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Errorf("the reconcile left the stale symlink on the mirror: %v", err)
	}
	if got := f.read("main.go"); got != "package main\n" {
		t.Errorf("the reconcile removed a file this machine still has: %q", got)
	}
}

// The tests below run a checkout twice, through the same decision a run makes
// (syncInput), and delete something between the runs. That is the only
// shape that can tell what the mirror loses from what it keeps: the first run
// leaves a record of what was sent, the second subtracts.

// An ignore file is not a filter file. rsync reads its patterns as plain
// excludes and cannot express git's `!` negation, so a delete pass built from
// .gitignore protects what `*.lock` matches: a Cargo.lock this machine sent once
// and then deleted stayed on the mirror, where the next build used a file the
// checkout no longer has. The sent listing never reads the ignore file, so the
// file this machine no longer has is the file the mirror loses.
func TestANegatedIgnoreRuleNoLongerKeepsADeletedFileOnTheMirror(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile(".gitignore", "*.lock\n!Cargo.lock\nbuild/\n")
	f.sourceFile("main.go", "package main\n")
	f.sourceFile("Cargo.lock", "name = \"one\"\n")
	f.gitInit()
	if listing := f.gitList(); !slices.Contains(strings.Split(string(listing), "\x00"), "Cargo.lock") {
		t.Fatalf("git does not list Cargo.lock, so the negation is not the case under test: %q", listing)
	}

	f.runAsRun(f.gitList())
	if got := f.read("Cargo.lock"); got != "name = \"one\"\n" {
		t.Fatalf("the first run sent %q, want the lock file", got)
	}

	if err := os.Remove(filepath.Join(f.source, "Cargo.lock")); err != nil {
		t.Fatal(err)
	}
	f.runAsRun(f.gitList())
	f.missing("Cargo.lock")
}

// A file force-added under an ignored directory is in git's listing, so the
// ship pass sent it, and deleting it here has to delete it there. The directory
// pattern that keeps the rest of `out/` home must not protect a file this same
// machine sent, and it must still keep the rest of the directory home.
func TestAForceAddedFileUnderAnIgnoredDirectoryIsRemovedWhenDeleted(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile(".gitignore", "out/\n")
	f.sourceFile("main.go", "package main\n")
	f.sourceFile("out/keep.txt", "generated here, never sent\n")
	f.sourceFile("out/sent.txt", "force-added\n")
	f.gitInit()
	f.gitRun("add", "-f", "out/sent.txt")
	if listing := f.gitList(); !strings.Contains(string(listing), "out/sent.txt\x00") {
		t.Fatalf("git does not list the force-added file: %q", listing)
	}

	f.runAsRun(f.gitList())
	if got := f.read("out/sent.txt"); got != "force-added\n" {
		t.Fatalf("the first run sent %q, want the force-added file", got)
	}

	if err := os.Remove(filepath.Join(f.source, "out", "sent.txt")); err != nil {
		t.Fatal(err)
	}
	f.runAsRun(f.gitList())
	f.missing("out/sent.txt")
	if got := f.present(); slices.Contains(got, "out/keep.txt") {
		t.Errorf("the ship pass sent a file .gitignore covers: %v", got)
	}
}

// A build output the host made is not a candidate for deletion, because the
// delete pass names the paths this machine sent instead of asking rsync to prune
// everything the checkout no longer holds.
func TestAnIgnoredBuildOutputOnTheMirrorSurvivesTheDeletePass(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile(".gitignore", "build/\n")
	f.sourceFile("main.go", "package main\n")
	f.sourceFile("notes.md", "sent once\n")
	f.gitInit()
	f.runAsRun(f.gitList())

	f.destFile("build/app.o", "compiled there\n")
	if err := os.Remove(filepath.Join(f.source, "notes.md")); err != nil {
		t.Fatal(err)
	}
	f.runAsRun(f.gitList())

	f.missing("notes.md")
	if got := f.read("build/app.o"); got != "compiled there\n" {
		t.Errorf("the delete pass removed the host's build output: %q", got)
	}
}

// The same two directions at depth: git honors an ignore file in any directory,
// and the reconcile asks git about every path, so a nested file this machine sent
// and deleted leaves the mirror while a build output under the same nested rule
// stays.
func TestANestedIgnoreFileLetsAStaleFileGoAndKeepsABuildOutput(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile(".gitignore", "build/\n")
	f.sourceFile("sub/.gitignore", "build/\n*.tmp\n")
	f.sourceFile("sub/src/main.go", "package main\n")
	f.sourceFile("sub/notes.md", "sent once\n")
	f.gitInit()
	f.runAsRun(f.gitList())

	f.destFile("sub/build/app.o", "compiled there\n")
	if err := os.Remove(filepath.Join(f.source, "sub", "notes.md")); err != nil {
		t.Fatal(err)
	}
	f.runAsRun(f.gitList())

	f.missing("sub/notes.md")
	if got := f.read("sub/build/app.o"); got != "compiled there\n" {
		t.Errorf("the delete pass removed a build output under a nested ignore file: %q", got)
	}
}

// The record names the mirror it describes, not the name a config file gives the
// host. Repointing the host's root keeps the host name and the relative path, so
// the two mirrors share one record file - and its paths belong to the old
// mirror. Acting on it would delete a file from a mirror this machine never fed.
func TestARecordWrittenForAnotherRootDoesNotDeleteFromThisMirror(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile(".gitignore", "out/\n")
	f.sourceFile("main.go", "package main\n")
	f.sourceFile("out/sent.txt", "force-added\n")
	f.gitInit()
	f.gitRun("add", "-f", "out/sent.txt")

	// The record now names out/sent.txt, and the checkout drops it: out of git's
	// listing, gone from disk.
	f.runAsRun(f.gitList())
	f.gitRun("rm", "-q", "--cached", "out/sent.txt")
	if err := os.Remove(filepath.Join(f.source, "out", "sent.txt")); err != nil {
		t.Fatal(err)
	}

	// The host's root moves: same host name, same relative path, another mirror.
	f.host.Root = "dot-remote2"
	f.dest = filepath.Join(f.root, "home", "dot-remote2", "one")
	if err := os.MkdirAll(f.dest, 0o755); err != nil {
		t.Fatal(err)
	}
	// Something the host built there, at the path the old record names.
	f.destFile("out/sent.txt", "built there\n")

	f.runAsRun(f.gitList())

	if got := f.read("out/sent.txt"); got != "built there\n" {
		t.Errorf("the record of another mirror deleted %q from this one", got)
	}
	if !strings.Contains(f.errs.String(), "was written for another mirror") {
		t.Errorf("stderr does not say the record describes another mirror:\n%s", f.errs.String())
	}
}

// A directory the checkout turns into a file is an ordinary git change, and the
// ship pass cannot make way for the file while the mirror still holds the old
// directory: rsync fails with "could not make way for new regular file", and it
// used to fail before the delete pass that would have run. --force replaces the
// directory with the file the listing names.
func TestADirectoryReplacedByAFileIsReplacedOnTheMirror(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile("main.go", "package main\n")
	f.sourceFile("item/old.txt", "old\n")
	f.gitInit()
	f.runAsRun(f.gitList())
	if got := f.read("item/old.txt"); got != "old\n" {
		t.Fatalf("the first run sent %q, want the file under the directory", got)
	}

	if err := os.RemoveAll(filepath.Join(f.source, "item")); err != nil {
		t.Fatal(err)
	}
	f.sourceFile("item", "now a file\n")

	f.runAsRun(f.gitList())

	if got := f.read("item"); got != "now a file\n" {
		t.Errorf("the mirror has %q at item, want the file", got)
	}
}

// The same shape with a symlink, which the ship pass sends as a link.
func TestADirectoryReplacedByASymlinkIsReplacedOnTheMirror(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile("main.go", "package main\n")
	f.sourceFile("item/old.txt", "old\n")
	f.gitInit()
	f.runAsRun(f.gitList())

	if err := os.RemoveAll(filepath.Join(f.source, "item")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("main.go", filepath.Join(f.source, "item")); err != nil {
		t.Skipf("symlinks unavailable here: %v", err)
	}

	f.runAsRun(f.gitList())

	info, err := os.Lstat(filepath.Join(f.dest, "item"))
	if err != nil {
		t.Fatalf("stat the mirror's item: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the mirror's item is %v, want a symlink", info.Mode())
	}
	target, err := os.Readlink(filepath.Join(f.dest, "item"))
	if err != nil || target != "main.go" {
		t.Errorf("the mirror's item points at %q (%v), want main.go", target, err)
	}
}

// --force is what replaces a directory that still holds something the delete pass
// did not name - a build output the host made inside it. That is the only case it
// acts on: everything the checkout left alone keeps its files.
func TestADirectoryReplacedByAFileGoesEvenWithABuildOutputInside(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile("main.go", "package main\n")
	f.sourceFile("item/old.txt", "old\n")
	f.sourceFile("keep/kept.txt", "kept\n")
	f.gitInit()
	f.runAsRun(f.gitList())
	f.destFile("item/build.o", "built on the host\n")
	f.destFile("keep/built.o", "built on the host\n")

	if err := os.RemoveAll(filepath.Join(f.source, "item")); err != nil {
		t.Fatal(err)
	}
	f.sourceFile("item", "now a file\n")

	f.runAsRun(f.gitList())

	if got := f.read("item"); got != "now a file\n" {
		t.Errorf("the mirror has %q at item, want the file", got)
	}
	if got := f.read("keep/built.o"); got != "built on the host\n" {
		t.Errorf("--force reached outside the path it replaced: %q", got)
	}
}

// The reverse shape, which has to keep working: a file the checkout turns into a
// directory.
func TestAFileReplacedByADirectoryIsReplacedOnTheMirror(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile("main.go", "package main\n")
	f.sourceFile("item", "was a file\n")
	f.gitInit()
	f.runAsRun(f.gitList())
	if got := f.read("item"); got != "was a file\n" {
		t.Fatalf("the first run sent %q, want the file", got)
	}

	if err := os.Remove(filepath.Join(f.source, "item")); err != nil {
		t.Fatal(err)
	}
	f.sourceFile("item/a.txt", "now a directory\n")

	f.runAsRun(f.gitList())

	if got := f.read("item/a.txt"); got != "now a directory\n" {
		t.Errorf("the mirror has %q under item, want the directory", got)
	}
}

// A directory the checkout deletes outright names files whose parent went with
// them, and rsync says 24 for that ("some files vanished"). The deletion happens,
// so the run has to go on rather than fail and repeat itself forever - and the
// host's own build output under the same directory is not named, so it stays.
func TestADeletedDirectoryLosesItsFilesAndKeepsWhatTheHostBuilt(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile("main.go", "package main\n")
	f.sourceFile("item/one.txt", "one\n")
	f.sourceFile("item/two.txt", "two\n")
	f.gitInit()
	f.runAsRun(f.gitList())
	if got := f.read("item/one.txt"); got != "one\n" {
		t.Fatalf("the first run sent %q", got)
	}
	f.destFile("item/build.o", "built on the host\n")

	if err := os.RemoveAll(filepath.Join(f.source, "item")); err != nil {
		t.Fatal(err)
	}

	// The run has to succeed: rsync's 24 is the answer this step asked for.
	f.runAsRun(f.gitList())

	f.missing("item/one.txt")
	f.missing("item/two.txt")
	if got := f.read("item/build.o"); got != "built on the host\n" {
		t.Errorf("the delete pass removed the host's build output: %q", got)
	}
}

// The replacement is not staged yet: git still lists item/old.txt beside the new
// file item, and rsync cannot stat a path under a file. The ship list drops it.
func TestAnUnstagedReplacementOfATrackedDirectoryStillSyncs(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile("main.go", "package main\n")
	f.sourceFile("item/old.txt", "old\n")
	f.gitInit()
	f.gitRun("add", "-A")
	f.runAsRun(f.gitList())

	if err := os.RemoveAll(filepath.Join(f.source, "item")); err != nil {
		t.Fatal(err)
	}
	f.sourceFile("item", "now a file\n")
	listing := f.gitList()
	if !strings.Contains(string(listing), "item/old.txt") {
		t.Fatalf("the fixture is wrong: git no longer lists the unstaged deletion:\n%q", listing)
	}

	f.runAsRun(listing)

	if got := f.read("item"); got != "now a file\n" {
		t.Errorf("the mirror has %q at item, want the file", got)
	}
	if got := f.read("main.go"); got != "package main\n" {
		t.Errorf("main.go on the mirror is %q", got)
	}
}

// What the host built inside the replaced directory is on the exclude list, and
// an exclude protects on the receiving side, so --force alone cannot make way.
// The directory the checkout replaced goes by name; the same names elsewhere stay.
func TestAReplacedDirectoryHoldingExcludedBuildOutputIsReplaced(t *testing.T) {
	for _, kind := range []string{"file", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			f := newSyncFixture(t)
			f.sourceFile("main.go", "package main\n")
			f.sourceFile("item/old.txt", "old\n")
			f.sourceFile("other/keep.txt", "keep\n")
			f.gitInit()
			f.runAsRun(f.gitList())
			f.destFile("item/target/debug/app", "built\n")
			f.destFile("item/node_modules/x/index.js", "built\n")
			f.destFile("other/target/debug/app", "built elsewhere\n")

			if err := os.RemoveAll(filepath.Join(f.source, "item")); err != nil {
				t.Fatal(err)
			}
			if kind == "file" {
				f.sourceFile("item", "now a file\n")
			} else if err := os.Symlink("main.go", filepath.Join(f.source, "item")); err != nil {
				t.Fatal(err)
			}

			f.runAsRun(f.gitList())

			info, err := os.Lstat(filepath.Join(f.dest, "item"))
			if err != nil {
				t.Fatalf("item on the mirror: %v", err)
			}
			if info.IsDir() {
				t.Fatal("the mirror still holds the directory the checkout replaced")
			}
			if got := f.read("other/target/debug/app"); got != "built elsewhere\n" {
				t.Errorf("a build output outside the replaced directory is %q, want it untouched", got)
			}
			if got := f.read("other/keep.txt"); got != "keep\n" {
				t.Errorf("other/keep.txt is %q", got)
			}
			if !strings.Contains(f.errs.String(), "which the mirrored path now has as a file") {
				t.Errorf("stderr does not report the removed directory:\n%s", f.errs.String())
			}
		})
	}
}

// With a record, only a path this machine did not send under that name last
// time can be a directory on the mirror, so an ordinary run asks about nothing.
func TestReplacedCandidatesAreOnlyWhatIsNewSinceTheRecord(t *testing.T) {
	src := t.TempDir()
	for _, rel := range []string{"a.go", "b.go", "dir/c.go"} {
		full := filepath.Join(src, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	listing := []byte("a.go\x00b.go\x00dir/c.go\x00gone.go\x00dir\x00")
	if got := string(replacedCandidates(src, listing, []byte("a.go\x00dir/c.go\x00"))); got != "b.go\x00" {
		t.Errorf("with a record the candidates are %q, want only the new file", got)
	}
	if got := string(replacedCandidates(src, listing, nil)); got != "a.go\x00b.go\x00dir/c.go\x00" {
		t.Errorf("with no record the candidates are %q, want every listed file on disk and no directory", got)
	}
	if got := replacedCandidates(src, []byte("a.go\x00"), []byte("a.go\x00")); got != nil {
		t.Errorf("an unchanged listing has candidates %q, want none", got)
	}
	if got := shipListing(src, []byte{}); got == nil {
		t.Error("an empty listing became nil, which a run reads as a path that is not a checkout")
	}
}

// A path the exclude list covers is never sent, so the host's copy is not this
// run's to remove. rsync itself answers which candidates it sends, so anchors,
// `**` and the template include mean here what they mean in the send pass.
func TestOnlyPathsRsyncWouldSendAreClearedOnTheHost(t *testing.T) {
	f := newSyncFixture(t)
	for _, rel := range []string{"artifacts/a/b/report", "pkg/target/note", "keys/id.pem", "pkg/build", "plain", ".env.example"} {
		f.sourceFile(rel, "x")
	}
	candidates := []byte("artifacts/a/b/report\x00pkg/target/note\x00keys/id.pem\x00pkg/build\x00plain\x00.env.example\x00")
	excludes := (Config{ExcludeExtra: []string{"artifacts/**/report", "/build"}}).Excludes()

	got := string(f.deps.sendable(context.Background(), f.rsync, f.source, excludes, candidates))

	// pkg/target/note is in: with a file list rsync tests the listed name, not
	// the directories above it, which is also how the send pass ships a tracked
	// file under a directory the exclude list names.
	if want := "pkg/target/note\x00pkg/build\x00plain\x00.env.example\x00"; got != want {
		t.Errorf("rsync would send %q, want %q: a recursive glob and a key stay out, an anchored /build does not cover pkg/build, and the template is included", got, want)
	}
}

// An excluded directory on the host survives a checkout that grows a file of
// the same name, end to end.
func TestAnExcludedDirectoryOnTheHostSurvivesAFileOfTheSameName(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile("main.go", "package main\n")
	f.gitInit()
	excludes := (Config{ExcludeExtra: []string{"artifacts/**/report"}}).Excludes()
	f.runAsRunExcludes(excludes, f.gitList())
	f.destFile("artifacts/a/b/report/results.bin", "results\n")

	f.sourceFile("artifacts/a/b/report", "now a file here\n")
	f.runAsRunExcludes(excludes, f.gitList())

	if got := f.read("artifacts/a/b/report/results.bin"); got != "results\n" {
		t.Errorf("the excluded directory on the host holds %q, want it untouched", got)
	}
}

// A parent that is a symlink on the mirror points outside it. The removal must
// not follow it, even though the checkout now has a directory there.
func TestTheReplacedDirectoryRemovalDoesNotFollowAParentSymlink(t *testing.T) {
	f := newSyncFixture(t)
	outside := filepath.Join(f.root, "shared-assets")
	if err := os.MkdirAll(filepath.Join(outside, "icons"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "icons", "keep.png"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(f.dest, "assets")); err != nil {
		t.Fatal(err)
	}
	f.destFile("inside/icons/old.png", "old")

	removed, err := f.clearReplaced([]byte("assets/icons\x00inside/icons\x00"))
	if err != nil {
		t.Fatalf("the removal command failed: %v", err)
	}
	if got := string(removed); got != "inside/icons\x00" {
		t.Errorf("removed %q, want only the directory inside the mirror", got)
	}
	if _, err := os.Stat(filepath.Join(outside, "icons", "keep.png")); err != nil {
		t.Errorf("the directory outside the mirror was touched: %v", err)
	}
}

// git lists a file wherever it is tracked, and a file list makes rsync test only
// the listed name. A tracked file under a directory the exclude list names must
// stay home all the same: that is where secrets and agent state live.
func TestATrackedFileUnderAnExcludedDirectoryStaysHome(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile("main.go", "package main\n")
	f.sourceFile(".maru/secrets/token.json", "secret\n")
	f.sourceFile("pkg/node_modules/dep/index.js", "dep\n")
	f.sourceFile("pkg/keep.go", "package pkg\n")
	f.gitInit()
	f.gitRun("add", "-A", "-f")
	listing := f.gitList()
	if !strings.Contains(string(listing), ".maru/secrets/token.json") {
		t.Fatalf("the fixture is wrong: git does not list the tracked secret:\n%q", listing)
	}

	f.runAsRun(listing)

	f.missing(".maru/secrets/token.json")
	f.missing("pkg/node_modules/dep/index.js")
	if got := f.read("pkg/keep.go"); got != "package pkg\n" {
		t.Errorf("pkg/keep.go on the mirror is %q", got)
	}
	if !strings.Contains(f.errs.String(), "under a directory the exclude list names") {
		t.Errorf("stderr does not say files stayed home:\n%s", f.errs.String())
	}
}

// A mirror that is itself a symlink resolves somewhere else, and the removal
// must not act there.
func TestTheReplacedDirectoryRemovalLeavesASymlinkedMirrorAlone(t *testing.T) {
	f := newSyncFixture(t)
	elsewhere := filepath.Join(f.root, "elsewhere")
	if err := os.MkdirAll(filepath.Join(elsewhere, "item"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(elsewhere, "item", "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(f.dest); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, f.dest); err != nil {
		t.Fatal(err)
	}

	removed, err := f.clearReplaced([]byte("item\x00"))
	if err != nil {
		t.Fatalf("the removal command failed: %v", err)
	}
	if len(removed) != 0 {
		t.Errorf("removed %q through a symlinked mirror, want nothing", removed)
	}
	if _, err := os.Stat(filepath.Join(elsewhere, "item", "keep.txt")); err != nil {
		t.Errorf("the directory behind the symlink was touched: %v", err)
	}
}

// rsync prints a newline in a name as \#012, which is also a name a file can
// really have. Each name is judged on its own, so the real one is kept and its
// escaped twin is not.
func TestANameRsyncEscapesIsJudgedOnItsOwn(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile("a\nb", "x")
	f.sourceFile("plain", "x")
	kept, err := f.deps.rsyncKeeps(context.Background(), f.rsync, f.source, nil, []byte("a\nb\x00a\\#012b\x00plain\x00"))
	if err != nil {
		t.Fatalf("rsyncKeeps: %v", err)
	}
	if len(kept) != 2 || !kept["a\nb"] || !kept["plain"] || kept["a\\#012b"] {
		t.Errorf("kept %v, want the real newline name and plain, and not the escaped twin", kept)
	}
}

// A directory name rsync cannot print as itself is judged on its own, so its
// files are sent rather than left home as if the exclude list covered them.
func TestAFileUnderADirectoryNameRsyncCannotPrintIsSent(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile(`back\slash/keep.txt`, "keep")
	f.runAsRun(f.gitListing())
	if got := f.present(); !slices.Equal(got, []string{`back\slash/keep.txt`}) {
		t.Errorf("mirror holds %v, want the file under the backslash directory", got)
	}
}

// A record this run could not save is made unusable: keeping it would leave the
// next run subtracting from a listing that never reached the mirror, and a file
// this run sent and the checkout lost before the next one would never enter a
// deletion list.
func TestAFailedRecordWriteMakesTheNextRunReconcile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	f := newSyncFixture(t)
	f.sourceFile("keep.txt", "keep")
	f.runAsRun(f.gitListing())
	if got := f.present(); !slices.Equal(got, []string{"keep.txt"}) {
		t.Fatalf("first run mirrored %v", got)
	}

	// The next run sends a new file and cannot save the record: the state
	// directory is readable, so the record it has is used, but not writable.
	f.sourceFile("n.txt", "new")
	if err := os.Chmod(f.deps.SentRoot, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.deps.SentRoot, 0o755) })
	f.runAsRun(f.gitList())
	if !strings.Contains(f.errs.String(), "discarded the older record and the next run there reconciles the mirror instead") {
		t.Fatalf("stderr does not say the record was discarded:\n%s", f.errs.String())
	}

	// The file leaves the checkout before the next run, which only a
	// reconciliation can see.
	if err := os.Remove(filepath.Join(f.source, "n.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f.deps.SentRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	f.runAsRun(f.gitList())
	f.missing("n.txt")
	if got := f.present(); !slices.Equal(got, []string{"keep.txt"}) {
		t.Errorf("mirror holds %v, want only keep.txt", got)
	}
}

// When the state directory refuses both the write and the discard, nothing this
// run does can make the next run reconcile, so the warning has to name the file
// a person removes instead.
func TestARecordThatCannotBeDiscardedNamesTheFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory and file")
	}
	f := newSyncFixture(t)
	f.sourceFile("keep.txt", "keep")
	f.runAsRun(f.gitListing())
	sentPath := f.deps.sentPath(f.host, f.rel)
	if _, err := os.Stat(sentPath); err != nil {
		t.Fatalf("the first run recorded nothing at %s: %v", sentPath, err)
	}

	// Unwritable file in an unwritable directory: the temp write is refused, the
	// removal is refused, and emptying the file is refused with it.
	f.sourceFile("n.txt", "new")
	if err := os.Chmod(sentPath, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f.deps.SentRoot, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(sentPath, 0o644)
		_ = os.Chmod(f.deps.SentRoot, 0o755)
	})

	f.runAsRun(f.gitList())
	if !strings.Contains(f.errs.String(), "delete "+sentPath+" before the next run there") {
		t.Fatalf("stderr does not name the record file to delete:\n%s", f.errs.String())
	}
}

// localRsyncRunner runs a plan's argv the way the fixture's local host would:
// rsync's `buildbox:<path>` destination becomes the fixture's own path.
func localRsyncRunner() Execer {
	return func(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, syscall.Signal, error) {
		local := append([]string{}, argv...)
		for i, arg := range local {
			if rest, ok := strings.CutPrefix(arg, "buildbox:"); ok {
				local[i] = rest
			}
		}
		cmd := exec.CommandContext(ctx, local[0], local[1:]...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
		err := cmd.Run()
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), 0, nil
		}
		return 0, 0, err
	}
}

// A mirror of a path that is not a checkout, whose directory became a file: the
// directory holds an excluded name, so --delete cannot make way for the file.
// The directory goes by name, as the git path's delete pass removes it, and the
// pass runs once more.
func TestANonGitMirrorReplacesADirectoryHoldingAnExcludedName(t *testing.T) {
	f := newSyncFixture(t)
	f.sourceFile("pkg", "now a file")
	f.write(f.dest, "pkg/node_modules/x/f", "old")
	deps := f.deps
	deps.Exec = localRsyncRunner()
	err := deps.sync(context.Background(), f.host, f.dest, f.rsync, f.source, SyncInput{Excludes: []string{"node_modules"}})
	if err != nil {
		t.Fatalf("sync = %v\n%s", err, f.errs.String())
	}
	if got := f.read("pkg"); got != "now a file" {
		t.Errorf("mirror holds %q at pkg", got)
	}
	// pkg is a file here, so the excluded name cannot be left behind: the stat
	// fails because no path runs through a regular file.
	if _, err := os.Stat(filepath.Join(f.dest, "pkg", "node_modules")); !errors.Is(err, syscall.ENOTDIR) && !os.IsNotExist(err) {
		t.Errorf("the stale directory is still on the mirror: %v", err)
	}
	if !strings.Contains(f.errs.String(), "which the mirrored path now has as a file") {
		t.Errorf("stderr does not report the removed directory:\n%s", f.errs.String())
	}
}

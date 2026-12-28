package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeLaunchctl answers bootout with 0 and print with the given statuses in
// turn, repeating the last one.
func fakeLaunchctl(t *testing.T, printErr error, printCodes ...int) *[]string {
	t.Helper()
	var calls []string
	oldRun, oldLaunchd, oldPoll := noindexLaunchctl, noindexLaunchd, noindexPollInterval
	t.Cleanup(func() { noindexLaunchctl, noindexLaunchd, noindexPollInterval = oldRun, oldLaunchd, oldPoll })
	noindexLaunchd, noindexPollInterval = true, time.Millisecond
	noindexLaunchctl = func(_ context.Context, args ...string) (int, error) {
		calls = append(calls, args[0])
		if args[0] != "print" {
			return 0, nil
		}
		if printErr != nil {
			return 0, printErr
		}
		code := printCodes[0]
		if len(printCodes) > 1 {
			printCodes = printCodes[1:]
		}
		return code, nil
	}
	return &calls
}

// leftoverPlist installs a plist in a temp HOME, without --home, so uninstall
// takes the launchctl path.
func leftoverPlist(t *testing.T) string {
	t.Helper()
	t.Setenv("COLUMNS", "") // assertions below expect unwrapped report lines
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	plist := noindexPlistPath(home)
	if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plist, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return plist
}

// launchd answers "no such service" once the job is gone, and "no such
// domain" when the user has no GUI session (over SSH), where a GUI-only job
// cannot be loaded either.
func TestNoindexUninstallRemovesPlistOnceLaunchdDropsTheJob(t *testing.T) {
	for _, gone := range []int{launchctlNoSuchService, launchctlNoSuchDomain} {
		plist := leftoverPlist(t)
		calls := fakeLaunchctl(t, nil, 0, 0, gone)
		out, _, err := runDotForTest("--color=never", "noindex", "uninstall")
		if err != nil || !strings.Contains(out, "noindex LaunchAgent removed") {
			t.Fatalf("uninstall (print exits %d): out=%q err=%v", gone, out, err)
		}
		if _, err := os.Stat(plist); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("plist still present after print exited %d: %v", gone, err)
		}
		if got := strings.Join(*calls, " "); got != "bootout print print print" {
			t.Fatalf("launchctl calls = %q, want bootout then print until the job is gone", got)
		}
	}
}

// A job that stays loaded, a print that fails for another reason, and a probe
// that cannot run all leave the plist in place and say how to finish.
func TestNoindexUninstallKeepsPlistWhenRemovalIsUnconfirmed(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		code int
		want string
	}{
		"still loaded":     {code: 0, want: "still loaded"},
		"unexpected print": {code: 5, want: "exited 5"},
		"probe failed":     {err: errors.New(`exec: "launchctl": executable file not found in $PATH`), want: "could not check"},
	} {
		t.Run(name, func(t *testing.T) {
			plist := leftoverPlist(t)
			fakeLaunchctl(t, tc.err, tc.code)
			out, _, err := runDotForTest("--color=never", "noindex", "uninstall")
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "plist is kept") {
				t.Fatalf("uninstall: out=%q err=%v, want an error naming %q", out, err, tc.want)
			}
			if _, err := os.Stat(plist); err != nil {
				t.Fatalf("plist removed although the job may still be loaded: %v", err)
			}
		})
	}
}

// A home whose default roots cannot even be checked is an incomplete scan,
// not a clean one.
func TestNoindexReportsIncompleteScan(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can traverse any directory")
	}
	t.Setenv("COLUMNS", "")
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, "workspace"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(home, 0o755) })
	out, stderr, err := runDotForTest("--home", home, "--color=never", "noindex")
	if err != nil || out != "" || !strings.Contains(stderr, "could not be read") || !strings.Contains(stderr, "permission denied") || !strings.Contains(stderr, "ls -ld") {
		t.Fatalf("noindex on an unreadable home: out=%q stderr=%q err=%v", out, stderr, err)
	}
}

func TestNoindexEscapesPathsAndSeparatesWarnings(t *testing.T) {
	t.Setenv("COLUMNS", "")
	home := t.TempDir()
	dir := filepath.Join(home, "workspace", "one\ntwo")
	if err := os.MkdirAll(filepath.Join(dir, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".git", filepath.Join(dir, ".git")); err != nil {
		t.Fatal(err)
	}
	// A loop in a typed path also exercises the error returned by Resolve.
	loop := filepath.Join(dir, ".git")
	_, _, err := runDotForTest("--home", home, "noindex", loop)
	if err == nil || strings.Contains(err.Error(), "one\ntwo") || !strings.Contains(err.Error(), `one\ntwo`) {
		t.Errorf("unescaped argument error: %v", err)
	}
	writeCLITestFile(t, filepath.Join(dir, "other", ".git"), "gitdir: ../.git\n")
	out, stderr, err := runDotForTest("--home", home, "--color=never", "noindex", "-v")
	if err != nil || strings.Contains(out+stderr, "one\ntwo") || !strings.Contains(out, `one\ntwo/dist`) ||
		!strings.Contains(stderr, `one\ntwo/.git`) || !strings.Contains(stderr, "ls -ld") || strings.Contains(out, "ls -ld") {
		t.Fatalf("out=%q stderr=%q err=%v", out, stderr, err)
	}
}

func TestNoindexWarnsOnPlistProbeFailure(t *testing.T) {
	t.Setenv("COLUMNS", "")
	home := t.TempDir()
	writeCLITestFile(t, filepath.Join(home, "Library"), "not a directory")
	_, stderr, err := runDotForTest("--home", home, "noindex", t.TempDir())
	if err != nil || !strings.Contains(stderr, noindexLabel+".plist") || !strings.Contains(stderr, "ls -ld") {
		t.Fatalf("plist probe failure: stderr=%q err=%v", stderr, err)
	}
}

func TestNoindexControlInHomeDoesNotProduceUnsafeCommand(t *testing.T) {
	t.Setenv("COLUMNS", "")
	home := filepath.Join(t.TempDir(), "first\nsecond")
	writeCLITestFile(t, noindexPlistPath(home), "keep")
	_, stderr, err := runDotForTest("--home", home, "noindex")
	if err != nil || strings.Contains(stderr, "first\nsecond") || strings.Contains(stderr, "dot --home") || !strings.Contains(stderr, "control characters") {
		t.Fatalf("unsafe uninstall hint: stderr=%q err=%v", stderr, err)
	}
	out, _, err := runDotForTest("--home", home, "noindex", "uninstall", "--dry-run")
	if err != nil || !strings.Contains(out, `first\nsecond`) || strings.Contains(out, "first\nsecond") {
		t.Fatalf("unsafe preview: out=%q err=%v", out, err)
	}
}

func TestNoindexVirtualenvAdvice(t *testing.T) {
	t.Setenv("COLUMNS", "")
	for _, name := range []string{"venv", "env"} {
		home := t.TempDir()
		writeCLITestFile(t, filepath.Join(home, "workspace", name, "pyvenv.cfg"), "")
		for _, mode := range []string{"--verbose=true", "--verbose=false"} {
			out, _, err := runDotForTest("--home", home, "noindex", mode)
			if err != nil || !strings.Contains(out, "recreate") || !strings.Contains(out, ".venv") ||
				!strings.Contains(out, "Search Privacy") || strings.Contains(out, "move them") {
				t.Fatalf("%s %s: out=%q err=%v", name, mode, out, err)
			}
		}
	}
}

// ~/link/.. is the parent of the link's target, so a home whose workspace
// links into a hidden tree does not turn into a scan of the whole home.
func TestNoindexResolvesTildeLinkBeforeDotDot(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"proj/node_modules", ".projects/current"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(home, ".projects/current"), filepath.Join(home, "workspace")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	out, _, err := runDotForTest("--home", home, "--color=never", "noindex", "-v", "~/workspace/..")
	if err != nil || strings.Contains(out, "node_modules") {
		t.Fatalf("noindex ~/workspace/..: out=%q err=%v, want the hidden parent skipped", out, err)
	}
}

// A path the caller cannot reach is not reported as missing.
func TestNoindexNamesInaccessiblePath(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can traverse any directory")
	}
	home := t.TempDir()
	locked := filepath.Join(home, "locked")
	if err := os.MkdirAll(filepath.Join(locked, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	_, _, err := runDotForTest("--home", home, "--color=never", "noindex", filepath.Join(locked, "sub"))
	if err == nil || !strings.Contains(err.Error(), "cannot check") || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("noindex on an unreachable path: err=%v, want a permission error with a next step", err)
	}
}

// `dot noindex ..` from a directory entered through a link is the parent of
// the link's target, as cd -P sees it, not the directory holding the link.
func TestNoindexResolvesRelativeArgsPhysically(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"proj/node_modules", ".projects/current"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(home, "workspace")
	if err := os.Symlink(filepath.Join(home, ".projects/current"), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	t.Chdir(link)
	out, _, err := runDotForTest("--home", home, "--color=never", "noindex", "-v", "..")
	if err != nil || strings.Contains(out, "node_modules") {
		t.Fatalf("noindex .. from a linked cwd: out=%q err=%v, want the hidden parent skipped", out, err)
	}
	for _, arg := range []string{"missing/..", ""} {
		_, _, err := runDotForTest("--home", home, "--color=never", "noindex", arg)
		if err == nil || !strings.Contains(err.Error(), "does not exist: "+strconv.Quote(arg)) || !strings.Contains(err.Error(), "default roots") {
			t.Fatalf("noindex %q: err=%v, want the quoted path and a next step", arg, err)
		}
	}
}

// --dry-run previews the removal and leaves both the loaded job and its plist
// alone, for the invoking user and under --home.
func TestNoindexUninstallDryRunChangesNothing(t *testing.T) {
	plist := leftoverPlist(t)
	calls := fakeLaunchctl(t, nil, 0)
	home := filepath.Dir(filepath.Dir(filepath.Dir(plist)))
	for _, args := range [][]string{
		{"--color=never", "noindex", "uninstall", "--dry-run"},
		{"--home", home, "--color=never", "noindex", "uninstall", "--dry-run"},
	} {
		out, _, err := runDotForTest(args...)
		if err != nil || !strings.Contains(out, "would remove ") || !strings.Contains(out, filepath.Join("LaunchAgents", noindexLabel+".plist")) {
			t.Fatalf("%v: out=%q err=%v, want a preview naming the plist", args, out, err)
		}
		if strings.Contains(out, "launchctl bootout "+guiTarget()+"/"+noindexLabel) != (args[0] != "--home") {
			t.Errorf("%v: bootout preview for wrong domain: %q", args, out)
		}
		if _, err := os.Stat(plist); err != nil {
			t.Fatalf("%v removed the plist: %v", args, err)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("dry run called launchctl: %v", *calls)
	}
}

func TestNoindexRejectsEmptyHome(t *testing.T) {
	plist := leftoverPlist(t)
	calls := fakeLaunchctl(t, nil, launchctlNoSuchService)
	for _, args := range [][]string{{"noindex"}, {"noindex", "setup"}, {"noindex", "uninstall"}} {
		_, _, err := runDotForTest(append([]string{"--home="}, args...)...)
		if err == nil || !strings.Contains(err.Error(), "--home is empty. Pass the absolute path of a home") || strings.Contains(err.Error(), "DOTFILES_HOME") {
			t.Errorf("%v accepted empty --home or gave no repair step: %v", args, err)
		}
	}
	if _, err := os.Stat(plist); err != nil || len(*calls) > 0 {
		t.Fatalf("empty home touched caller's job: calls=%v stat=%v", *calls, err)
	}
}

func TestNoindexUninstallConfinesPlist(t *testing.T) {
	for _, parent := range []string{"Library", "Library/LaunchAgents"} {
		t.Run(parent, func(t *testing.T) {
			other := t.TempDir()
			plist := noindexPlistPath(other)
			writeCLITestFile(t, plist, "keep")
			home := t.TempDir()
			link := filepath.Join(home, parent)
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(other, parent), link); err != nil {
				t.Fatal(err)
			}
			calls := fakeLaunchctl(t, nil, launchctlNoSuchService)
			_, _, err := runDotForTest("--home", home, "noindex", "uninstall")
			if err == nil || !strings.Contains(err.Error(), "LaunchAgents") || !strings.Contains(err.Error(), "check") {
				t.Errorf("expected scoped error with repair step: %v", err)
			}
			if b, err := os.ReadFile(plist); err != nil || string(b) != "keep" || len(*calls) != 0 {
				t.Fatalf("foreign job changed: calls=%v plist=%q err=%v", *calls, b, err)
			}
		})
	}
}

// --home a/link/.. is the parent of the link's target: uninstall removes that
// home's plist and leaves a's alone.
func TestNoindexUninstallResolvesHome(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	for _, h := range []string{a, b} {
		plist := noindexPlistPath(h)
		if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(plist, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(b, "project"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(b, "project"), filepath.Join(a, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, _, err := runDotForTest("--home", a+"/link/..", "--color=never", "noindex", "uninstall"); err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	if _, err := os.Stat(noindexPlistPath(b)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("plist of the resolved home still present: %v", err)
	}
	if _, err := os.Stat(noindexPlistPath(a)); err != nil {
		t.Fatalf("plist of the home holding the link was removed: %v", err)
	}
}

// A home that cannot be used says how to find out why and what to pass.
func TestNoindexNamesUnusableHome(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "gone")
	for _, args := range [][]string{{"noindex"}, {"noindex", "uninstall"}} {
		_, _, err := runDotForTest(append([]string{"--home", missing, "--color=never"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), "ls -ld") || !strings.Contains(err.Error(), "--home") {
			t.Fatalf("%v with a missing home: err=%v, want a recovery step", args, err)
		}
	}
}

// The help names no shell command a narrow terminal could split; the
// commands live in the maintenance guide, where nothing wraps them.
func TestNoindexHelpHasNoSplittableCommands(t *testing.T) {
	for _, cols := range []string{"72", "80"} {
		t.Setenv("COLUMNS", cols)
		out, _, err := runDotForTest("noindex", "--help")
		if err != nil || !strings.Contains(strings.Join(strings.Fields(out), " "), "maintenance guide") {
			t.Fatalf("help at COLUMNS=%s: out=%q err=%v, want the guide named", cols, out, err)
		}
		for _, cmd := range []string{"ln -s", "mv ", "worktree repair", "mdutil"} {
			if strings.Contains(out, cmd) {
				t.Fatalf("help at COLUMNS=%s spells out %q, which a narrow terminal can split", cols, cmd)
			}
		}
	}
}

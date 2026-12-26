package syncer

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func writeStarStarTree(t *testing.T, root string, rels []string) {
	t.Helper()
	stamp := time.Unix(1_700_000_000, 0)
	for _, rel := range rels {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
}

// rsyncKept lists what real rsync sends with one exclude pattern behind the
// allow patterns, directories with a trailing slash.
func rsyncKept(t *testing.T, rsync, source, pattern string, allow ...string) []string {
	t.Helper()
	args := []string{"-r", "--dry-run", "--out-format=%n"}
	for _, a := range allow {
		args = append(args, "--include="+a)
	}
	return rsyncList(t, rsync, source, append(args, "--exclude="+pattern)...)
}

func rsyncList(t *testing.T, rsync, source string, args ...string) []string {
	t.Helper()
	args = append(args, source+"/", filepath.Join(t.TempDir(), "dest")+"/")
	out, err := exec.Command(rsync, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("rsync %v: %v\n%s", args, err, out)
	}
	var kept []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" && line != "./" {
			kept = append(kept, line)
		}
	}
	slices.Sort(kept)
	return kept
}

// goKept is rsyncKept for the Go filter: a skipped directory is pruned.
func goKept(t *testing.T, source, pattern string, allow ...string) []string {
	t.Helper()
	filter := &syncFilter{mode: FilterModeExclude, excludePatterns: []excludePattern{{raw: pattern}}}
	for _, a := range allow {
		filter.allowPatterns = append(filter.allowPatterns, excludePattern{raw: a})
	}
	return goList(t, source, filter)
}

func goList(t *testing.T, source string, filter *syncFilter) []string {
	t.Helper()
	var kept []string
	err := filepath.WalkDir(source, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == source {
			return err
		}
		rel, _ := filepath.Rel(source, path)
		rel = filepath.ToSlash(rel)
		switch skip := filter.shouldSkip("", rel, d.IsDir()); {
		case skip && d.IsDir():
			return filepath.SkipDir
		case skip:
		case d.IsDir():
			kept = append(kept, rel+"/")
		default:
			kept = append(kept, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(kept)
	return kept
}

// Both peer inventories must keep the same paths under a ** pattern, or the
// difference is planned as deletions (#802). The allow rule catches a
// directory skipped as a whole while rsync still keeps a file in it.
func TestExcludePattern_StarStarRsyncParity(t *testing.T) {
	rsync := requirePeerRsync(t)
	source := t.TempDir()
	writeStarStarTree(t, source, []string{
		"keep.txt", "top.log", "f/keep",
		"a/f", "a/f.log", "a/b/f", "a/xb/f", "a/zb",
		"a/x/f", "a/x/f.log", "a/x/b/f", "a/x/yb/f", "a/x/y/b/f", "a/x/y/f.log",
		"b/f", "x/f", "xb/f", "z/a/f.log", "z/a/b/f", "z/a/x/b/f", "z/a/x/f.log",
		"z/x/f", "z/file/a", "q/a[1]/x/f", "q/a1/x/f", "한글/x/b/f",
	})
	for _, pattern := range []string{
		// The forms #802 names.
		"/a/**/b/", "/a/**/b", "a/**/b", "a/**/b/", "/a/**/*.log", "a/**/*.log",
		// ** at either end, with and without a slash beside it.
		"**/b", "**/b/", "**b/", "**.log", "/**/b/", "**/f.log", "x**", "/a/x**",
		"/a/**", "a/**", "/a/**/", "a/**/", "/**", "/a**f", "/a/**b/", "/a/*/**",
		// Several at once.
		"**/a/**/b/", "**/x/**", "/a/**/y/**", "**/**/b", "/z/**/x/*",
		// *** matches the directory too.
		"a/***", "/a/x/***", "***/b/", "/a/***/",
		// Classes and escapes beside **.
		"/a/**/[xy]/", "/a/**/[!xy]b/", "/a/**/[a-c]/", "/a/**/[[:alpha:]]b/", "/a/**/[]x]/",
		"/a/**/[![:digit:]]b/", "/a/**/[![:foo:]]b/", "/a/**/[x[:foo:]]b/", "/a/**/[[:foo]b/",
		"/a/**/[x[:]b/", "/a/**/[![::]]b/", "/a/**/[[:foo]b[:]/", "/a/**/[![:",
		`/q/**\[1\]/`, "/q/a[[]1]/**", "/a/**/?b/", "/a/?/**",
		// rsync compares bytes, so one ? is not one Hangul syllable.
		"/한?/**", "/한???/**", "/한*/**/b/",
	} {
		for _, allow := range [][]string{nil, {"f.log"}} {
			want := rsyncKept(t, rsync, source, pattern, allow...)
			if got := goKept(t, source, pattern, allow...); !slices.Equal(got, want) {
				t.Errorf("%s allow %v\n  go keeps    %v\n  rsync keeps %v", pattern, allow, got, want)
			}
		}
	}
}

// Several stars over a long name must not backtrack exponentially: a filter
// runs once per path in the workspace.
func TestExcludePattern_StarStarNoBlowup(t *testing.T) {
	p := excludePattern{raw: "/**a*a*a*a**a*a*a*a**b"}
	done := make(chan bool, 1)
	go func() { done <- p.matches(strings.Repeat("a", 200)+"/"+strings.Repeat("a", 200), false) }()
	select {
	case got := <-done:
		if got {
			t.Error("matched a name without a b")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("matcher did not finish in 10s")
	}
}

// A rule newly added to ignore.txt that covers baseline files present on both
// machines plans no deletion on either side (#802, #804). A real deletion beside it
// shows the plan does read the baseline.
func TestPeerDiff_NewIgnoreRulePlansNoDeletion(t *testing.T) {
	requirePeerRsync(t)
	for rule, covered := range map[string][]string{
		"/dev/**/.build/": {
			"dev/app/.build/out.o",
			"dev/app/helpers/driver/.build/out.o",
			"dev/app/helpers/driver/.build/deep/out.o",
		},
		"/docs/[!0-9]*.md": {"docs/a.md"},
		"!archive":         {"!archive/a.md"},
	} {
		t.Run(rule, func(t *testing.T) { checkNewIgnoreRulePlansNoDeletion(t, rule, covered) })
	}
}

func checkNewIgnoreRulePlansNoDeletion(t *testing.T, rule string, covered []string) {
	t.Helper()
	cfg, paths := peerDryRunSandbox(t)
	synced := append([]string{"dev/app/main.swift", "dev/app/gone.swift"}, covered...)
	writeStarStarTree(t, cfg.LocalPath, synced)
	writeStarStarTree(t, cfg.Target.Path, synced)
	baseline := map[string]Fingerprint{}
	for _, rel := range synced {
		info, err := os.Stat(filepath.Join(cfg.LocalPath, rel))
		if err != nil {
			t.Fatal(err)
		}
		baseline[rel] = Fingerprint{Size: info.Size(), Mtime: info.ModTime()}
	}
	if err := os.MkdirAll(paths.StoreDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := SaveBaselineManifest(paths.BaselineFile, baseline); err != nil {
		t.Fatal(err)
	}
	if err := markPeerBaselineTarget(cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(cfg.Target.Path, "dev/app/gone.swift")); err != nil {
		t.Fatal(err)
	}
	cfg.IgnoreFile = paths.IgnoreFile
	if err := os.WriteFile(paths.IgnoreFile, []byte(rule+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := PeerDiff(context.Background(), PeerDiffOptions{Config: cfg, Probe: peerScheduleRunner(false)})
	if err != nil {
		t.Fatalf("PeerDiff: %v", err)
	}
	if !slices.Equal(res.Plan.DeleteLocal, []string{"dev/app/gone.swift"}) || len(res.Plan.DeleteRemote) != 0 {
		t.Errorf("DeleteLocal = %v, DeleteRemote = %v; want only the file removed on the peer",
			res.Plan.DeleteLocal, res.Plan.DeleteRemote)
	}
}

// P/** does not match P, yet an allow rule for P reopens the way to what the
// secret rule covers, so the override is still reported.
func TestSecretPatternsOverlap_StarStarParent(t *testing.T) {
	for _, pair := range [][2]string{
		{"/.maru/secrets/", "/.maru/secrets/**"},
		{"/.maru/secrets/**", "/.maru/secrets"},
	} {
		if !secretPatternsOverlap(pair[0], pair[1]) {
			t.Errorf("allow %s over deny %s is not reported", pair[0], pair[1])
		}
	}
	if secretPatternsOverlap("/docs/**", "/.maru/secrets/**") {
		t.Error("unrelated trees are reported as an override")
	}
}

// rsync reads a POSIX class with the locale of its machine: [[:alpha:]]** takes
// a Hangul name under en_US.UTF-8 and leaves it under C. A peer run refuses the
// rule by name before it plans anything.
func TestPeerDiff_RefusesPosixClassRule(t *testing.T) {
	requirePeerRsync(t)
	for _, rule := range []string{"[[:alpha:]]**", "/a/[![:digit:]x]*"} {
		cfg, paths := peerDryRunSandbox(t)
		if err := os.MkdirAll(paths.StoreDir, 0o755); err != nil {
			t.Fatal(err)
		}
		cfg.IgnoreFile = paths.IgnoreFile
		if err := os.WriteFile(paths.IgnoreFile, []byte(rule+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := PeerDiff(context.Background(), PeerDiffOptions{Config: cfg, Probe: peerScheduleRunner(false)})
		if err == nil || !strings.Contains(err.Error(), rule) {
			t.Errorf("ignore rule %s: err = %v, want a refusal that names it", rule, err)
		}
		cfg.IgnoreFile = ""
		cfg.AllowPatterns = []string{rule}
		if _, err := newSyncFilter(cfg, ""); err == nil || !strings.Contains(err.Error(), rule) {
			t.Errorf("allow rule %s: err = %v, want a refusal that names it", rule, err)
		}
	}
}

// A rule without ** selects the same paths as rsync, whether it arrives as an
// argument or as a line of a filter file (#804).
func TestFilterRule_RsyncParity(t *testing.T) {
	rsync := requirePeerRsync(t)
	source := t.TempDir()
	writeStarStarTree(t, source, []string{
		"a.md", "1.md", "keep.txt", "日.md", "x/f", "x/x", "d/x/f", "a.pdf/f.txt", "a.pdf/g.pdf",
		"docs/a.md", "docs/1.md", "docs/日.md", "docs/guides/sync.md", "docs/guides-sync.md",
		"docs/report[1].md", "docs/report1.md", "docs/open[", `back\slash`, "backslash", `docs/report\1.md`,
		"!bang", "!archive/f", "-a.md", "+a.md", ";semi", "#hash",
	})
	for _, line := range []string{
		"/docs/[!0-9]*.md", "[!a-z]*.md", "/docs/[^0-9]*.md", "/docs/guides[^0-9]*.md",
		"/docs/?.md", "?.md", "/docs/???.md", "/docs/[日].md",
		"/docs/report[1].md", `/docs/report\[1].md`, "/docs/open[", `back\slash`, `/docs/report\1.md`,
		"x", "x/", "/x", "d/x", "*.pdf", "*",
		"!bang", "!archive/**", "!archive", "-a.md", "+a.md", ";semi", "#hash", "a.md\r",
	} {
		file := filepath.Join(t.TempDir(), "ignore.txt")
		if err := os.WriteFile(file, []byte(line+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		patterns, err := loadExcludeFile(file, "")
		if err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		for _, allow := range []string{"", "x", "*.pdf", "[!a-z]*", "?.md"} {
			args := []string{"-r", "--dry-run", "--out-format=%n"}
			filter := &syncFilter{mode: FilterModeExclude, excludePatterns: patterns}
			if allow != "" {
				args = append(args, "--include="+allow)
				filter.allowPatterns = []excludePattern{{raw: allow}}
			}
			want := rsyncList(t, rsync, source, append(args, "--exclude-from="+file)...)
			if got := goList(t, source, filter); !slices.Equal(got, want) {
				t.Errorf("%q allow %q\n  go keeps    %v\n  rsync keeps %v", line, allow, got, want)
			}
		}
	}
}

// The include layer matches the file name only: *.pdf admits a.pdf/g.pdf and
// not a.pdf/f.txt.
func TestFilterRule_IncludeModeParity(t *testing.T) {
	rsync := requirePeerRsync(t)
	source := t.TempDir()
	writeStarStarTree(t, source, []string{"a.pdf/f.txt", "a.pdf/g.PDF", "b.txt", "c.pdf"})
	filter := &syncFilter{mode: FilterModeInclude, includePatterns: []excludePattern{{raw: "*.pdf"}}}
	want := rsyncList(t, rsync, source, "-r", "--dry-run", "--out-format=%n",
		"--include=*/", "--include="+rsyncCaseFoldPattern("*.pdf"), "--exclude=*")
	if got := goList(t, source, filter); !slices.Equal(got, want) {
		t.Errorf("go keeps %v, rsync keeps %v", got, want)
	}
}

// Rules that rsync reads as an instruction, or with their outer whitespace, are
// refused by name before a plan or a transfer, in both profiles (#804).
func TestFilterRule_RefusedBeforeAnyRun(t *testing.T) {
	requirePeerRsync(t)
	ctx := context.Background()
	quoted := func(rule string) string { return fmt.Sprintf("%q", rule) }
	refused := func(t *testing.T, what, rule string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), quoted(rule)) {
			t.Errorf("%s, rule %q: err = %v, want a refusal that names it", what, rule, err)
		}
	}
	prefixes := []string{"!", "- /a.md", "-_/a.md", "+ /a.md", "+_/a.md"}
	for _, rule := range append([]string{" ", " a.md", "a.md ", "\ta.md", "a.md\t"}, prefixes...) {
		cfg, paths := peerDryRunSandbox(t)
		if err := os.MkdirAll(paths.StoreDir, 0o755); err != nil {
			t.Fatal(err)
		}
		cfg.IgnoreFile = paths.IgnoreFile
		if err := os.WriteFile(paths.IgnoreFile, []byte(rule+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := PeerSync(ctx, PeerSyncOptions{
			Config: cfg, Runner: peerScheduleRunner(false), Probe: peerScheduleRunner(false), SkipHome: true,
		})
		refused(t, "peer sync", rule, err)
		if _, err := os.Stat(filepath.Join(cfg.LocalPath, "peer-only.txt")); !os.IsNotExist(err) {
			t.Errorf("peer sync, rule %q: a file was transferred (err=%v)", rule, err)
		}

		f := newIntakeFixture(t)
		f.writeLocal("notes/a.md", "a")
		f.appendExcludes(rule)
		refused(t, "mirror push", rule, Push(ctx, f.runner, f.cfg, false))
		if _, err := os.Stat(filepath.Join(f.mirror, "notes/a.md")); !os.IsNotExist(err) {
			t.Errorf("mirror push, rule %q: a file was transferred (err=%v)", rule, err)
		}
	}
	for _, rule := range prefixes {
		f := newIntakeFixture(t)
		f.cfg.AllowPatterns = []string{rule}
		refused(t, "allow rule", rule, Push(ctx, f.runner, f.cfg, false))
		f.cfg.AllowPatterns = nil
		f.cfg.FilterMode = FilterModeInclude
		f.cfg.IncludePatterns = []string{rule}
		refused(t, "include rule", rule, Push(ctx, f.runner, f.cfg, false))
	}
}

// A pull asks about baseline files without walking to them, so a rule for a
// directory above the file must still hold it back.
func TestPullTracked_SkipsFileUnderExcludedDirectory(t *testing.T) {
	f := newIntakeFixture(t)
	f.appendExcludes("cache", "/build/")
	for _, rel := range []string{"a/cache/b.bin", "build/out.bin", "keep/b.bin"} {
		f.seedBaseline(rel, "x", f.writeMirror(rel, "x"))
	}
	res, err := PullTracked(f.cfg, PullOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Restored, []string{"keep/b.bin"}) {
		t.Errorf("Restored = %v, want only keep/b.bin", res.Restored)
	}
}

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

	"github.com/STAIxBWLB/dotfiles/internal/template"
)

// rsyncList lists what real rsync sends, directories with a trailing slash.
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
			kept = append(kept, decodeRsyncHighBytes(line))
		}
	}
	slices.Sort(kept)
	return kept
}

// goList is rsyncList for the Go filter: a skipped directory is pruned.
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

// A rule newly added to ignore.txt that covers baseline files present on both
// machines plans no deletion on either side (#804). A real deletion beside it
// shows the plan does read the baseline.
func TestPeerDiff_NewIgnoreRulePlansNoDeletion(t *testing.T) {
	requirePeerRsync(t)
	for rule, covered := range map[string][]string{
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
		"!bang", "!archive/**", "!archive", "-a.md", "+a.md", ";semi", "#hash",
		"docs/[!/]*.md", "[!/]*.md", "[!/]ocs/guides/*.md", "guides/sync.md", "a/b/docs/a.md",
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
			args := []string{"-r", "-8", "--dry-run", "--out-format=%n"}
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

// The include layer matches the file name only, *.pdf admits a.pdf/g.pdf and not
// a.pdf/f.txt, in both cases of a letter outside a bracket set.
func TestFilterRule_IncludeModeParity(t *testing.T) {
	rsync := requirePeerRsync(t)
	source := t.TempDir()
	writeStarStarTree(t, source, []string{"a.pdf/f.txt", "a.pdf/g.PDF", "b.txt", "c.pdf",
		"README.md", "x.md", `back\Slash`, "[a].TXT", "É.md"})
	for rule, name := range map[string]string{
		"*.pdf": "a.pdf/g.PDF", "[!x]*.md": "README.md", "[Q-S]eadme.md": "README.md",
		`Back\slash`: `back\Slash`, `\[a]*.txt`: "[a].TXT", `*\.txt`: "b.txt", "é*": "", "[x*.md": "",
	} {
		cfg := &Config{LocalPath: source, FilterMode: FilterModeInclude, IncludePatterns: []string{rule}}
		filter, err := newSyncFilter(cfg, "")
		if err != nil {
			t.Fatal(err)
		}
		args := append([]string{"-r", "-8", "--dry-run", "--out-format=%n"}, commonArgs(cfg, runtimeFilters{})...)
		args = slices.DeleteFunc(args, func(a string) bool { return a == "-a" || a == "--stats" || a == "--human-readable" })
		want := rsyncList(t, rsync, source, args...)
		if got := goList(t, source, filter); !slices.Equal(got, want) || (name != "" && !slices.Contains(got, name)) {
			t.Errorf("%q: go keeps %v, rsync keeps %v, want %q in both", rule, got, want, name)
		}
	}
}

// Rules that rsync reads as an instruction, with their outer whitespace or with
// the locale of its machine are refused by name before a plan or a transfer, in both profiles (#804).
func TestFilterRule_RefusedBeforeAnyRun(t *testing.T) {
	requirePeerRsync(t)
	ctx := context.Background()
	quoted := func(rule string) string { return fmt.Sprintf("%q", rule) }
	refused := func(t *testing.T, what, file, rule string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), quoted(rule)) || !strings.Contains(err.Error(), file) {
			t.Errorf("%s, rule %q: err = %v, want a refusal that names it and %s", what, rule, err, file)
		}
	}
	anyFile := []string{"!", "- /a.md", "-_/a.md", "+ /a.md", "+_/a.md", "[[:alpha:]]*.md"}
	for _, rule := range append([]string{" ", " a.md", "a.md ", "\ta.md", "a.md\t", "a.md\r", "# note\r!", "!\x00x"}, anyFile...) {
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
		refused(t, "peer sync", "ignore.txt", rule, err)
		if _, err := os.Stat(filepath.Join(cfg.LocalPath, "peer-only.txt")); !os.IsNotExist(err) {
			t.Errorf("peer sync, rule %q: a file was transferred (err=%v)", rule, err)
		}

		f := newIntakeFixture(t)
		f.writeLocal("notes/a.md", "a")
		f.appendExcludes(rule)
		refused(t, "mirror push", "exclude.txt", rule, Push(ctx, f.runner, f.cfg, false))
		if _, err := os.Stat(filepath.Join(f.mirror, "notes/a.md")); !os.IsNotExist(err) {
			t.Errorf("mirror push, rule %q: a file was transferred (err=%v)", rule, err)
		}
	}
	for _, rule := range anyFile {
		f := newIntakeFixture(t)
		f.cfg.AllowPatterns = []string{rule}
		refused(t, "allow rule", "allow.txt", rule, Push(ctx, f.runner, f.cfg, false))
		f.cfg.AllowPatterns = nil
		f.cfg.FilterMode = FilterModeInclude
		f.cfg.IncludePatterns = []string{rule}
		refused(t, "include rule", "include.txt", rule, Push(ctx, f.runner, f.cfg, false))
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
	for _, rel := range []string{"build/gone.bin", "keep/gone.bin"} {
		f.seedBaseline(rel, "x", time.Now())
	}
	res, err := PullTracked(f.cfg, PullOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Restored, []string{"keep/b.bin"}) {
		t.Errorf("Restored = %v, want only keep/b.bin", res.Restored)
	}
	if len(res.Tombstones) != 1 || res.Tombstones[0].RelPath != "keep/gone.bin" {
		t.Errorf("Tombstones = %v, want only keep/gone.bin", res.Tombstones)
	}
}

// filters show counts what rsync applies and shows a line that stops every run.
func TestFilterReport_ExcludeFiles(t *testing.T) {
	f := newIntakeFixture(t)
	for content, want := range map[string]string{"; note\n*.tmp\n": "1 patterns", "!\n": "REFUSED: "} {
		if err := os.WriteFile(f.cfg.IgnoreFile, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		layers, err := FilterReport(f.cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := layers[5].Detail[0]; !strings.HasPrefix(got, want) {
			t.Errorf("%q: detail = %q, want prefix %q", content, got, want)
		}
	}
}

// A refused rule in allow.txt or include.txt shows in the report as well.
func TestFilterReport_RefusedAllowAndInclude(t *testing.T) {
	f := newIntakeFixture(t)
	f.cfg.AllowPatterns, f.cfg.IncludePatterns = []string{"!"}, []string{"[[:alpha:]]*.md"}
	for mode, include := range map[FilterMode]int{FilterModeInclude: 9, FilterModeExclude: 7} {
		f.cfg.FilterMode = mode
		layers, err := FilterReport(f.cfg)
		if err != nil {
			t.Fatal(err)
		}
		for _, i := range []int{2, include} {
			if got := layers[i].Detail; len(got) != 1 || !strings.HasPrefix(got[0], "REFUSED: ") {
				t.Errorf("%s mode, %s: detail = %q, want REFUSED alone", mode, layers[i].Name, got)
			}
		}
	}
}

// openrsync reads some bracket sets and some ** rules differently, also when no
// delete is propagated. A push without deletes takes rsync 3.x when there is one
// and otherwise refuses such a rule before it transfers anything.
func TestMirrorPush_OldRsyncRefusesRuleItReadsDifferently(t *testing.T) {
	real := requirePeerRsync(t)
	for _, rule := range []string{"/guides/[!/]*.md", "guides/**", "**/sync.md", `/guides/\s*.md`} {
		f := newIntakeFixture(t)
		stub := openrsyncOnPath(t, "")
		f.cfg.RsyncPath = stub
		f.writeLocal("guides/sync.md", "a")
		f.writeLocal("notes/a.md", "a")
		f.appendExcludes(".git/**", rule)
		push := PushOptions{Config: f.cfg, Runner: f.runner, Mode: ModeClean}

		withLocalRsyncCandidates(t, stub)
		if _, err := PushCommand(context.Background(), push); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("rsync 3.x is needed for filter rule %q", rule)) {
			t.Errorf("%s: err = %v, want a refusal that names the rule", rule, err)
		}
		if _, err := os.Stat(filepath.Join(f.mirror, "notes/a.md")); !os.IsNotExist(err) {
			t.Errorf("%s: the refused push transferred a file (err=%v)", rule, err)
		}

		withLocalRsyncCandidates(t, stub, real)
		if _, err := PushCommand(context.Background(), push); err != nil {
			t.Fatalf("%s: push with rsync 3.x: %v", rule, err)
		}
		if _, err := os.Stat(filepath.Join(f.mirror, "notes/a.md")); err != nil {
			t.Error(err)
		}
		if _, err := os.Stat(filepath.Join(f.mirror, "guides/sync.md")); !os.IsNotExist(err) {
			t.Errorf("%s: the excluded file was sent (err=%v)", rule, err)
		}
	}
}

// A fetch applies the same check (#804).
func TestFilterRule_FetchNeedsModernRsyncToo(t *testing.T) {
	real := requirePeerRsync(t)
	ctx := context.Background()
	f := newIntakeFixture(t)
	stub := openrsyncOnPath(t, "")
	f.cfg.RsyncPath = stub
	f.writeMirror("guides/sync.md", "a")
	f.writeMirror("guides/b.txt", "b")
	f.appendExcludes("/guides/[!/]ync.md")

	withLocalRsyncCandidates(t, stub)
	if _, err := Fetch(ctx, f.runner, f.cfg, []string{"guides"}, false); err == nil ||
		!strings.Contains(err.Error(), `rsync 3.x is needed for filter rule "/guides/[!/]ync.md" in `+f.cfg.ExcludesFile) {
		t.Errorf("err = %v, want a refusal that names the rule and its file", err)
	}
	if _, err := os.Stat(filepath.Join(f.local, "guides")); !os.IsNotExist(err) {
		t.Errorf("the refused fetch transferred a file (err=%v)", err)
	}

	withLocalRsyncCandidates(t, stub, real)
	if _, err := Fetch(ctx, f.runner, f.cfg, []string{"guides"}, false); err != nil {
		t.Fatalf("fetch with rsync 3.x: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.local, "guides/b.txt")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(f.local, "guides/sync.md")); !os.IsNotExist(err) {
		t.Errorf("the excluded file was fetched (err=%v)", err)
	}
}

// An allow rule opts a secret in, it does not widen a fetch: nothing beside the
// requested paths comes along, and the layers still apply below them.
func TestFilterRule_FetchStaysInRequestedPaths(t *testing.T) {
	clients := []string{requirePeerRsync(t)}
	if out, err := exec.Command("/usr/bin/rsync", "--version").CombinedOutput(); err == nil && strings.Contains(string(out), "openrsync") {
		clients = append(clients, "/usr/bin/rsync")
	}
	for _, client := range clients {
		f := newIntakeFixture(t)
		f.cfg.RsyncPath = client
		f.cfg.AllowPatterns = []string{"/guides/sync.md", "*.token", "/specs/x/.env"}
		f.appendExcludes("*.tmp", "/shut/")
		files := []string{
			"specs/README.md", "specs/other.md", "specs/a.token", "specs/x/.env", "guides/sync.md", ".env.example", "top.token",
			"dir[1]*/a.md", "dir[1]*/b.tmp", "dir[1]*/.env", "dir[1]*/in/c.token", "dir1x/c.token", "문서/가.md", "문서/나.token", "shut/a.md",
		}
		for _, rel := range files {
			f.writeMirror(rel, rel)
		}
		if err := os.Symlink(f.mirror+"/guides", filepath.Join(f.mirror, "link")); err != nil {
			t.Fatal(err)
		}
		requested := []string{"specs/README.md", "dir[1]*", "dir[1]*/a.md", "문서/가.md", "link/sync.md"}
		if _, err := Fetch(context.Background(), f.runner, f.cfg, requested, false); err != nil {
			t.Fatalf("%s: %v", client, err)
		}
		want := map[string]bool{"specs/README.md": true, "dir[1]*/a.md": true, "dir[1]*/in/c.token": true, "문서/가.md": true}
		for _, rel := range append(files, "link/sync.md") {
			if _, err := os.Stat(filepath.Join(f.local, rel)); (err == nil) != want[rel] {
				t.Errorf("%s: %s fetched = %v, want %v", client, rel, err == nil, want[rel])
			}
		}

		// Over SSH the shape is unknown, and an excluded form stays excluded.
		filter, err := newSyncFilter(f.cfg, f.mirror)
		if err != nil {
			t.Fatal(err)
		}
		args, err := fetchOutsideArgs(filter, []fetchEntry{{rel: "shut"}, {rel: "specs/x"}, {rel: "guides/sync.md"}})
		if err != nil {
			t.Fatal(err)
		}
		got := rsyncList(t, client, f.mirror, append([]string{"-r", "--dry-run", "--out-format=%n"}, args...)...)
		if want := []string{"guides/", "guides/sync.md", "specs/", "specs/x/", "specs/x/.env"}; !slices.Equal(got, want) {
			t.Errorf("%s: unknown shapes keep %v, want %v", client, got, want)
		}
	}
}

// Which rules of a run call for rsync 3.x, and what an operator without it reads.
func TestFilterRule_WhichRunsNeedModernRsync(t *testing.T) {
	stub := openrsyncOnPath(t, "")
	withLocalRsyncCandidates(t, stub)
	for _, c := range []struct {
		name, exclude string
		edit          func(*Config)
		want          string
	}{
		{name: "shipped rules", exclude: ".git\n.git/**\n**/.git\n**/.git/\n"},
		{name: "shipped rule alone", exclude: "**/.git/\n", want: "rsync 3.x is needed for filter rule"},
		{name: "simple rules", exclude: "*.tmp\n/a?/b*\n", edit: func(c *Config) { c.AllowPatterns = []string{"# [x]", "/keep/*.md"} }},
		{name: "allow.txt", edit: func(c *Config) { c.AllowPatterns = []string{"/a/**"} }, want: `for filter rule "/a/**" in `},
		{name: "include.txt in exclude mode", edit: func(c *Config) { c.IncludePatterns = []string{"[ab].md"} }},
		{name: "include.txt in include mode", edit: func(c *Config) {
			c.FilterMode, c.IncludePatterns = FilterModeInclude, []string{"[ab].md"}
		}, want: `for filter rule "[ab].md" in `},
		{name: "refused rule", edit: func(c *Config) { c.AllowPatterns = []string{"[[:alpha:]]*.md"} }, want: "write the characters out"},
		{name: "refused rule with deletes", edit: func(c *Config) {
			c.Propagation.Delete, c.AllowPatterns = true, []string{"!"}
		}, want: "remove the line"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newIntakeFixture(t)
			f.cfg.RsyncPath = stub
			if err := os.WriteFile(f.cfg.ExcludesFile, []byte(c.exclude), 0o644); err != nil {
				t.Fatal(err)
			}
			if c.edit != nil {
				c.edit(f.cfg)
			}
			err := ResolvePushRsync(context.Background(), f.runner, f.cfg)
			if c.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
			if !strings.Contains(c.want, " in ") && !strings.Contains(c.want, "3.x") && strings.Contains(err.Error(), "install") {
				t.Errorf("err = %v; installing rsync does not help with a refused rule", err)
			}
		})
	}
}

// The rules any client may run, and the arguments dot makes itself, select the
// same paths in the real openrsync as in the Go filter. macOS only.
func TestFilterRule_OpenrsyncReadsSimpleRulesTheSame(t *testing.T) {
	const openrsync = "/usr/bin/rsync"
	if out, err := exec.Command(openrsync, "--version").CombinedOutput(); err != nil || !strings.Contains(string(out), "openrsync") {
		t.Skipf("%s is not openrsync", openrsync)
	}
	source := t.TempDir()
	writeStarStarTree(t, source, []string{
		"a.md", "1.md", "keep.txt", "x/f", "x/x", "d/x/f", "d/.git/config", "d/a.PDF", "a.pdf/f.txt", "a.pdf/g.pdf",
		"docs/a.md", "docs/guides/sync.md", "docs/guides-sync.md", "docs/open[1]*.md", "docs/open1x.md",
		"!bang", ";semi", ".git/HEAD", ".claude/settings.local.json", "d/.claude/settings.local.json", "d/app.token", "문서/가.md",
	})
	shipped, err := template.NewEngine().ReadStatic(excludesTemplatePath)
	if err != nil {
		t.Fatal(err)
	}
	flags := []string{"-r", "--dry-run", "--out-format=%n"}
	check := func(what string, cfg *Config, args []string) {
		t.Helper()
		filter, err := newSyncFilter(cfg, "")
		if err != nil {
			t.Fatal(err)
		}
		want := rsyncList(t, openrsync, source, append(slices.Clone(flags), args...)...)
		if got := goList(t, source, filter); !slices.Equal(got, want) {
			t.Errorf("%s\n  go keeps        %v\n  openrsync keeps %v", what, got, want)
		}
	}
	for _, rule := range []string{
		"", "x", "x/", "/x", "d/x", "*.pdf", "*", "?.md", "/docs/?.md", "/docs/*.md", "docs/*", "/d*/x",
		"guides/sync.md", "/*/guides/", "!bang", "문서", "/문서/???.md", "a*d",
	} {
		file := filepath.Join(t.TempDir(), "exclude.txt")
		if err := os.WriteFile(file, append(slices.Clone(shipped), "\n"+rule+"\n"...), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, allow := range [][]string{nil, {"x"}, {"/docs/guides/*.md"}, {"*.token"}} {
			for _, mode := range []FilterMode{FilterModeExclude, FilterModeInclude} {
				cfg := &Config{LocalPath: source, ExcludesFile: file, AllowPatterns: allow, FilterMode: mode, IncludePatterns: []string{"*.pdf", "?.md"}}
				args := slices.DeleteFunc(commonArgs(cfg, runtimeFilters{}), func(a string) bool { return !strings.HasPrefix(a, "--include") && !strings.HasPrefix(a, "--exclude") })
				check(fmt.Sprintf("%q allow %v mode %s", rule, allow, mode), cfg, args)
			}
		}
	}

	scope, err := fetchScopeArgs([]fetchEntry{{rel: "docs/open[1]*.md", known: true}, {rel: "docs/guides", isDir: true, known: true}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"docs/", "docs/guides/", "docs/guides/sync.md", "docs/open[1]*.md"}
	if got := rsyncList(t, openrsync, source, append(flags, scope...)...); !slices.Equal(got, want) {
		t.Errorf("fetch scope: openrsync keeps %v, want %v", got, want)
	}
}

// With submodules included, the Go filter admits their tracked files as the
// include layer of rsync does.
func TestSyncFilter_AdmitsTrackedFileInSubmodule(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sites", "inner")
	mustMkdir(t, sub)
	gitInit(t, sub)
	writeFile(t, filepath.Join(sub, "main.go"), "x")
	gitAddCommit(t, sub, "seed")
	gitInit(t, root)
	writeFile(t, filepath.Join(root, ".gitmodules"), "[submodule \"inner\"]\n\tpath = sites/inner\n\turl = ./inner\n")
	gitAddCommit(t, root, "root")
	cfg := &Config{LocalPath: root, FilterMode: FilterModeInclude, IncludeSubmodules: true}
	filter, err := newSyncFilter(cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	if filter.shouldSkip("", "sites/inner/main.go", false) {
		t.Error("a tracked file of an included submodule is skipped")
	}
}

package syncer

import (
	"context"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// editingRsync is a rsync client that first replaces file with a lone "!", as
// an operator's edit between dot's check and the transfer would.
func editingRsync(t *testing.T, real, file string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rsync")
	script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *--version*) ;; *) printf '!\\n' > '%s' ;; esac\nexec '%s' \"$@\"\n", file, real)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// An edit of exclude.txt or ignore.txt after the check does not reach rsync: a
// lone "!" would clear the built-in secret excludes (#810).
func TestFilterSnapshot_TransferUsesCheckedRules(t *testing.T) {
	real := requirePeerRsync(t)
	ctx := context.Background()
	for _, name := range []string{"exclude.txt", "ignore.txt"} {
		t.Run(name, func(t *testing.T) {
			f := newIntakeFixture(t)
			f.cfg.IgnoreFile = filepath.Join(filepath.Dir(f.cfg.ExcludesFile), "ignore.txt")
			file := filepath.Join(filepath.Dir(f.cfg.ExcludesFile), name)
			write := func() {
				t.Helper()
				if err := os.WriteFile(file, []byte("private.md\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(f.cfg.IgnoreFile, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			stub := editingRsync(t, real, file)
			withLocalRsyncCandidates(t, stub)
			check := func(what, root string, err error) {
				t.Helper()
				if err != nil {
					t.Fatalf("%s: %v", what, err)
				}
				if got, _ := os.ReadFile(file); string(got) != "!\n" {
					t.Fatalf("%s: the file was not replaced during the run: %q", what, got)
				}
				if _, err := os.Stat(filepath.Join(root, "notes/a.md")); err != nil {
					t.Errorf("%s: the ordinary file did not arrive: %v", what, err)
				}
				for _, rel := range []string{"notes/private.md", "notes/.env"} {
					if _, err := os.Stat(filepath.Join(root, rel)); !os.IsNotExist(err) {
						t.Errorf("%s: %s was transferred (err=%v)", what, rel, err)
					}
				}
			}
			run := func() *Config {
				cfg := *f.cfg
				cfg.RsyncPath = stub
				return &cfg
			}

			for _, rel := range []string{"notes/a.md", "notes/private.md", "notes/.env"} {
				f.writeMirror(rel, "x")
			}
			write()
			_, err := Fetch(ctx, f.runner, run(), []string{"notes"}, false)
			check("fetch", f.local, err)

			p := newIntakeFixture(t)
			for _, rel := range []string{"notes/a.md", "notes/private.md", "notes/.env"} {
				p.writeLocal(rel, "x")
			}
			f.cfg.LocalPath, f.cfg.MirrorPath, f.cfg.Target = p.cfg.LocalPath, p.cfg.MirrorPath, p.cfg.Target
			write()
			check("push", p.mirror, Push(ctx, f.runner, run(), false))
		})
	}
}

// The plan and the transfer of one run use one reading of the file, also in the
// peer's argument list.
func TestFilterSnapshot_PlanAndTransferShareOneReading(t *testing.T) {
	rsync := requirePeerRsync(t)
	cfg, paths := peerDryRunSandbox(t)
	if err := os.MkdirAll(paths.StoreDir, 0o755); err != nil {
		t.Fatal(err)
	}
	source := t.TempDir()
	writeStarStarTree(t, source, []string{"a.md", "b.md"})
	for name, set := range map[string]func(*Config){
		"exclude.txt": func(c *Config) { c.ExcludesFile, c.IgnoreFile = paths.ExcludeFile, "" },
		"ignore.txt":  func(c *Config) { c.ExcludesFile, c.IgnoreFile = "", paths.IgnoreFile },
	} {
		for _, first := range []string{"a.md\n", ""} {
			run := *cfg
			set(&run)
			file := run.ExcludesFile + run.IgnoreFile
			if err := os.WriteFile(file, []byte(first), 0o644); err != nil {
				t.Fatal(err)
			}
			filter, err := newSyncFilter(&run, "")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte("b.md\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			rf, err := prepareRuntimeFilters(&run, true)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(rf.Cleanup)
			want := goList(t, source, filter)
			got := rsyncList(t, rsync, source, append([]string{"-r", "--dry-run", "--out-format=%n"}, PeerFilterArgs(&run, rf)...)...)
			if !slices.Equal(got, want) {
				t.Errorf("%s first %q: rsync keeps %v, the plan keeps %v", name, first, got, want)
			}
		}
	}
}

// longRule is a rule of n bytes that matches a.md.
func longRule(n int) string {
	return "[" + strings.Repeat("a", n-len("[].md")) + "].md"
}

// rsync drops a rule of 1024 bytes or more with a warning and exit 0. dot
// refuses it, and rsync applies one just below (#810).
func TestFilterSnapshot_RuleLengthLimit(t *testing.T) {
	rsync := requirePeerRsync(t)
	const limit = 1024
	source := t.TempDir()
	writeStarStarTree(t, source, []string{"a.md", "b.md", ".env"})
	file := filepath.Join(t.TempDir(), "ignore.txt")
	// The letters after the set are folded, which adds bytes to an include rule.
	grown := len(rsyncCaseFoldPattern(".md")) - len(".md")

	for name, tc := range map[string]struct {
		file    string
		longest int
		set     func(cfg *Config, rule string)
		dropped string // kept or left out only when the rule applies
		kept    bool
	}{
		"ignore": {"ignore.txt", limit - 1, func(cfg *Config, rule string) {
			cfg.IgnoreFile = file
			if err := os.WriteFile(file, []byte(rule+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, "a.md", false},
		"allow": {"allow.txt", limit - 1, func(cfg *Config, rule string) {
			cfg.AllowPatterns = []string{rule}
			cfg.FilterMode = FilterModeInclude
			cfg.IncludePatterns = []string{"b.md"}
		}, "a.md", true},
		"include": {"include.txt", limit - 1 - grown, func(cfg *Config, rule string) {
			cfg.FilterMode = FilterModeInclude
			cfg.IncludePatterns = []string{rule}
		}, "a.md", true},
	} {
		cfg := &Config{LocalPath: source}
		tc.set(cfg, longRule(tc.longest))
		filter, err := newSyncFilter(cfg, "")
		if err != nil {
			t.Errorf("%s: a rule below the limit is refused: %.200s", name, err)
			continue
		}
		got, want := rsyncList(t, rsync, source, listArgs(cfg)...), goList(t, source, filter)
		if !slices.Equal(got, want) || slices.Contains(got, tc.dropped) != tc.kept {
			t.Errorf("%s: rsync keeps %v, the plan keeps %v, want %s kept = %v in both", name, got, want, tc.dropped, tc.kept)
		}

		cfg = &Config{LocalPath: source}
		tc.set(cfg, longRule(tc.longest+1))
		if err := CheckFilterRules(cfg); err == nil || !strings.Contains(err.Error(), tc.file) || !strings.Contains(err.Error(), "1024") {
			t.Errorf("%s: err = %.200v, want a refusal at the limit that names %s", name, err, tc.file)
		}
	}
}

// A NUL byte is refused by file and rule in all four files.
func TestFilterSnapshot_NULRefusedInEveryFile(t *testing.T) {
	const rule = "a\x00b.md"
	file := filepath.Join(t.TempDir(), "ignore.txt")
	if err := os.WriteFile(file, []byte(rule+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, cfg := range map[string]*Config{
		"ignore.txt":  {IgnoreFile: file},
		"allow.txt":   {AllowPatterns: []string{rule}},
		"include.txt": {IncludePatterns: []string{rule}},
	} {
		err := CheckFilterRules(cfg)
		if err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), fmt.Sprintf("%q", rule)) || !strings.Contains(err.Error(), "NUL") {
			t.Errorf("%s: err = %v, want a refusal that names the file, the rule and the byte", name, err)
		}
	}
}

// Two ordinary sets side by side, a set after an escaped bracket and a range
// that ends in a bracket hold no locale class, and rsync agrees with the plan.
func TestFilterSnapshot_OrdinarySetIsNoClass(t *testing.T) {
	rsync := requirePeerRsync(t)
	source := t.TempDir()
	writeStarStarTree(t, source, []string{"snc.md", "sync.md", "[ync.md", "s:nc.md", "[[ync.md", "ync.md", "Z].md"})
	for rule, name := range map[string]string{
		"[s[][:y:]nc.md": "sync.md", `\[[:y:]nc.md`: "[ync.md", `[\[][:y:]nc.md`: "[ync.md", "[A-[:y:]].md": "Z].md",
	} {
		cfg := &Config{LocalPath: source, AllowPatterns: nil, ExcludesFile: filepath.Join(t.TempDir(), "exclude.txt")}
		if err := os.WriteFile(cfg.ExcludesFile, []byte(rule+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		filter, err := newSyncFilter(cfg, "")
		if err != nil {
			t.Errorf("%q: %v", rule, err)
			continue
		}
		got, want := rsyncList(t, rsync, source, listArgs(cfg)...), goList(t, source, filter)
		if !slices.Equal(got, want) || slices.Contains(got, name) {
			t.Errorf("%q: rsync keeps %v, the plan keeps %v, want %q left out by both", rule, got, want, name)
		}
	}
	for _, rule := range []string{"[s[][[:alpha:]]nc.md", `\[[[:alpha:]]nc.md`, "[a-c[:digit:]].md", "[!][:alpha:]].md", "x[[:nosuch:]]"} {
		if err := CheckFilterRules(&Config{AllowPatterns: []string{rule}}); err == nil || !strings.Contains(err.Error(), "[a-zA-Z]") {
			t.Errorf("%q: err = %v, want a class inside a real set refused", rule, err)
		}
	}
}

// A preview without one of the two files still keeps the originals from rsync:
// the other file can change after the check, and so can the missing one.
func TestFilterSnapshot_PreviewWithMissingFile(t *testing.T) {
	rsync := requirePeerRsync(t)
	source := t.TempDir()
	writeStarStarTree(t, source, []string{"a.md", ".env"})
	for _, missing := range []string{"exclude.txt", "ignore.txt"} {
		cfg, paths := peerDryRunSandbox(t)
		if err := os.MkdirAll(paths.StoreDir, 0o755); err != nil {
			t.Fatal(err)
		}
		cfg.ExcludesFile, cfg.IgnoreFile = paths.ExcludeFile, paths.IgnoreFile
		present := cfg.ExcludesFile
		if missing == "exclude.txt" {
			present = cfg.IgnoreFile
		}
		if err := os.WriteFile(present, []byte("b.md\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		rf, err := prepareRuntimeFilters(cfg, true)
		if err != nil {
			t.Fatalf("%s missing: %v", missing, err)
		}
		t.Cleanup(rf.Cleanup)
		for _, file := range []string{cfg.ExcludesFile, cfg.IgnoreFile} {
			if err := os.WriteFile(file, []byte("!\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		for name, args := range map[string][]string{"peer": PeerFilterArgs(cfg, rf), "mirror": commonArgs(cfg, rf)} {
			for _, file := range []string{cfg.ExcludesFile, cfg.IgnoreFile} {
				if slices.Contains(args, "--exclude-from="+file) {
					t.Errorf("%s missing, %s: rsync reads %s again", missing, name, file)
				}
			}
			args = append([]string{"-r", "--dry-run", "--out-format=%n"}, args...)
			out, err := osexec.Command(rsync, append(args, source+"/", t.TempDir()+"/")...).CombinedOutput()
			if err == nil || !strings.Contains(string(out), "missing-"+missing) {
				t.Errorf("%s missing, %s: err = %v, want rsync to fail on the missing file:\n%s", missing, name, err, out)
			}
		}
	}
}

// The reading lasts one run: the next one on the same Config sees an edit.
func TestFilterSnapshot_NextRunReadsAgain(t *testing.T) {
	real := requirePeerRsync(t)
	withLocalRsyncCandidates(t, real)
	ctx := context.Background()
	for _, op := range []string{"fetch", "push"} {
		f := newIntakeFixture(t)
		f.cfg.RsyncPath = real
		f.cfg.IgnoreFile = filepath.Join(filepath.Dir(f.cfg.ExcludesFile), "ignore.txt")
		write, root := f.writeLocal, f.mirror
		run := func() error { return Push(ctx, f.runner, f.cfg, false) }
		if op == "fetch" {
			write, root = f.writeMirror, f.local
			run = func() error {
				_, err := Fetch(ctx, f.runner, f.cfg, []string{"notes"}, false)
				return err
			}
		}
		write("notes/a.md", "x")
		write("notes/b.md", "x")
		for _, step := range []struct {
			rule string
			b    bool // whether notes/b.md is there after the run
		}{{"b.md\n", false}, {"", true}} {
			if err := os.WriteFile(f.cfg.IgnoreFile, []byte(step.rule), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := run(); err != nil {
				t.Fatalf("%s with %q: %v", op, step.rule, err)
			}
			if _, err := os.Stat(filepath.Join(root, "notes/a.md")); err != nil {
				t.Errorf("%s with %q: %v", op, step.rule, err)
			}
			if _, err := os.Stat(filepath.Join(root, "notes/b.md")); (err == nil) != step.b {
				t.Errorf("%s with %q: notes/b.md there = %v, want %v", op, step.rule, err == nil, step.b)
			}
		}
	}
}

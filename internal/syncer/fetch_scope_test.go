package syncer

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const systemRsync = "/usr/bin/rsync"

func requireOpenrsync(t *testing.T) string {
	t.Helper()
	if out, err := osexec.Command(systemRsync, "--version").CombinedOutput(); err != nil || !strings.Contains(string(out), "openrsync") {
		t.Skipf("%s is not openrsync", systemRsync)
	}
	return systemRsync
}

// fetchedFiles lists the files of the workspace, without the sync store and the
// .gitignore dot writes for it.
func fetchedFiles(t *testing.T, f *intakeFixture) []string {
	t.Helper()
	var got []string
	err := filepath.WalkDir(f.local, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == ".dotfiles" {
			return filepath.SkipDir
		}
		if !d.IsDir() && d.Name() != ".gitignore" {
			rel, _ := filepath.Rel(f.local, path)
			got = append(got, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	return got
}

// An allow rule brings nothing into a fetch from beside the requested paths,
// and still opts in a secret below a requested directory (#813).
func TestFetchScope_AllowRulesStayInside(t *testing.T) {
	for name, client := range map[string]func(*testing.T) string{"rsync 3.x": requirePeerRsync, "openrsync": requireOpenrsync} {
		for _, ssh := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s ssh=%v", name, ssh), func(t *testing.T) {
				f := newIntakeFixture(t)
				f.cfg.RsyncPath = client(t)
				f.cfg.AllowPatterns = []string{"/guides/sync.md", "/proj/.env", "beside.md"}
				if err := os.WriteFile(f.cfg.ExcludesFile, []byte("private.md\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				for _, rel := range []string{
					"guides/sync.md", "guides/other.md", "beside.md", ".env.example", "other/.env.example",
					"specs/README.md", "specs/beside.md", "specs/deep/.env.example", "specs/[x] a?.md", "specs/x ab.md",
					"proj/a.md", "proj/.env", "proj/.env.example", "proj/sub/app.pem", "proj/sub/private.md", "proj/sub/b.md",
				} {
					f.writeMirror(rel, "x")
				}
				if ssh {
					// A peer that runs the remote command on this host.
					bin := t.TempDir()
					if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\nshift\nexec sh -c \"$*\"\n"), 0o755); err != nil {
						t.Fatal(err)
					}
					t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
					f.cfg.Target = Target{Kind: TargetSSH, Host: "peer", Path: f.mirror + "/"}
					f.cfg.RemoteRsyncPath = f.cfg.RsyncPath
				}
				rels := []string{"proj/sub/b.md", "specs/README.md", "specs/[x] a?.md", "proj"}
				res, err := Fetch(context.Background(), f.runner, f.cfg, rels, false)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(res.Fetched, rels) {
					t.Errorf("Fetched = %v, want %v", res.Fetched, rels)
				}
				want := []string{"proj/.env", "proj/.env.example", "proj/a.md", "proj/sub/b.md", "specs/README.md", "specs/[x] a?.md"}
				if got := fetchedFiles(t, f); !slices.Equal(got, want) {
					t.Errorf("the fetch brought %v, want %v", got, want)
				}
			})
		}
	}
}

// 1,800 files in one deep directory start and arrive, and the scope adds next
// to nothing to the arguments: macOS limits those to 1 MiB (#813).
func TestFetchScope_LargeBatchStarts(t *testing.T) {
	f := newIntakeFixture(t)
	log := filepath.Join(t.TempDir(), "size")
	stub := filepath.Join(t.TempDir(), "rsync")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" | wc -c > '%s'\nexec '%s' \"$@\"\n", log, requirePeerRsync(t))
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	f.cfg.RsyncPath = stub
	f.cfg.AllowPatterns = []string{"/guides/sync.md"}
	f.writeMirror("guides/sync.md", "x")
	dir := strings.TrimSuffix(strings.Repeat(strings.Repeat("d", 59)+"/", 5), "/")
	var rels []string
	var entries []fetchEntry
	for i := range 1800 {
		rel := fmt.Sprintf("%s/%04d.md", dir, i)
		f.writeMirror(rel, "x")
		rels = append(rels, rel)
		entries = append(entries, fetchEntry{rel: rel, known: true})
	}
	if _, err := Fetch(context.Background(), f.runner, f.cfg, rels, false); err != nil {
		t.Fatal(err)
	}
	if got := fetchedFiles(t, f); !slices.Equal(got, rels) {
		t.Errorf("the fetch brought %d files, want %d", len(got), len(rels))
	}
	scope, err := fetchScopeArgs(entries)
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	size, err := strconv.Atoi(strings.TrimSpace(string(body)))
	if limit := len(strings.Join(scope, "\n")) + 16<<10; err != nil || size > limit {
		t.Errorf("rsync got %d bytes of arguments, want at most %d (%v)", size, limit, err)
	}
}

// rsync skips symlinks, so a requested link, or a path below one, is not
// reported as fetched (#813).
func TestFetchScope_SymlinkIsNotFetched(t *testing.T) {
	requireRsync(t)
	f := newIntakeFixture(t)
	f.writeMirror("real/deep/a.md", "x")
	if err := os.Symlink("real", filepath.Join(f.mirror, "link")); err != nil {
		t.Fatal(err)
	}
	res, err := Fetch(context.Background(), f.runner, f.cfg, []string{"link/deep/a.md", "link", "real/deep/a.md"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Fetched, []string{"real/deep/a.md"}) || !slices.Equal(res.Excluded, []string{"link/deep/a.md", "link"}) {
		t.Errorf("Fetched = %v, Excluded = %v", res.Fetched, res.Excluded)
	}
	if got := fetchedFiles(t, f); !slices.Equal(got, []string{"real/deep/a.md"}) {
		t.Errorf("the fetch brought %v", got)
	}
}

// With no rsync 3.x installed a simple rule still fetches, and a rule that
// needs one in an include.txt no fetch reads does not stop it (#804).
func TestFetchScope_OldClientAlone(t *testing.T) {
	client := requireOpenrsync(t)
	withLocalRsyncCandidates(t, client)
	f := newIntakeFixture(t)
	f.cfg.RsyncPath = client
	for path, rule := range map[string]string{f.cfg.ExcludesFile: "private*.md\n", f.cfg.IncludeFile: "[ab].md\n"} {
		if err := os.WriteFile(path, []byte(rule), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f.cfg.IncludePatterns = []string{"[ab].md"}
	f.writeMirror("notes/a.md", "x")
	f.writeMirror("notes/private-1.md", "x")
	res, err := Fetch(context.Background(), f.runner, f.cfg, []string{"notes", "notes/private-1.md"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Excluded, []string{"notes/private-1.md"}) {
		t.Errorf("Excluded = %v", res.Excluded)
	}
	if got := fetchedFiles(t, f); !slices.Equal(got, []string{"notes/a.md"}) {
		t.Errorf("the fetch brought %v, want notes/a.md", got)
	}
}

// rsync ignores a rule of 1024 bytes or more and exits 0, so a path whose rule
// gets that long is refused by name instead of left out in silence. Only the
// rules a path needs count: a file has no recursive one.
func TestFetchScope_RuleRsyncIgnoresIsRefused(t *testing.T) {
	long := strings.TrimSuffix(strings.Repeat(strings.Repeat("d", 99)+"/", 11), "/")
	backslashes := strings.Repeat(`\`, 510)
	for _, c := range []struct {
		name    string
		entry   fetchEntry
		refused bool
	}{
		{"unknown shape below the limit", fetchEntry{rel: long[:1019]}, false},
		{"unknown shape at the limit", fetchEntry{rel: long[:1020]}, true},
		{"directory at the limit", fetchEntry{rel: long[:1020], known: true, isDir: true}, true},
		{"file below the limit", fetchEntry{rel: long[:1022], known: true}, false},
		{"file at the limit", fetchEntry{rel: long[:1023], known: true}, true},
		{"file whose parent rule is below the limit", fetchEntry{rel: backslashes + "/f", known: true}, false},
		{"file whose parent rule is over the limit", fetchEntry{rel: backslashes + `\/f`, known: true}, true},
	} {
		_, err := writeFetchScope(t.TempDir(), &syncFilter{}, []fetchEntry{c.entry})
		if (err != nil) != c.refused {
			t.Errorf("%s: err = %v, want refused = %v", c.name, err, c.refused)
		}
	}
}

// A file whose escaped path is 1022 bytes, the longest rsync still reads, is
// fetched, and the secret beside it stays out.
func TestFetchScope_LongestFileRuleTransfers(t *testing.T) {
	for name, client := range map[string]func(*testing.T) string{"rsync 3.x": requirePeerRsync, "openrsync": requireOpenrsync} {
		t.Run(name, func(t *testing.T) {
			f := newIntakeFixture(t)
			f.cfg.RsyncPath = client(t)
			dir := strings.Repeat("[", 170) + "/" + strings.Repeat("[", 170)
			rel := dir + "/" + strings.Repeat("[", 170)
			if pattern, err := literalRsyncPattern(rel); err != nil || len("/"+pattern) != 1023 {
				t.Fatalf("the rule is %d bytes, %v", len("/"+pattern), err)
			}
			f.writeMirror(rel, "x")
			f.writeMirror(dir+"/.env.example", "x")
			if _, err := Fetch(context.Background(), f.runner, f.cfg, []string{rel}, false); err != nil {
				t.Fatal(err)
			}
			if got := fetchedFiles(t, f); !slices.Equal(got, []string{rel}) {
				t.Errorf("the fetch brought %d files, want the requested one", len(got))
			}
		})
	}
}

// A path no filter rule can name is refused with the way out, and fetching the
// folder above it brings the file, also when the path is named along with it.
func TestFetchScope_RefusalNamesTheWayOut(t *testing.T) {
	for name, client := range map[string]func(*testing.T) string{"rsync 3.x": requirePeerRsync, "openrsync": requireOpenrsync} {
		for kind, file := range map[string]string{"long rule": strings.Repeat("[", 200), "line separator": "a\nb"} {
			t.Run(name+" "+kind, func(t *testing.T) {
				f := newIntakeFixture(t)
				f.cfg.RsyncPath = client(t)
				dir := strings.Repeat("[", 170) + "/" + strings.Repeat("[", 170)
				rel := dir + "/" + file
				f.writeMirror(rel, "x")
				_, err := Fetch(context.Background(), f.runner, f.cfg, []string{rel}, false)
				if err == nil || !strings.Contains(err.Error(), "fetch a folder above it") {
					t.Fatalf("err = %v, want the way out", err)
				}
				for _, rels := range [][]string{{dir}, {dir, rel}} {
					if err := os.RemoveAll(filepath.Join(f.local, strings.Split(rel, "/")[0])); err != nil {
						t.Fatal(err)
					}
					if _, err := Fetch(context.Background(), f.runner, f.cfg, rels, false); err != nil {
						t.Fatal(err)
					}
					if got := fetchedFiles(t, f); !slices.Equal(got, []string{rel}) {
						t.Errorf("the fetch of %d paths brought %d files, want the refused one", len(rels), len(got))
					}
				}
			})
		}
	}
}

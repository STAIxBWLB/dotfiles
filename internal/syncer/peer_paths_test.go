package syncer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	osexec "os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// peerPathsSandbox is peerDryRunSandbox with operator lists in its store.
func peerPathsSandbox(t *testing.T, ignore string, allow ...string) (cfg *Config, here, there string) {
	t.Helper()
	cfg, paths := peerDryRunSandbox(t)
	cfg.ExcludesFile = filepath.Join(paths.StoreDir, "exclude.txt")
	cfg.IgnoreFile = filepath.Join(paths.StoreDir, "ignore.txt")
	cfg.AllowPatterns = allow
	writeTree(t, paths.StoreDir, map[string]string{"exclude.txt": "node_modules/\n.venv/\n", "ignore.txt": ignore})
	return cfg, strings.TrimRight(cfg.LocalPath, "/"), cfg.Target.Path
}

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// readTree maps every file and symlink below root to its content.
func readTree(t *testing.T, root string) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			got[rel] = "symlink"
		case d.IsDir():
			if entries, err := os.ReadDir(p); err == nil && len(entries) == 0 {
				got[rel+"/"] = "empty"
			}
		default:
			body, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			got[rel] = string(body)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func syncPaths(t *testing.T, cfg *Config, edit func(*PeerSyncOptions), names ...string) (*PeerPathsResult, error) {
	t.Helper()
	opts := PeerSyncOptions{Config: cfg, Runner: peerScheduleRunner(false), Probe: peerScheduleRunner(false)}
	if edit != nil {
		edit(&opts)
	}
	if opts.DryRun {
		opts.Runner = peerScheduleRunner(true)
	}
	return PeerSyncPaths(context.Background(), opts, names)
}

func wantTree(t *testing.T, where string, got, want map[string]string) {
	t.Helper()
	if maps.Equal(got, want) {
		return
	}
	for _, rel := range slices.Sorted(maps.Keys(got)) {
		if want[rel] != got[rel] {
			t.Errorf("%s: %s = %q, want %q", where, rel, got[rel], want[rel])
		}
	}
	for _, rel := range slices.Sorted(maps.Keys(want)) {
		if _, ok := got[rel]; !ok {
			t.Errorf("%s: %s is missing", where, rel)
		}
	}
}

// The named folder travels, and only what the inner layers let through. The
// rule may also name the contents, or a folder above the named one.
func TestPeerSyncPathsCopiesOnlyTheNamedFolder(t *testing.T) {
	for _, rule := range []string{"/lab/run/", "/lab/run/\n/lab/run/**", "/lab/run", "/lab/", "/lab/**", "run/"} {
		t.Run(rule, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, rule+"\n/other/\n*.tmp\n", ".env.shared")
			writeTree(t, here, map[string]string{
				"lab/run/a.txt":               "a",
				"lab/run/sub/b [1].txt":       "b",
				"lab/run/c.tmp":               "tmp",
				"lab/run/.git/config":         "git",
				"lab/run/.env":                "secret",
				"lab/run/keep/.env.shared":    "allowed",
				"lab/run/id_rsa":              "secret",
				"lab/run/node_modules/m.js":   "module",
				"lab/run/.cache/x":            "cache",
				"lab/run/.worktrees/w/x.txt":  "worktree",
				"lab/beside.txt":              "beside",
				"other/o.txt":                 "other",
				"regular.txt":                 "regular",
				"scratchpad/temp/lab/run/z.x": "temp",
			})
			if err := os.Symlink("a.txt", filepath.Join(here, "lab/run/link")); err != nil {
				t.Fatal(err)
			}
			writeTree(t, there, map[string]string{"lab/run/from-peer.txt": "peer", "lab/run/node_modules/p.js": "module"})
			hereBefore, thereBefore := readTree(t, here), readTree(t, there)

			preview, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.DryRun = true }, "lab/run")
			if err != nil {
				t.Fatal(err)
			}
			wantTree(t, "this Mac after a dry run", readTree(t, here), hereBefore)
			wantTree(t, "the peer after a dry run", readTree(t, there), thereBefore)

			res, err := syncPaths(t, cfg, nil, "lab/run")
			if err != nil {
				t.Fatal(err)
			}
			pushed := []string{"lab/run/a.txt", "lab/run/keep/.env.shared", "lab/run/sub/b [1].txt"}
			for name, r := range map[string]*PeerPathsResult{"dry run": preview, "run": res} {
				if !slices.Equal(r.Pushed, pushed) || !slices.Equal(r.Pulled, []string{"lab/run/from-peer.txt"}) {
					t.Errorf("%s: pushed %q, pulled %q", name, r.Pushed, r.Pulled)
				}
			}
			hereBefore["lab/run/from-peer.txt"] = "peer"
			for _, rel := range pushed {
				thereBefore[rel] = hereBefore[rel]
			}
			wantTree(t, "this Mac", readTree(t, here), hereBefore)
			wantTree(t, "the peer", readTree(t, there), thereBefore)
		})
	}
}

// The newer copy wins on each side and the replaced one stays recoverable.
func TestPeerSyncPathsKeepsTheReplacedCopy(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/run/\n")
	writeTree(t, here, map[string]string{"run/newer-here": "new", "run/newer-there": "old", "run/only-here": "h"})
	writeTree(t, there, map[string]string{"run/newer-here": "old", "run/newer-there": "new", "run/only-there": "t"})
	past := time.Now().Add(-time.Hour)
	for _, p := range []string{filepath.Join(here, "run/newer-there"), filepath.Join(there, "run/newer-here")} {
		if err := os.Chtimes(p, past, past); err != nil {
			t.Fatal(err)
		}
	}
	res, err := syncPaths(t, cfg, nil, filepath.Join(here, "run"))
	if err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{here, there} {
		got := readTree(t, root)
		for rel, want := range map[string]string{"run/newer-here": "new", "run/newer-there": "new", "run/only-here": "h", "run/only-there": "t"} {
			if got[rel] != want {
				t.Errorf("%s = %q, want %q", filepath.Join(root, rel), got[rel], want)
			}
		}
	}
	stash := filepath.Join(".sync-conflicts", res.ConflictStamp)
	if got := readTree(t, filepath.Join(here, stash)); len(got) != 1 || got["from-gdrive/run/newer-there"] != "old" {
		t.Errorf("copies kept here: %v", got)
	}
	if got := readTree(t, filepath.Join(there, stash)); len(got) != 1 || got["from-workspace/run/newer-here"] != "old" {
		t.Errorf("copies kept on the peer: %v", got)
	}
}

// On a volume that ignores case the two Macs can spell one file in two ways. The
// preview knows it by the name on this disk.
func TestPeerSyncPathsPreviewKnowsTheOtherSpelling(t *testing.T) {
	for _, tc := range []struct {
		name        string
		here, there map[string]string
		pulled      []string
	}{
		{"a file here, a folder there", map[string]string{"run/go": "a"}, map[string]string{"run/GO/ast/ast.go": "b"}, []string{"run/GO/ast/ast.go"}},
		{"same time, other size", map[string]string{"run/go/x.go": "a"}, map[string]string{"run/GO/X.go": "bb"}, []string{"run/GO/X.go"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, "/run/\n")
			writeTree(t, here, tc.here)
			writeTree(t, there, tc.there)
			if _, err := os.Lstat(filepath.Join(here, "RUN")); err != nil {
				t.Skip("this volume tells letter case apart")
			}
			stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
			for root, tree := range map[string]map[string]string{here: tc.here, there: tc.there} {
				for rel := range tree {
					if err := os.Chtimes(filepath.Join(root, rel), stamp, stamp); err != nil {
						t.Fatal(err)
					}
				}
			}
			preview, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.DryRun = true }, "run")
			if err != nil {
				t.Fatal(err)
			}
			res, err := syncPaths(t, cfg, nil, "run")
			if err != nil {
				t.Fatal(err)
			}
			for name, r := range map[string]*PeerPathsResult{"dry run": preview, "run": res} {
				if !slices.Equal(r.Pulled, tc.pulled) || len(r.Pushed) != 0 {
					t.Errorf("%s: pulled %q, pushed %q; want %q and none", name, r.Pulled, r.Pushed, tc.pulled)
				}
			}
		})
	}
}

// With --verbose the text of rsync itself reaches the terminal, so the preview
// push may not name there what the final list leaves out.
func TestPeerSyncPathsVerbosePreviewAgreesWithItsList(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/run/\n")
	cfg.Verbose = true
	writeTree(t, here, map[string]string{"run/x": "a", "run/mine": "m"})
	writeTree(t, there, map[string]string{"run/x": "bb"})
	stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, root := range []string{here, there} {
		if err := os.Chtimes(filepath.Join(root, "run/x"), stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	out, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = out
	res, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.DryRun = true }, "run")
	os.Stdout = stdout
	out.Close()
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"run/mine"}; !slices.Equal(res.Pushed, want) {
		t.Errorf("pushed %q, want %q", res.Pushed, want)
	}
	text, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(text), " run/x\n"); n != 1 || !strings.Contains(string(text), " run/mine\n") {
		t.Errorf("run/x is named %d times, want once, for the pull:\n%s", n, text)
	}
}

// A socket or a named pipe is no file to copy, in either direction.
func TestPeerSyncPathsLeavesSpecialFilesOut(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/run/\n")
	for _, dir := range []string{filepath.Join(here, "run/here"), filepath.Join(there, "run/there")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, dryRun := range []bool{true, false} {
		res, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.DryRun = dryRun }, "run")
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(res.Pulled, []string{"run/there/"}) || !slices.Equal(res.Pushed, []string{"run/here/"}) {
			t.Errorf("dry run %v: pulled %q, pushed %q", dryRun, res.Pulled, res.Pushed)
		}
	}
	for _, copied := range []string{filepath.Join(here, "run/there/pipe"), filepath.Join(there, "run/here/pipe")} {
		if _, err := os.Lstat(copied); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s was copied: %v", copied, err)
		}
	}
}

// The preview names what the run then writes: a file that the pull brings is
// not pushed back, and a folder that holds no file to copy is named too, since
// it can take the place of a link or a file.
func TestPeerSyncPathsPreviewMatchesTheRun(t *testing.T) {
	link := func(t *testing.T, root string) {
		if err := os.MkdirAll(filepath.Join(root, "run"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("elsewhere", filepath.Join(root, "run/x")); err != nil {
			t.Fatal(err)
		}
	}
	folder := func(rel string) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			if err := os.MkdirAll(filepath.Join(root, rel), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	files := func(tree map[string]string) func(*testing.T, string) {
		return func(t *testing.T, root string) { writeTree(t, root, tree) }
	}
	for _, tc := range []struct {
		name           string
		here, there    func(*testing.T, string)
		pulled, pushed []string
		kept           string // the replaced copy, below .sync-conflicts/<stamp>
	}{
		{"same time, other size", files(map[string]string{"run/x": "a"}), files(map[string]string{"run/x": "bb"}), []string{"run/x"}, nil, "from-gdrive/run/x"},
		{"a file here, a folder with a file there", files(map[string]string{"run/x": "a"}), files(map[string]string{"run/x/y": "b"}), []string{"run/x/y"}, nil, "from-gdrive/run/x"},
		{"an empty folder here, a file there", folder("run/x"), files(map[string]string{"run/x": "b"}), []string{"run/x"}, nil, ""},
		{"a file here, an empty folder there", files(map[string]string{"run/x": "a"}), folder("run/x"), []string{"run/x/"}, nil, "from-gdrive/run/x"},
		{"a link here, an empty folder there", link, folder("run/x"), []string{"run/x/"}, nil, "from-gdrive/run/x"},
		{"a link here, a folder with only filtered files there", link, files(map[string]string{"run/x/.env": "s"}), []string{"run/x/"}, nil, "from-gdrive/run/x"},
		{"a link here, a file there", link, files(map[string]string{"run/x": "b"}), []string{"run/x"}, nil, "from-gdrive/run/x"},
		{"a link there, an empty folder here", folder("run/x"), link, nil, []string{"run/x/"}, "from-workspace/run/x"},
		{"a link there, a folder with a file here", files(map[string]string{"run/x/y": "a"}), link, nil, []string{"run/x/y"}, "from-workspace/run/x"},
		{"a file here, a folder in a folder there", files(map[string]string{"run/x": "a"}), folder("run/x/deep"), []string{"run/x/deep/"}, nil, "from-gdrive/run/x"},
		{"a file here with a name that rsync reads as a rule", files(map[string]string{"run/[a]*": "a"}), files(map[string]string{"run/[a]*/y": "b", "run/ab": "c"}), []string{"run/[a]*/y", "run/ab"}, nil, "from-gdrive/run/[a]*"},
		{"a file here with a line break in its name, a folder there", files(map[string]string{"run/a\nb": "a", "run/a-b": "c"}), files(map[string]string{"run/a\nb/y": "b"}), []string{"run/a\nb/y"}, []string{"run/a-b"}, "from-gdrive/run/a\nb"},
		{"a link here above folders there", link, files(map[string]string{"run/x/deep/y": "b"}), []string{"run/x/deep/y"}, nil, "from-gdrive/run/x"},
		{"new folders in a new folder", folder("run/x/한 [1]"), folder("run"), nil, []string{"run/x/한 [1]/"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, "/run/\n")
			tc.here(t, here)
			tc.there(t, there)
			stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
			for _, root := range []string{here, there} {
				if info, err := os.Lstat(filepath.Join(root, "run/x")); err == nil && info.Mode().IsRegular() {
					if err := os.Chtimes(filepath.Join(root, "run/x"), stamp, stamp); err != nil {
						t.Fatal(err)
					}
				}
			}
			preview, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.DryRun = true }, "run")
			if err != nil {
				t.Fatal(err)
			}
			res, err := syncPaths(t, cfg, nil, "run")
			if err != nil {
				t.Fatal(err)
			}
			for name, r := range map[string]*PeerPathsResult{"dry run": preview, "run": res} {
				if !slices.Equal(r.Pulled, tc.pulled) || !slices.Equal(r.Pushed, tc.pushed) {
					t.Errorf("%s: pulled %q, pushed %q; want %q and %q", name, r.Pulled, r.Pushed, tc.pulled, tc.pushed)
				}
			}
			if tc.kept != "" {
				root := here
				if strings.HasPrefix(tc.kept, "from-workspace/") {
					root = there
				}
				if _, err := os.Lstat(filepath.Join(root, conflictsDirName, res.ConflictStamp, tc.kept)); err != nil {
					t.Errorf("the replaced copy: %v", err)
				}
			}
		})
	}
}

func TestPeerSyncPathsOneWay(t *testing.T) {
	for _, tc := range []struct {
		name                string
		edit                func(*PeerSyncOptions)
		wantHere, wantThere bool
	}{
		{"pull only", func(o *PeerSyncOptions) { o.PullOnly = true }, true, false},
		{"push only", func(o *PeerSyncOptions) { o.PushOnly = true }, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, "/run/\n")
			writeTree(t, here, map[string]string{"run/h": "h"})
			writeTree(t, there, map[string]string{"run/t": "t"})
			if _, err := syncPaths(t, cfg, tc.edit, "run"); err != nil {
				t.Fatal(err)
			}
			if _, ok := readTree(t, here)["run/t"]; ok != tc.wantHere {
				t.Errorf("pulled = %v", ok)
			}
			if _, ok := readTree(t, there)["run/h"]; ok != tc.wantThere {
				t.Errorf("pushed = %v", ok)
			}
		})
	}
}

// A path on one Mac only goes to the other, folders above it included. An
// item an inner rule holds back travels when it is the named path itself.
func TestPeerSyncPathsNamedItems(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/run/\n*.log\n")
	writeTree(t, here, map[string]string{
		"run/deep/a.txt":              "a",
		"run/node_modules/m.js":       "m",
		"docs/one.log":                "log",
		"docs/two.log":                "log",
		"repo/.worktrees/w1/file.txt": "w1",
		"repo/.worktrees/w2/file.txt": "w2",
		"repo/.worktrees/w1/.git":     "gitdir: x",
	})
	writeTree(t, there, map[string]string{"run/there/b.txt": "b"})
	if _, err := syncPaths(t, cfg, nil, "run/deep", "run/node_modules", "docs/one.log", "repo/.worktrees/w1", "run/there"); err != nil {
		t.Fatal(err)
	}
	wantTree(t, "the peer", readTree(t, there), map[string]string{
		"peer-only.txt":               "peer\n",
		"run/deep/a.txt":              "a",
		"run/node_modules/m.js":       "m",
		"docs/one.log":                "log",
		"repo/.worktrees/w1/file.txt": "w1",
		"run/there/b.txt":             "b",
	})
	if got := readTree(t, here)["run/there/b.txt"]; got != "b" {
		t.Errorf("run/there/b.txt here = %q", got)
	}
}

// A rule that is lifted for one named folder still applies in the others: a run
// with several names copies what a run for each of them copies.
func TestPeerSyncPathsLiftsARuleOnlyInItsFolder(t *testing.T) {
	const ignore = "scripts/*\n/scripts/\n/lab/run/\n/docs/**\n"
	files := map[string]string{
		"scripts/a.sh":         "a",
		"scripts/deep/b.sh":    "b",
		"lab/run/c.txt":        "c",
		"lab/run/scripts/d.sh": "d",
		"docs/e.txt":           "e",
	}
	names := []string{"scripts", "lab/run", "docs/e.txt"}
	for _, pull := range []bool{false, true} {
		t.Run(fmt.Sprintf("pull %v", pull), func(t *testing.T) {
			run := func(dryRun bool, runs ...[]string) (map[string]string, []string) {
				cfg, here, there := peerPathsSandbox(t, ignore)
				from, to := here, there
				if pull {
					from, to = there, here
				}
				writeTree(t, from, files)
				var listed []string
				for _, names := range runs {
					res, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.DryRun, o.PushOnly, o.PullOnly = dryRun, !pull, pull }, names...)
					if err != nil {
						t.Fatal(err)
					}
					listed = append(append(listed, res.Pulled...), res.Pushed...)
				}
				slices.Sort(listed)
				got := map[string]string{}
				for rel, body := range readTree(t, to) {
					if !strings.HasPrefix(rel, ".") {
						got[rel] = body
					}
				}
				return got, listed
			}
			var single [][]string
			for _, name := range names {
				single = append(single, []string{name})
			}
			want, wantListed := run(false, single...)
			if want["scripts/a.sh"] != "a" || want["lab/run/c.txt"] != "c" || want["docs/e.txt"] != "e" || want["lab/run/scripts/d.sh"] != "" {
				t.Fatalf("one run for each name copied %v", want)
			}
			got, listed := run(false, names)
			wantTree(t, "one run", got, want)
			_, preview := run(true, names)
			for what, l := range map[string][]string{"run": listed, "dry run": preview} {
				if !slices.Equal(l, wantListed) {
					t.Errorf("%s: listed %q, want %q", what, l, wantListed)
				}
			}
		})
	}
}

// Only a folder has a folder inside it to name, and a rule that ends in a slash
// does not exclude a file.
func TestPeerSyncPathsGivesNoFolderAdviceForAFile(t *testing.T) {
	cfg, here, _ := peerPathsSandbox(t, "")
	writeTree(t, here, map[string]string{"README.md": "r"})
	_, err := syncPaths(t, cfg, nil, "README.md")
	if err == nil || !strings.Contains(err.Error(), "run dot peer sync without a path") || strings.Contains(err.Error(), "folder") {
		t.Errorf("err = %v", err)
	}
}

// Many files in a folder that this disk spells another way must not make the
// preview read the folder above it once for each of them.
func TestTakenByPullReadsAFolderOnce(t *testing.T) {
	root := t.TempDir()
	const siblings, files = 300, 100
	tree := map[string]string{}
	for i := range siblings {
		tree[fmt.Sprintf("s%d", i)] = ""
	}
	var names, want []string
	for i := range files {
		name := fmt.Sprintf("f%03d", i)
		tree["go/"+name] = ""
		names, want = append(names, "GO/"+name), append(want, "go/"+name)
	}
	writeTree(t, root, tree)
	if _, err := os.Lstat(filepath.Join(root, "GO")); err != nil {
		t.Skip("this volume tells letter case apart")
	}
	var got []string
	allocs := testing.AllocsPerRun(1, func() {
		var err error
		if got, err = takenByPull(root, names); err != nil {
			t.Fatal(err)
		}
	})
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	// One read of the folder allocates a few times for each entry.
	if limit := float64(20 * (siblings + files)); allocs > limit {
		t.Errorf("%.0f allocations, want at most %.0f", allocs, limit)
	}
}

// A folder can spell its files as the disk does while a pull names each of them
// in another letter case. The preview reads that folder once, not once a file.
func TestTakenByPullReadsAFolderOnceForItsFiles(t *testing.T) {
	root := t.TempDir()
	const files = 300
	tree := map[string]string{}
	var names, want []string
	for i := range files {
		tree[fmt.Sprintf("go/f%03d", i)] = ""
		names, want = append(names, fmt.Sprintf("go/F%03d", i)), append(want, fmt.Sprintf("go/f%03d", i))
	}
	writeTree(t, root, tree)
	if _, err := os.Lstat(filepath.Join(root, "go/F000")); err != nil {
		t.Skip("this volume tells letter case apart")
	}
	var got []string
	allocs := testing.AllocsPerRun(1, func() {
		var err error
		if got, err = takenByPull(root, names); err != nil {
			t.Fatal(err)
		}
	})
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	// One read of the folder and one lookup for each file allocate a few times
	// each. A read for each file allocates for every entry, files times.
	if limit := float64(40 * files); allocs > limit {
		t.Errorf("%.0f allocations, want at most %.0f", allocs, limit)
	}
}

// A typed name takes the spelling of the disk where the entry of the disk is
// the same name in another letter case or Unicode form. A ligature is not its
// letters: a disk that ignores case opens fixtures for it, and a Mac that tells
// them apart may hold both, so the name is refused and not rewritten.
func TestSpellingOfTheDiskKeepsALigatureApart(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{"fixtures/b": ""})
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(filepath.Join(root, "fixtures"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := spelledAmong(root, entries, "ﬁxtures", info); err == nil || !strings.Contains(err.Error(), "does not list") {
		t.Errorf("the ligature is spelled %q (%v), want a refusal", got, err)
	}
	if got, err := spelledAmong(root, entries, "Fixtures", info); err != nil || got != "fixtures" {
		t.Errorf("Fixtures is spelled %q (%v), want fixtures", got, err)
	}
	if _, err := os.Lstat(filepath.Join(root, "ﬁxtures")); err != nil {
		t.Skip("this volume does not open fixtures for the ligature")
	}
	if got, err := takenByPull(root, []string{"ﬁxtures/b"}); err == nil || !strings.Contains(err.Error(), "does not list") {
		t.Errorf("a pull of the ligature takes %q (%v), want a refusal", got, err)
	}
}

// A linked worktree belongs to one Mac. The regular sync leaves it out, and so
// does a named folder around it, in both directions: the scan of the regular
// sync stops at the rule that holds the named folder back.
func TestPeerSyncPathsLeavesNestedWorktreesOut(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/run/\n")
	writeTree(t, here, map[string]string{
		"run/a.txt": "a", "run/feature/w.txt": "w",
		"run/deep/keep.txt": "k", "run/deep/tree/w.txt": "w",
	})
	gitdirs := t.TempDir()
	makeFakeGitdir(t, filepath.Join(here, "run/feature"), filepath.Join(gitdirs, "feature"), true)
	makeFakeGitdir(t, filepath.Join(here, "run/deep/tree"), filepath.Join(gitdirs, "tree"), true)
	writeTree(t, there, map[string]string{"run/b.txt": "b", "run/feature/p.txt": "p"})

	preview, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.DryRun = true }, "run")
	if err != nil {
		t.Fatal(err)
	}
	res, err := syncPaths(t, cfg, nil, "run")
	if err != nil {
		t.Fatal(err)
	}
	for name, r := range map[string]*PeerPathsResult{"dry run": preview, "run": res} {
		if !slices.Equal(r.Pulled, []string{"run/b.txt"}) || !slices.Equal(r.Pushed, []string{"run/a.txt", "run/deep/keep.txt"}) {
			t.Errorf("%s: pulled %q, pushed %q; want only run/b.txt, and run/a.txt with run/deep/keep.txt", name, r.Pulled, r.Pushed)
		}
	}
	wantTree(t, "the peer", readTree(t, there), map[string]string{
		"peer-only.txt":     "peer\n",
		"run/a.txt":         "a",
		"run/b.txt":         "b",
		"run/deep/keep.txt": "k",
		"run/feature/p.txt": "p",
	})
	if _, err := os.Lstat(filepath.Join(here, "run/feature/p.txt")); err == nil {
		t.Error("the pull wrote into the worktree run/feature")
	}
	// The worktrees of a named folder hold for this run only.
	if _, err := os.Lstat(cfg.LocalPaths.WorktreesFile); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the run stored a worktree list: %v", err)
	}
}

// Below the named folder the rules hold again, and the scan for worktrees stops
// where the copy does. A folder that the rules leave out is not read: one that
// cannot be read, or that holds a worktree no rule can name, does not stop the
// run. This holds below a folder that the regular sync leaves out whole too.
func TestPeerSyncPathsDoesNotReadWhatTheRulesLeaveOut(t *testing.T) {
	for _, tc := range []struct{ name, ignore, named string }{
		{"an ignored folder", "/run/\n", "run"},
		{"a worktree", "", ".worktrees/topic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, tc.ignore)
			writeTree(t, here, map[string]string{
				tc.named + "/a.txt":                 "a",
				tc.named + "/node_modules/pkg/x.js": "x",
				tc.named + "/.venv/bin/python":      "p",
			})
			makeFakeGitdir(t, filepath.Join(here, tc.named, "node_modules/odd\nname"), filepath.Join(t.TempDir(), "gitdir"), true)
			if os.Geteuid() != 0 {
				locked := filepath.Join(here, tc.named, ".venv")
				if err := os.Chmod(locked, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
			}
			for _, dry := range []bool{true, false} {
				res, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PushOnly = true; o.DryRun = dry }, tc.named)
				if err != nil {
					t.Fatalf("dry run %v: %v", dry, err)
				}
				if !slices.Equal(res.Pushed, []string{tc.named + "/a.txt"}) {
					t.Errorf("dry run %v: pushed %q, want only %s/a.txt", dry, res.Pushed, tc.named)
				}
			}
			wantTree(t, "the peer", readTree(t, there), map[string]string{"peer-only.txt": "peer\n", tc.named + "/a.txt": "a"})
		})
	}
}

// A named folder that can be seen and not read stops the run, and the message
// names the folder and the way out.
func TestPeerSyncPathsNamesTheFixForAFolderItCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every folder")
	}
	cfg, here, _ := peerPathsSandbox(t, "/run/\n")
	writeTree(t, here, map[string]string{"run/a.txt": "a"})
	locked := filepath.Join(here, "run")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	for _, dry := range []bool{true, false} {
		_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PushOnly = true; o.DryRun = dry }, "run")
		if err == nil || !strings.Contains(err.Error(), locked) || !strings.Contains(err.Error(), "chmod u+rx") {
			t.Errorf("dry run %v: %v, want the folder %s and the fix (chmod u+rx)", dry, err, locked)
		}
	}
}

// A named worktree is a folder that the regular sync never enters, and a
// worktree inside it stays out all the same.
func TestPeerSyncPathsLeavesWorktreesInANamedWorktreeOut(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "")
	writeTree(t, here, map[string]string{".worktrees/topic/a.txt": "a", ".worktrees/topic/tmp/inner/w.txt": "w"})
	gitdirs := t.TempDir()
	makeFakeGitdir(t, filepath.Join(here, ".worktrees/topic"), filepath.Join(gitdirs, "topic"), true)
	makeFakeGitdir(t, filepath.Join(here, ".worktrees/topic/tmp/inner"), filepath.Join(gitdirs, "inner"), true)
	res, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PushOnly = true }, ".worktrees/topic")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Pushed, []string{".worktrees/topic/a.txt", ".worktrees/topic/tmp/"}) {
		t.Errorf("pushed %q, want .worktrees/topic/a.txt and the empty folder .worktrees/topic/tmp/", res.Pushed)
	}
	if got := readTree(t, there)[".worktrees/topic/tmp/inner/w.txt"]; got != "" {
		t.Errorf("the worktree .worktrees/topic/tmp/inner reached the peer: w.txt = %q", got)
	}
}

// A worktree that is named itself travels as plain files, as before.
func TestPeerSyncPathsCopiesANamedWorktree(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/run/\n")
	writeTree(t, here, map[string]string{"run/feature/w.txt": "w"})
	makeFakeGitdir(t, filepath.Join(here, "run/feature"), filepath.Join(t.TempDir(), "feature"), true)
	writeTree(t, there, map[string]string{"run/feature/p.txt": "p"})
	if _, err := syncPaths(t, cfg, nil, "run/feature"); err != nil {
		t.Fatal(err)
	}
	wantTree(t, "the peer", readTree(t, there), map[string]string{
		"peer-only.txt":     "peer\n",
		"run/feature/w.txt": "w",
		"run/feature/p.txt": "p",
	})
	if got := readTree(t, here)["run/feature/p.txt"]; got != "p" {
		t.Errorf("run/feature/p.txt here = %q", got)
	}
}

// Some folders the regular sync leaves out whole, so it never reads below them:
// a submodule, and the worktree folder. Named, or with a folder inside named,
// they are copied by the lists alone, and a worktree in them stays out.
func TestPeerSyncPathsLeavesWorktreesOutOfAFolderLeftOutWhole(t *testing.T) {
	for _, tc := range []struct {
		name, named, worktree string
		files                 map[string]string
		pushed                []string
	}{
		{"a folder in a submodule", "sub/build", "sub/build/wt", map[string]string{
			".gitmodules": "[submodule \"sub\"]\n\tpath = sub\n\turl = ./sub\n", "sub/build/a.txt": "a", "sub/build/wt/w.txt": "w",
		}, []string{"sub/build/a.txt"}},
		// Naming the worktree folder copies no worktree: each is named itself.
		{"the worktree folder", ".worktrees", ".worktrees/topic", map[string]string{
			".worktrees/notes.txt": "n", ".worktrees/topic/w.txt": "w",
		}, []string{".worktrees/notes.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, "")
			writeTree(t, here, tc.files)
			makeFakeGitdir(t, filepath.Join(here, tc.worktree), filepath.Join(t.TempDir(), "gitdir"), true)
			res, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PushOnly = true }, tc.named)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(res.Pushed, tc.pushed) {
				t.Errorf("pushed %q, want %q", res.Pushed, tc.pushed)
			}
			if _, err := os.Lstat(filepath.Join(there, tc.worktree)); err == nil {
				t.Errorf("the worktree %s reached the peer", tc.worktree)
			}
		})
	}
}

// The other Mac reports its worktrees in its status. One inside a named folder
// stays out in both directions, like one that this Mac has.
func TestPeerSyncPathsLeavesReportedWorktreesOut(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/run/\n")
	installFakePeerSSH(t, fmt.Sprintf(
		`{"schemaVersion":%d,"kind":"peer","dotVersion":"9.9.9 (fake)","worktrees":["run/theirs"],"profile":{"configured":true,"owner":%q,"workspacePath":%q,"target":{"path":%q}}}`,
		PeerStatusSchemaVersion, cfg.Owner, there, here))
	writeTree(t, here, map[string]string{"run/a.txt": "a", "run/theirs/h.txt": "h"})
	writeTree(t, there, map[string]string{"run/b.txt": "b", "run/theirs/p.txt": "p"})
	res, err := syncPaths(t, cfg, nil, "run")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Pulled, []string{"run/b.txt"}) || !slices.Equal(res.Pushed, []string{"run/a.txt"}) {
		t.Errorf("pulled %q, pushed %q; want only run/b.txt and run/a.txt", res.Pulled, res.Pushed)
	}
	for _, path := range []string{filepath.Join(here, "run/theirs/p.txt"), filepath.Join(there, "run/theirs/h.txt")} {
		if _, err := os.Lstat(path); err == nil {
			t.Errorf("the copy wrote %s into the reported worktree", path)
		}
	}
}

// The scan for worktrees reads exactly the folders that the copy carries, rule
// layer by rule layer, and rsync itself says which those are. A folder that the
// copy leaves out is not read: it may be closed, and may hold a worktree that
// no rule can name. A folder that the copy carries is read: the worktree in it
// stays out.
func TestPeerSyncPathsScansTheFoldersTheCopyCarries(t *testing.T) {
	for _, tc := range []struct {
		name, ignore, allow, named, dir string
		reported                        string // a worktree in the status of the other Mac
		gitmodules                      string
		carried                         bool
	}{
		{name: "a plain folder", ignore: "/run/\n", named: "run", dir: "plain", carried: true},
		{name: "the Git folder in capitals", ignore: "/run/\n", named: "run", dir: ".GIT"},
		{name: "a worktree folder in capitals", ignore: "/run/\n", named: "run", dir: ".Worktrees"},
		{name: "a worktree folder of two names in capitals", ignore: "/run/\n", named: "run", dir: ".CLAUDE/Worktrees"},
		{name: "a name that only starts like a fixed one", ignore: "/run/\n", named: "run", dir: ".github", carried: true},
		{name: "the Drive intake in capitals", ignore: "/inbox/\n", named: "inbox", dir: "GDrive"},
		{name: "a Drive placeholder in capitals", ignore: "/run/\n", named: "run", dir: "sheet.GSHEET"},
		{name: "a volatile folder", ignore: "/run/\n", named: "run", dir: ".cache"},
		{name: "a folder of exclude.txt", ignore: "/run/\n", named: "run", dir: "node_modules"},
		{name: "a submodule", ignore: "/run/\n", named: "run", dir: "sub", gitmodules: "run/sub"},
		{name: "a reported worktree", ignore: "/run/\n", named: "run", dir: "theirs", reported: "run/theirs"},
		{name: "a folder beside a reported worktree", ignore: "/run/\n", named: "run", dir: "theirs-too", reported: "run/theirs", carried: true},
		{name: "the named folder is a reported worktree", ignore: "/run/\n", named: "run", dir: "sub", reported: "run", carried: true},
		{name: "a reported worktree around the named folder", ignore: "/run/\n", named: "run/deep", dir: "sub", reported: "run", carried: true},
		{name: "a secret name in capitals", ignore: "/run/\n", named: "run", dir: ".ENV"},
		{name: "a secret name with an ending in capitals", ignore: "/run/\n", named: "run", dir: ".Env.d"},
		{name: "a secret name that allow.txt opens", ignore: "/run/\n", allow: ".ENV/", named: "run", dir: ".ENV", carried: true},
		{name: "a secret name that allow.txt opens in another case", ignore: "/run/\n", allow: ".env/", named: "run", dir: ".ENV"},
		{name: "a folder in a named worktree", named: ".worktrees/topic", dir: "sub", carried: true},
		{name: "a worktree folder in a named worktree", named: ".worktrees/topic", dir: ".Worktrees"},
		{name: "a worktree folder that ends in the named folder", named: ".worktrees/topic/.claude", dir: "worktrees"},
		{name: "a folder below a volatile name", named: ".cache/x", dir: "sub", carried: true},
		{name: "a volatile folder below a volatile name", named: "scratchpad/temp/x", dir: ".cache"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var allow []string
			if tc.allow != "" {
				allow = []string{tc.allow}
			}
			cfg, here, there := peerPathsSandbox(t, tc.ignore, allow...)
			if tc.reported != "" {
				installFakePeerSSH(t, fmt.Sprintf(
					`{"schemaVersion":%d,"kind":"peer","dotVersion":"9.9.9 (fake)","worktrees":[%q],"profile":{"configured":true,"owner":%q,"workspacePath":%q,"target":{"path":%q}}}`,
					PeerStatusSchemaVersion, tc.reported, cfg.Owner, there, here))
			}
			dir := tc.named + "/" + tc.dir
			files := map[string]string{tc.named + "/a.txt": "a", dir + "/f.txt": "f", dir + "/wt/w.txt": "w"}
			if tc.gitmodules != "" {
				files[".gitmodules"] = fmt.Sprintf("[submodule \"sub\"]\n\tpath = %s\n\turl = ./sub\n", tc.gitmodules)
			}
			writeTree(t, here, files)
			gitdirs := t.TempDir()
			makeFakeGitdir(t, filepath.Join(here, dir, "wt"), filepath.Join(gitdirs, "wt"), true)
			want := []string{tc.named + "/a.txt"}
			if tc.carried {
				want = append(want, dir+"/f.txt")
				slices.Sort(want)
			} else {
				// A scan that enters the folder stops at this name, or at the door.
				makeFakeGitdir(t, filepath.Join(here, dir, "odd\nname"), filepath.Join(gitdirs, "odd"), true)
				if os.Geteuid() != 0 {
					locked := filepath.Join(here, dir)
					if err := os.Chmod(locked, 0); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
				}
			}
			for _, dry := range []bool{true, false} {
				res, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PushOnly = true; o.DryRun = dry }, tc.named)
				if err != nil {
					t.Fatalf("dry run %v: %v", dry, err)
				}
				// A folder that is left empty is listed too, with a slash.
				got := slices.DeleteFunc(slices.Clone(res.Pushed), func(rel string) bool { return strings.HasSuffix(rel, "/") })
				if !slices.Equal(got, want) {
					t.Errorf("dry run %v: pushed %q, want %q", dry, got, want)
				}
			}
		})
	}
}

// rsync drops a rule of 1024 bytes or more and still exits 0. A worktree whose
// rule gets that long would travel as plain files, so the run stops instead.
func TestPeerSyncPathsRefusesAWorktreeWhoseRuleRsyncDrops(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/run/\n")
	// A bracket takes two bytes in a rule and one in the path.
	deep := "run/" + strings.Repeat("[", 255) + "/" + strings.Repeat("[", 255)
	writeTree(t, here, map[string]string{"run/a.txt": "a", deep + "/w.txt": "w"})
	makeFakeGitdir(t, filepath.Join(here, deep), filepath.Join(t.TempDir(), "gitdir"), true)
	for _, dry := range []bool{true, false} {
		_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PushOnly = true; o.DryRun = dry }, "run")
		if err == nil || !strings.Contains(err.Error(), "rsync ignores a rule") {
			t.Errorf("dry run %v: %v, want a refusal that names the rule length", dry, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(there, "run")); err == nil {
		t.Error("the refused run copied a file")
	}
}

// tellsCaseApart reports whether dir keeps two names that differ in letter case
// only as two files.
func tellsCaseApart(t *testing.T, dir string) bool {
	t.Helper()
	probe := filepath.Join(dir, "case-probe")
	if err := os.WriteFile(probe, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := os.Lstat(filepath.Join(dir, "CASE-PROBE"))
	if err := os.Remove(probe); err != nil {
		t.Fatal(err)
	}
	return err != nil
}

// caseTellingFolder makes dir a folder that tells letter case apart. Where the
// disk of the test does not, it mounts a small volume of its own there.
func caseTellingFolder(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if tellsCaseApart(t, dir) {
		return
	}
	mountVolume(t, dir, "Case-sensitive APFS")
	if !tellsCaseApart(t, dir) {
		t.Fatalf("the volume at %s ignores letter case", dir)
	}
}

// mountVolume mounts a small empty volume with the named file system at dir,
// and skips the test where that cannot be done.
func mountVolume(t *testing.T, dir, fileSystem string) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("only macOS can mount a volume of its own here")
	}
	image := filepath.Join(t.TempDir(), "volume.dmg")
	run := func(name string, args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		res, err := peerScheduleRunner(false).Run(ctx, name, args...)
		if err != nil {
			return "", err
		}
		return res.Stdout, nil
	}
	if _, err := run("hdiutil", "create", "-quiet", "-size", "4m", "-fs", fileSystem, "-volname", "case", image); err != nil {
		t.Skipf("no %s volume: %v", fileSystem, err)
	}
	detach := []string{"hdiutil", "detach", "-quiet", dir}
	if _, err := run("hdiutil", "attach", "-quiet", "-nobrowse", "-mountpoint", dir, image); err != nil {
		// hdiutil does not mount inside a volume that it mounted itself, and
		// mount does: attach the image without a mount, then mount its volume.
		out, err := run("hdiutil", "attach", "-nomount", image)
		devices := strings.Fields(out)
		if err != nil || len(devices) < 2 {
			t.Skipf("no %s volume: %v", fileSystem, err)
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		volume := strings.Fields(lines[len(lines)-1])[0]
		detach = []string{"hdiutil", "detach", "-quiet", devices[0]}
		if _, err := run("mount", "-t", "apfs", "-o", "nobrowse", volume, dir); err != nil {
			_, _ = run(detach[0], detach[1:]...)
			t.Skipf("no %s volume: %v", fileSystem, err)
		}
	}
	// Registered after the temporary folder, so it runs before that is removed.
	// Detaching unmounts the volume too.
	t.Cleanup(func() {
		if _, err := run(detach[0], detach[1:]...); err != nil {
			if _, err := run(detach[0], append(detach[1:], "-force")...); err != nil {
				t.Errorf("the test volume at %s stays attached: %v", dir, err)
			}
		}
	})
}

// Two names that a disk without letter case keeps as one are two files on the
// sender and one file on such a receiver. rsync then writes the first and takes
// the second for a copy of it, so the run must stop before the first transfer.
// Such a disk folds whole words: ß is ss to it, which no letter-by-letter
// comparison finds.
func TestPeerSyncPathsRefusesNamesTheReceiverKeepsAsOne(t *testing.T) {
	rsync := requirePeerRsync(t)
	for _, tc := range []struct {
		name, a, b string
		pull       bool
	}{
		{"push", "Result.csv", "result.csv", false},
		{"pull", "Result.csv", "result.csv", true},
		{"push a sharp s", "Maß.csv", "MASS.csv", false},
		{"pull a sharp s", "Maß.csv", "MASS.csv", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, "/run/\n")
			sender, receiver := here, there
			oneWay := func(o *PeerSyncOptions) { o.PushOnly = true }
			if tc.pull {
				sender, receiver = there, here
				oneWay = func(o *PeerSyncOptions) { o.PullOnly = true }
			}
			if tellsCaseApart(t, receiver) {
				t.Skip("the receiver tells letter case apart")
			}
			caseTellingFolder(t, filepath.Join(sender, "run"))
			both := map[string]string{"run/" + tc.a: "upper", "run/" + tc.b: "lower"}
			writeTree(t, sender, both)
			for rel, body := range both {
				if got, err := os.ReadFile(filepath.Join(sender, rel)); err != nil || string(got) != body {
					t.Fatalf("the sender holds %q in %s: %v", got, rel, err)
				}
			}

			// What rsync makes of the two names on this receiver, without dot.
			plain := filepath.Join(t.TempDir(), "plain")
			if err := os.Mkdir(plain, 0o755); err != nil {
				t.Fatal(err)
			}
			if _, err := peerScheduleRunner(false).Run(context.Background(), rsync, "-a",
				filepath.Join(sender, "run", tc.a), filepath.Join(sender, "run", tc.b), plain+"/"); err != nil {
				t.Fatal(err)
			}
			if entries, err := os.ReadDir(plain); err != nil || len(entries) != 1 {
				t.Fatalf("rsync kept %d files for the two names (%v), so this receiver does not show the loss", len(entries), err)
			}

			for _, dry := range []bool{true, false} {
				_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { oneWay(o); o.DryRun = dry }, "run/"+tc.a, "run/"+tc.b)
				if err == nil || !strings.Contains(err.Error(), "letter case") {
					t.Errorf("dry run %v: %v, want a refusal that names the letter case", dry, err)
				}
				if entries, err := os.ReadDir(filepath.Join(receiver, "run")); err == nil && len(entries) > 0 {
					t.Fatalf("dry run %v: the receiver got %v", dry, entries)
				}
			}
			wantTree(t, "the sender", readTree(t, filepath.Join(sender, "run")), map[string]string{tc.a: "upper", tc.b: "lower"})
		})
	}
}

// Two named files in folders that the receiver keeps as one do not replace each
// other: the folders meet. The refusal names those two folders, and the fix is
// to rename one of them.
func TestPeerSyncPathsNamesTheFoldersTheReceiverKeepsAsOne(t *testing.T) {
	requirePeerRsync(t)
	cfg, here, there := peerPathsSandbox(t, "/top/\n")
	if tellsCaseApart(t, there) {
		t.Skip("the receiver tells letter case apart")
	}
	caseTellingFolder(t, filepath.Join(here, "top"))
	writeTree(t, here, map[string]string{"top/Run/a.txt": "a", "top/run/b.txt": "b"})
	for _, dry := range []bool{true, false} {
		_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PushOnly = true; o.DryRun = dry }, "top/Run/a.txt", "top/run/b.txt")
		if err == nil {
			t.Fatalf("dry run %v: the two folders went through", dry)
		}
		for _, want := range []string{`"top/Run" and "top/run" are one name`, `rename "top/Run" or "top/run"`} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("dry run %v: %v, want %s", dry, err, want)
			}
		}
		if strings.Contains(err.Error(), "take the place of the other") {
			t.Errorf("dry run %v: %v says that one file replaces the other, and both would arrive", dry, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(there, "top")); err == nil {
		t.Error("the refused run copied a file")
	}
}

// Where both Macs tell letter case apart, the names are files of their own, and
// all arrive. Every pair of them lies in one folder, which is asked once.
func TestPeerSyncPathsCopiesNamesThatDifferInCase(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/run/\n")
	caseTellingFolder(t, filepath.Join(here, "run"))
	caseTellingFolder(t, filepath.Join(there, "run"))
	files := map[string]string{"run/Result.csv": "upper", "run/result.csv": "lower", "run/RESULT.csv": "all"}
	writeTree(t, here, files)
	writeTree(t, there, map[string]string{"run/other.txt": "o"})
	probes := countPeerCaseProbes(t)
	if _, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PushOnly = true }, slices.Sorted(maps.Keys(files))...); err != nil {
		t.Fatal(err)
	}
	got := readTree(t, filepath.Join(there, "run"))
	if got["Result.csv"] != "upper" || got["result.csv"] != "lower" || got["RESULT.csv"] != "all" {
		t.Errorf("the peer got %v", got)
	}
	if n := probes(); n != 1 {
		t.Errorf("the peer was asked %d times how the one folder treats letter case, want once", n)
	}
}

// countPeerCaseProbes puts a counter ahead of the ssh of the sandbox, and
// returns the number of letter-case looks that went to the peer.
func countPeerCaseProbes(t *testing.T) func() int {
	t.Helper()
	next, err := osexec.LookPath("ssh")
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "probes")
	bin := t.TempDir()
	writeStub(t, filepath.Join(bin, "ssh"), "#!/bin/sh\ncase \"$*\" in *@@case*) echo probe >>"+shellQuote(log)+" ;; esac\nexec "+shellQuote(next)+" \"$@\"\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() int {
		body, err := os.ReadFile(log)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		return strings.Count(string(body), "probe\n")
	}
}

// foldKey says which names a disk without letter case keeps as one, so it is
// held against such a disk: whole words fold there (ß is ss, a ligature is its
// letters), in any Unicode form, and the dotted and dotless i stay apart.
func TestFoldKeyAgreesWithADiskThatIgnoresCase(t *testing.T) {
	if tellsCaseApart(t, t.TempDir()) {
		t.Skip("this disk tells letter case apart")
	}
	names := []string{
		"a", "A", "b", "k", "K", string(unicode.SimpleFold('k')), "s", "S", "ſ", "ss", "SS", "ß", "ẞ", "σ", "ς", "Σ",
		"i", "I", "İ", "ı", "ǆ", "ǅ", "Ǆ", "é", "É", norm.NFD.String("é"), norm.NFD.String("É"), "e",
		"한글", norm.NFD.String("한글"), "ﬁ", "fi", "FI", "ﬃ", "ffi", "ŉ", "ʼn", "Result.csv", "result.CSV", "result.csv ",
	}
	for _, a := range names {
		dir := t.TempDir()
		writeTree(t, dir, map[string]string{a: ""})
		for _, b := range names {
			_, err := os.Lstat(filepath.Join(dir, b))
			if got, want := foldKey(a) == foldKey(b), err == nil; got != want {
				t.Errorf("foldKey groups %q with %q: %v, and the disk opens the one as the other: %v", a, b, got, want)
			}
		}
	}
}

func TestPeerPathTwin(t *testing.T) {
	for _, tc := range []struct {
		a, b, folder   string
		formOnly, twin bool
	}{
		{"run/Result.csv", "run/result.csv", "run", false, true},
		{"Run/a.txt", "run/b.txt", "", false, true},
		{"run/x/A", "run/x/a", "run/x", false, true},
		{"run/" + norm.NFC.String("é"), "run/" + norm.NFD.String("é"), "run", true, true},
		{"run/assert.sh", "run/aßert.sh", "run", false, true},
		{"run/Maß.csv", "run/MASS.csv", "run", false, true},
		{"run/ﬁle", "run/FILE", "run", false, true},
		{"run/i", "run/ı", "", false, false},
		{"run/a.txt", "run/b.txt", "", false, false},
		{"run/a", "other/A", "", false, false},
		{"run", "run/a", "", false, false},
	} {
		folder, formOnly, twin := peerPathTwin(tc.a, tc.b)
		if twin != tc.twin || twin && (folder != tc.folder || formOnly != tc.formOnly) {
			t.Errorf("peerPathTwin(%q, %q) = %q, %v, %v; want %q, %v, %v", tc.a, tc.b, folder, formOnly, twin, tc.folder, tc.formOnly, tc.twin)
		}
	}
}

// The refusal names the two names that meet, which are folders where the named
// paths part above their last name.
func TestNameBelow(t *testing.T) {
	for _, tc := range []struct{ rel, folder, want string }{
		{"run", "", "run"},
		{"Run/a.txt", "", "Run"},
		{"run/x/A", "run/x", "run/x/A"},
		{"top/Run/deep/a.txt", "top", "top/Run"},
	} {
		if got := nameBelow(tc.rel, tc.folder); got != tc.want {
			t.Errorf("nameBelow(%q, %q) = %q, want %q", tc.rel, tc.folder, got, tc.want)
		}
	}
}

// The folder that the look falls back on decides for one that is not there yet.
func TestFoldsLetterCaseAsksTheFolderAbove(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{"Name.txt": "x"})
	want := !tellsCaseApart(t, dir)
	for _, at := range []string{dir, filepath.Join(dir, "not/there/yet")} {
		if got := foldsLetterCase(at); got != want {
			t.Errorf("foldsLetterCase(%s) = %v, want %v", at, got, want)
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Errorf("the look changed the folder: %v, %v", entries, err)
	}
}

// A volume mounted in the folder that is asked has its own rule for letter
// case, and an empty one shows none. The look does not take the answer of the
// volume around it: what it cannot see counts as one name. A new volume gets its
// first folder a moment after it is mounted, and from then on it answers itself.
func TestLetterCaseLookStopsAtTheVolume(t *testing.T) {
	cfg, _, there := peerPathsSandbox(t, "")
	outer := filepath.Join(there, "outer")
	caseTellingFolder(t, outer)
	writeTree(t, outer, map[string]string{"Name.txt": "x"})
	inner := filepath.Join(outer, "inner")
	if err := os.Mkdir(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	mountVolume(t, inner, "APFS")
	if !foldsLetterCase(inner) {
		t.Error("the look on this Mac took the volume around the mount point for the mounted one")
	}
	folds, err := peerFoldsLetterCase(context.Background(), peerScheduleRunner(false), cfg, "outer/inner")
	if err != nil {
		t.Fatal(err)
	}
	if !folds {
		t.Error("the look on the peer took the volume around the mount point for the mounted one")
	}
	if tellsCaseApart(t, inner) {
		t.Fatal("the mounted volume tells letter case apart, so the test shows nothing")
	}
}

// A name may hold a line break, and the look on the peer reads it as one name.
func TestPeerCaseLookReadsANameWithALineBreak(t *testing.T) {
	cfg, _, there := peerPathsSandbox(t, "")
	dir := filepath.Join(there, "docs")
	writeTree(t, dir, map[string]string{"guides": "", "GUIDES\nsuffix": ""})
	folds, err := peerFoldsLetterCase(context.Background(), peerScheduleRunner(false), cfg, "docs")
	if err != nil {
		t.Fatal(err)
	}
	if want := !tellsCaseApart(t, dir); folds != want {
		t.Errorf("the peer says that the disk ignores letter case: %v, want %v", folds, want)
	}
}

// The regular rules name .git and .env in lower case, and a volume that ignores case
// opens it under any spelling.
func TestPeerSyncPathsDropsFixedNamesInAnyCase(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/run/\n/inbox/\n")
	writeTree(t, here, map[string]string{
		"run/a": "a", "run/.GIT/config": "g", "run/deep/.Git": "gitdir: x", "run/.Worktrees/w/f": "w", "run/.CLAUDE/worktrees/w/f": "w",
		"run/.github/f": "f", "run/.ENV": "s", "run/.Env.local": "s", "run/.env.example": "e", "inbox/b": "b", "inbox/GDrive/f": "d",
	})
	writeTree(t, there, map[string]string{"run/peer/.GIT/config": "g"})
	if _, err := syncPaths(t, cfg, nil, "run", "inbox"); err != nil {
		t.Fatal(err)
	}
	wantTree(t, "the peer", readTree(t, there), map[string]string{
		"peer-only.txt": "peer\n", "run/peer/.GIT/config": "g", "run/a": "a", "run/.github/f": "f", "run/.env.example": "e", "inbox/b": "b",
		"run/deep/": "empty", "run/.CLAUDE/": "empty",
	})
	if got, ok := readTree(t, here)["run/peer/.GIT/config"]; ok {
		t.Errorf("the Git folder of the peer arrived: %q", got)
	}
}

// An anchored allow entry opens the folders above its file, and rsync then
// carries the rest of the folder too: a rule for the folder itself no longer
// holds it back.
func TestPeerSyncPathsRefusesAFolderThatAllowOpens(t *testing.T) {
	cfg, here, _ := peerPathsSandbox(t, "/run/\n", "/run/keep/.env")
	writeTree(t, here, map[string]string{"run/a": "a", "run/keep/.env": "allowed"})
	if _, err := syncPaths(t, cfg, nil, "run"); err == nil || !strings.Contains(err.Error(), "part of the regular sync") {
		t.Fatalf("err = %v", err)
	}
}

func TestPeerSyncPathsRefusals(t *testing.T) {
	setup := func(t *testing.T) (*Config, string, string) {
		cfg, here, there := peerPathsSandbox(t, "/x/\n/shared/\n/inbox/gdrive/\n")
		cfg.SharedExcludes = []string{"shared/team"}
		writeTree(t, here, map[string]string{
			"plain/a": "a", "x/run/a": "a", "x/run/.env": "s", "x/file": "f", "x/half": "f",
			"x/run/.git/config": "g", ".dotfiles/peer/z": "z", ".sync-conflicts/z": "z",
			"inbox/gdrive/a": "a", "x/doc.gdoc": "d", "shared/team/a": "a", ".maru/secrets/t": "t",
		})
		writeTree(t, there, map[string]string{"x/half/a": "a", "x/real/a": "a", "x/peer-secret/.env": "s"})
		for link, target := range map[string]string{filepath.Join(here, "x/link"): "run", filepath.Join(there, "x/there-link"): "real"} {
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
		}
		return cfg, here, there
	}
	for _, tc := range []struct {
		name  string
		paths []string
		edit  func(*PeerSyncOptions)
		want  []string
	}{
		{"root", []string{"."}, nil, []string{"not a path below the workspace root", "name a file or folder inside"}},
		{"outside", []string{"../peer"}, nil, []string{"not a path below the workspace root"}},
		{"absolute outside", []string{"/etc"}, nil, []string{"not a path below the workspace root"}},
		{"regular folder", []string{"plain"}, nil, []string{"part of the regular sync", "run dot peer sync without a path"}},
		{"regular file", []string{"plain/a"}, nil, []string{"part of the regular sync", "run dot peer sync without a path"}},
		{"git", []string{"x/run/.git"}, nil, []string{"Git data", "use git push"}},
		{"inside git", []string{"x/run/.git/config"}, nil, []string{"Git data"}},
		{"git of the peer in capitals", []string{"x/peer/.GIT"}, nil, []string{"Git data"}},
		{"dot of the peer in capitals", []string{".Dotfiles/peer/only"}, nil, []string{"belongs to dot"}},
		{"intake of the peer in capitals", []string{"inbox/GDrive/only"}, nil, []string{"Drive intake"}},
		{"store", []string{".dotfiles/peer"}, nil, []string{"belongs to dot"}},
		{"conflicts", []string{".sync-conflicts"}, nil, []string{"belongs to dot"}},
		{"drive intake", []string{"inbox/gdrive/a"}, nil, []string{"Drive intake folder"}},
		{"placeholder", []string{"x/doc.gdoc"}, nil, []string{"Drive placeholder", "export it"}},
		{"shared", []string{"shared/team"}, nil, []string{"shared folder"}},
		{"secret file", []string{"x/run/.env"}, nil, []string{"held back as a secret", "allow.txt"}},
		{"secret on the peer only", []string{"x/peer-secret/.env"}, nil, []string{"held back as a secret"}},
		{"secret in capitals", []string{"x/peer-secret/.ENV"}, nil, []string{"held back as a secret"}},
		{"below a secret folder", []string{".maru/secrets/t"}, nil, []string{"held back as a secret"}},
		{"symlink here", []string{"x/link"}, nil, []string{"symlink", "on this Mac", "name the real path"}},
		{"behind a symlink here", []string{"x/link/a"}, nil, []string{"symlink", "on this Mac"}},
		{"behind a symlink there", []string{"x/there-link/a"}, nil, []string{"symlink", "on the other Mac"}},
		{"type mismatch", []string{"x/half"}, nil, []string{"is a file on this Mac and a folder on the other Mac"}},
		{"file in the way", []string{"x/file/a"}, nil, []string{"a folder above", "on this Mac"}},
		{"missing", []string{"x/none"}, nil, []string{"exists on neither Mac"}},
		{"nothing to pull", []string{"x/run"}, func(o *PeerSyncOptions) { o.PullOnly = true }, []string{"nothing to pull", "without --pull-only"}},
		{"nothing to push", []string{"x/real"}, func(o *PeerSyncOptions) { o.PushOnly = true }, []string{"nothing to push", "without --push-only"}},
		{"overlap", []string{"x", "x/run"}, nil, []string{"overlap", "separate runs"}},
		{"line separator", []string{"x/a\nb"}, nil, []string{"line separator", "rename it"}},
		{"one bad path stops all", []string{"x/run", "plain"}, nil, []string{"part of the regular sync"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, here, there := setup(t)
			hereBefore, thereBefore := readTree(t, here), readTree(t, there)
			_, err := syncPaths(t, cfg, tc.edit, tc.paths...)
			if err == nil {
				t.Fatal("not refused")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not say %q", err, want)
				}
			}
			wantTree(t, "this Mac", readTree(t, here), hereBefore)
			wantTree(t, "the peer", readTree(t, there), thereBefore)
		})
	}
}

// A volume that ignores case opens .git under .GIT. The rules compare bytes, so
// the name must be read as the disk spells it.
func TestPeerSyncPathsUsesTheSpellingOfTheDisk(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/x/\n")
	writeTree(t, here, map[string]string{"x/Run/a": "a", "x/Run/.git/config": "g"})
	if _, err := os.Lstat(filepath.Join(here, "X")); err != nil {
		t.Skip("this volume tells letter case apart")
	}
	if _, err := syncPaths(t, cfg, nil, "x/run/.GIT"); err == nil || !strings.Contains(err.Error(), "Git data") {
		t.Errorf("x/run/.GIT: %v", err)
	}
	if _, err := syncPaths(t, cfg, nil, "X/run"); err != nil {
		t.Fatal(err)
	}
	if _, ok := readTree(t, there)["x/Run/a"]; !ok {
		t.Errorf("the peer got %v", readTree(t, there))
	}
	writeTree(t, there, map[string]string{"x/Only/a": "a"})
	if _, err := syncPaths(t, cfg, nil, "x/only"); err == nil || !strings.Contains(err.Error(), "spelled another way") {
		t.Errorf("x/only: %v", err)
	}
}

// A symlinked .sync-conflicts would carry the replaced copies elsewhere.
func TestPeerSyncPathsRefusesAnUnsafeBackupFolder(t *testing.T) {
	for _, side := range []string{"here", "there"} {
		t.Run(side, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, "/run/\n")
			writeTree(t, here, map[string]string{"run/a": "new"})
			writeTree(t, there, map[string]string{"run/b": "new"})
			root := here
			if side == "there" {
				root = there
			}
			if err := os.Symlink(t.TempDir(), filepath.Join(root, ".sync-conflicts")); err != nil {
				t.Fatal(err)
			}
			if _, err := syncPaths(t, cfg, nil, "run"); err == nil || !strings.Contains(err.Error(), "with a folder") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

// A run that stops halfway names the files it copied.
func TestPeerSyncPathsKeepsTheListOfAPartialTransfer(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	cfg, here, there := peerPathsSandbox(t, "/run/\n")
	writeTree(t, there, map[string]string{"run/a": "a", "run/b": "b"})
	if err := os.Chmod(filepath.Join(there, "run/b"), 0); err != nil {
		t.Fatal(err)
	}
	res, err := syncPaths(t, cfg, nil, "run")
	if err == nil || res == nil || !slices.Contains(res.Pulled, "run/a") {
		t.Fatalf("result = %+v, err = %v", res, err)
	}
	if got := readTree(t, here)["run/a"]; got != "a" {
		t.Errorf("run/a = %q", got)
	}
}

func TestPeerSyncPathsStopsBeforeItCopies(t *testing.T) {
	setup := func(t *testing.T) (*Config, string) {
		cfg, here, there := peerPathsSandbox(t, "/run/\n")
		writeTree(t, here, map[string]string{"run/a": "a"})
		return cfg, there
	}
	t.Run("the peer holds the higher epoch", func(t *testing.T) {
		cfg, there := setup(t)
		installFakePeerSSH(t, `{"schemaVersion":1,"kind":"peer","dotVersion":"9.9.9 (fake)","ownerEpoch":7,"profile":{"configured":true,"owner":"other-mac","workspacePath":"`+there+`","target":{"path":"`+strings.TrimRight(cfg.LocalPath, "/")+`"}}}`)
		_, err := syncPaths(t, cfg, nil, "run")
		if err == nil || !strings.Contains(err.Error(), "higher owner epoch (7 > 0)") || !strings.Contains(err.Error(), "without a path") {
			t.Fatalf("err = %v", err)
		}
		if _, ok := readTree(t, there)["run/a"]; ok {
			t.Error("copied")
		}
	})
	t.Run("unreachable", func(t *testing.T) {
		cfg, _ := setup(t)
		bin := t.TempDir()
		writeStub(t, filepath.Join(bin, "ssh"), "#!/bin/sh\nexit 255\n")
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		if _, err := syncPaths(t, cfg, nil, "run"); err == nil || !strings.Contains(err.Error(), "cannot be reached") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("another run holds the lock", func(t *testing.T) {
		cfg, _ := setup(t)
		release, err := AcquireLockForRun(cfg.LockDir, false)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		const next = "wait for it to finish, then retry"
		// dot sync takes the same lock, so the text may not blame a peer sync.
		const both = "dot sync and dot peer sync share one lock"
		if _, err := syncPaths(t, cfg, nil, "run"); err == nil || !strings.Contains(err.Error(), "already running") || !strings.Contains(err.Error(), both) || !strings.Contains(err.Error(), next) {
			t.Errorf("named path: err = %v", err)
		}
		if _, err := PeerSync(context.Background(), PeerSyncOptions{Config: cfg, Runner: peerScheduleRunner(false), Probe: peerScheduleRunner(false)}); err == nil || !strings.Contains(err.Error(), "already running") || !strings.Contains(err.Error(), both) || !strings.Contains(err.Error(), next) {
			t.Errorf("regular sync: err = %v", err)
		}
	})
	t.Run("the lock cannot be made", func(t *testing.T) {
		cfg, _ := setup(t)
		blocked := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(blocked, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		cfg.LockDir = filepath.Join(blocked, "lock")
		if _, err := syncPaths(t, cfg, nil, "run"); err == nil || strings.Contains(err.Error(), "already running") || strings.Contains(err.Error(), "wait") ||
			!errors.Is(err, syscall.ENOTDIR) || !strings.Contains(err.Error(), "check that "+blocked+" is a folder you can write to, then retry") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("a filter list is gone", func(t *testing.T) {
		cfg, _ := setup(t)
		if err := os.Remove(cfg.ExcludesFile); err != nil {
			t.Fatal(err)
		}
		if _, err := syncPaths(t, cfg, nil, "run"); err == nil || !strings.Contains(err.Error(), "is missing; restore it") {
			t.Fatalf("err = %v", err)
		}
	})
}

// A rule on some of the names in the folder still applies, and does not make
// the folder one that the regular sync leaves out.
func TestPeerSyncPathsKeepsARuleOnPartOfTheNames(t *testing.T) {
	files := map[string]string{"run/0": "a", "run/zz": "b", "run/한글": "c"}
	for rule, held := range map[string]string{
		"0*": "run/0", "[0a]*": "run/0", "/run/0**": "run/0", "?": "run/0",
		"[!z]?*": "run/한글", "/run/[ -~]*": "run/0", "/run/??*": "run/zz", "/run/[ -~]**": "run/0",
	} {
		t.Run(rule, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, "/run/\n"+rule+"\n")
			writeTree(t, here, files)
			if _, err := syncPaths(t, cfg, nil, "run"); err != nil {
				t.Fatal(err)
			}
			got, copied := readTree(t, there), 0
			for name := range files {
				if _, ok := got[name]; ok {
					copied++
				}
			}
			if _, ok := got[held]; ok || copied == 0 {
				t.Errorf("the other Mac has %v", got)
			}
		})
	}
	for _, rule := range []string{"0*", "/run/[ -~]*", "/run/??*", "/run/x/*", `/run/\*`} {
		t.Run("regular sync "+rule, func(t *testing.T) {
			cfg, here, _ := peerPathsSandbox(t, rule+"\n")
			writeTree(t, here, files)
			if _, err := syncPaths(t, cfg, nil, "run"); err == nil || !strings.Contains(err.Error(), "part of the regular sync") {
				t.Errorf("err = %v", err)
			}
		})
	}
	// rsync enters the folder under these rules, and an allow rule can then
	// carry a file in it. A second rule for the folder helps only when no allow
	// rule reaches into it. The rule itself stays, since it can cover a folder of
	// the same name elsewhere.
	const advice = "keep it and add /folder/ to ignore.txt"
	for _, tc := range []struct {
		rule    string
		allow   []string
		advised bool
	}{
		{"/run/*", nil, true},
		{"/run/**", nil, true},
		{"/run/?*", nil, true},
		{"run/*", nil, true},
		{"**/run/**", nil, true},
		{"/run/*", []string{"/other/zz", "/runs/zz", "/ru/zz"}, true},
		{"/run/*", []string{"/other/zz", "/run/zz"}, false},
		{"/run/**", []string{"/run/deep/zz"}, false},
		{"/run/*", []string{"/r*/zz"}, false},
		{"/run/*", []string{"/**/zz"}, false},
		{"/run/*", []string{"run/zz"}, false},
		{"/run/*", []string{"zz"}, false},
		{"/run/*", []string{"/run/"}, false},
		{"/run/*", []string{"/[!/]un/zz"}, false},
		{"/run/*", []string{`/r\un/zz`}, false},
		{"/run/*", []string{"/other/[a]"}, true},
		{"run/*", []string{"/other/run/zz"}, true},
	} {
		t.Run(fmt.Sprintf("contents only %s allow %s", tc.rule, tc.allow), func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, tc.rule+"\n", tc.allow...)
			writeTree(t, here, files)
			before := readTree(t, there)
			_, err := syncPaths(t, cfg, nil, "run")
			if err == nil || !strings.Contains(err.Error(), "part of the regular sync") {
				t.Fatalf("err = %v", err)
			}
			if got := strings.Contains(err.Error(), advice); got != tc.advised {
				t.Errorf("advice given = %v: %v", got, err)
			}
			if tc.advised && !strings.Contains(err.Error(), "dot peer diff --list") {
				t.Errorf("no check after the change: %v", err)
			}
			wantTree(t, "the peer", readTree(t, there), before)
			if !tc.advised {
				return
			}
			cfg, here, there = peerPathsSandbox(t, tc.rule+"\n/run/\n", tc.allow...)
			writeTree(t, here, files)
			if _, err := syncPaths(t, cfg, nil, "run"); err != nil {
				t.Fatalf("the advice does not help: %v", err)
			}
			if got := readTree(t, there); got["run/0"] != "a" {
				t.Errorf("the other Mac has %v", got)
			}
		})
	}
	for _, rule := range []string{"/run/\n/run/**", "/run**", "/r[a-z]n**", "/run/***"} {
		t.Run("whole "+rule, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, rule+"\n")
			writeTree(t, here, files)
			if _, err := syncPaths(t, cfg, nil, "run"); err != nil {
				t.Fatal(err)
			}
			got := readTree(t, there)
			for name, text := range files {
				if got[name] != text {
					t.Errorf("%s was not copied; the other Mac has %v", name, got)
				}
			}
		})
	}
}

// The answer for a rule agrees with the matcher on every sample name: a rule
// that covers the folder matches them all, and another rule misses one.
func TestCoversPeerFolderAgreesWithTheMatcher(t *testing.T) {
	names := []string{"xx", "x0", "0x", "run", "runx", "xrun", ".0", "0.", "한", "한글", "x한", "한x", "**", "a b", strings.Repeat("q", 40)}
	for c := 1; c < 256; c++ {
		if c != '/' {
			names = append(names, string([]byte{byte(c)}))
		}
	}
	tokens := []string{"*", "?", "/", "run", "x", "[ -~]", "[!x]", `\*`}
	rules := []string{""}
	for range 5 {
		for _, rule := range rules[:len(rules):len(rules)] {
			for _, token := range tokens {
				rules = append(rules, rule+token)
			}
		}
		slices.Sort(rules)
		rules = slices.Compact(rules)
	}
	covering := 0
	for _, raw := range rules {
		rule := excludePattern{raw: raw}
		for _, rel := range []string{"run", "x/run"} {
			all := true
			for _, name := range names {
				if !rule.matches(rel+"/"+name, false) {
					all = false
					break
				}
			}
			got := coversPeerFolder(rule, rel)
			if got {
				covering++
			}
			if got != all {
				t.Errorf("rule %q in folder %q: covers = %v, the matcher says %v", raw, rel, got, all)
			}
		}
	}
	if covering == 0 {
		t.Error("no rule covers a folder")
	}
}

// A name that is not UTF-8 must keep its bytes in the filter rule.
func TestEscapeRsyncPatternKeepsTheBytes(t *testing.T) {
	for name, want := range map[string]string{
		"run/caf\xe9*": "run/caf\xe9\\*", "run/한글?": "run/한글\\?", `a\b`: `a\b`, `a\b[`: `a\\b\[`,
	} {
		if got := escapeRsyncPattern(name); got != want {
			t.Errorf("%q: got %q, want %q", name, got, want)
		}
	}
}

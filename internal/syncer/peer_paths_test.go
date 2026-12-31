package syncer

import (
	"context"
	"encoding/json"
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
	answerNamedScans(t, cfg.Target.Path)
	return cfg, strings.TrimRight(cfg.LocalPath, "/"), cfg.Target.Path
}

// fakePeerStatus makes the other Mac answer with statusJSON and scan the named
// folders. installFakePeerSSH alone answers like a dot without that scan.
func fakePeerStatus(t *testing.T, there, statusJSON string) {
	t.Helper()
	installFakePeerSSH(t, statusJSON)
	answerNamedScans(t, there)
}

// answerNamedScans makes the fake ssh add a real scan of there to its canned
// status when the request names folders. The shell reads the request as sent, so
// its quoting is part of the test. Two costs would add up over the suite: macOS
// checks each new executable file, so the ssh of installFakePeerSSH is changed
// and none is added, and a race build sleeps for a second before it exits, so
// GORACE stops that.
func answerNamedScans(t *testing.T, there string) {
	t.Helper()
	ssh, err := osexec.LookPath("ssh")
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile(ssh)
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const cases = "case \"$*\" in\n"
	if strings.Count(string(script), cases) != 1 {
		t.Fatalf("%s is not the ssh of installFakePeerSSH", ssh)
	}
	writeStub(t, ssh, strings.Replace(string(script), cases, cases+`  *`+PeerStatusNamedEnv+`=*)
    FAKE_PEER_STATUS=$("$0" fake-peer peer status --json) || exit
    FAKE_PEER_ROOT=`+shellQuote(there)+`
    GORACE="$GORACE atexit_sleep_ms=0"
    export FAKE_PEER_STATUS FAKE_PEER_ROOT GORACE
    command=$*
    eval "${command%exec *}"'exec `+shellQuote(self)+` -test.run="^TestFakePeerAnswersANamedScan$"' ;;
`, 1))
}

// TestFakePeerAnswersANamedScan is the dot of the other Mac in the runs that
// answerNamedScans serves. In a run of the suite it does nothing.
func TestFakePeerAnswersANamedScan(t *testing.T) {
	root := os.Getenv("FAKE_PEER_ROOT")
	if root == "" {
		return
	}
	var status remotePeerStatus
	if err := json.Unmarshal([]byte(os.Getenv("FAKE_PEER_STATUS")), &status); err != nil {
		t.Fatal(err)
	}
	scan, err := DetectNamedPeerWorktrees(root, os.Getenv(PeerStatusNamedEnv), status.UnscannedWorktreeDirs...)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	doc := map[string]any{}
	added, err := json.Marshal(scan)
	for _, part := range []string{os.Getenv("FAKE_PEER_STATUS"), string(added)} {
		if err == nil {
			err = json.Unmarshal([]byte(part), &doc)
		}
	}
	if err == nil {
		err = json.NewEncoder(os.Stdout).Encode(doc)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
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

// Keep the real rsync and replace only the failed peer status over SSH.
func failPeerStatus(t *testing.T, code int, message string) {
	t.Helper()
	next, err := osexec.LookPath("ssh")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	writeStub(t, filepath.Join(bin, "ssh"), fmt.Sprintf(`#!/bin/sh
case "$*" in
  *"peer status --json"*) echo %s >&2; exit %d ;;
esac
exec %s "$@"
`, shellQuote(message), code, shellQuote(next)))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// The status scan used to return an empty list for a link root. The trailing
// slash in the rsync source then let a pull copy dev/wt/w.txt as a plain file.
func TestPeerWorkspaceRootLink(t *testing.T) {
	for _, side := range []string{"local", "remote"} {
		t.Run(side, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, "/run/\n")
			writeTree(t, here, map[string]string{"run/local": "data"})
			writeTree(t, there, map[string]string{"run/plain": "data"})
			peerWorktree(t, there, "dev/wt")
			root := here
			if side == "remote" {
				root = there
			}
			real := root + "-real"
			if err := os.Rename(root, real); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(real, root); err != nil {
				t.Fatal(err)
			}
			if side == "remote" {
				found, _, err := DetectPeerWorktrees(cfg, there, true)
				if err != nil {
					failPeerStatus(t, 78, err.Error())
				} else {
					reportWorktrees(t, cfg, here, there, found...)
				}
			} else {
				_, err := InventoryPeer(cfg)
				wantWords(t, "inventory", err, root, real, "modules.gdrive_sync.local_path")
			}
			// Try the pull before any other run can establish a baseline.
			_, err := PeerSync(context.Background(), PeerSyncOptions{Config: cfg, Runner: peerScheduleRunner(false), Probe: peerScheduleRunner(false), SkipHome: true, PullOnly: true})
			wantWords(t, "pull", err, root, real, "modules.gdrive_sync.local_path")
			for _, run := range regularRuns {
				wantWords(t, run.name, run.run(cfg), root, real, "modules.gdrive_sync.local_path")
			}
			for _, dry := range []bool{true, false} {
				_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.DryRun = dry }, "run")
				wantWords(t, "named copy", err, root, real, "modules.gdrive_sync.local_path")
			}
			for _, rel := range []string{"peer-only.txt", "dev/wt/w.txt", "run/plain"} {
				if _, err := os.Stat(filepath.Join(here, rel)); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("unexpected copy of %q, stat error %v", rel, err)
				}
			}
			for _, rel := range []string{"local-only.txt", "run/local"} {
				if _, err := os.Stat(filepath.Join(there, rel)); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("unexpected push of %q, stat error %v", rel, err)
				}
			}
		})
	}
}

func TestPeerDiffWorkspaceRootLinkKeepsLegacyStatusFallback(t *testing.T) {
	cfg, _, _ := peerPathsSandbox(t, "")
	failPeerStatus(t, 1, "peer status is unavailable")
	res, err := PeerDiff(context.Background(), PeerDiffOptions{Config: cfg, Probe: peerScheduleRunner(false)})
	if err != nil || res.Unreachable || !slices.Contains(res.Plan.Pull, "peer-only.txt") {
		t.Fatalf("expected a diff with a plain peer file, got %+v, error %v", res, err)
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

// The names that a pull replaces take the spelling of the disk where the entry
// of the disk is the same name in another letter case or Unicode form. A
// ligature is not its letters: a disk that ignores case opens fixtures for it,
// and a Mac that tells them apart may hold both, so the name is not rewritten.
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

// A worktree inside a named folder whose .git file cannot be read stops the
// run before the first transfer, in a preview as well: read as a plain folder,
// it would travel with its working files (#860).
func TestPeerSyncPathsStopsAtAWorktreeLinkItCannotRead(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/run/\n")
	writeTree(t, here, map[string]string{"run/a.txt": "a", "run/feature/w.txt": "w"})
	makeFakeGitdir(t, filepath.Join(here, "run/feature"), filepath.Join(t.TempDir(), "feature"), true)
	link := filepath.Join(here, "run/feature/.git")
	unreadableFile(t, link)
	for _, dry := range []bool{true, false} {
		_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PushOnly = true; o.DryRun = dry }, "run")
		if err == nil || !strings.Contains(err.Error(), link) || !strings.Contains(err.Error(), "(chmod u+r)") {
			t.Errorf("dry run %v: %v, want the file %s and the fix (chmod u+r)", dry, err, link)
		}
	}
	wantTree(t, "the peer", readTree(t, there), map[string]string{"peer-only.txt": "peer\n"})
}

// peerCouldNotJudge makes the other Mac report dir as a folder its worktree
// scan could not read or judge.
func peerCouldNotJudge(t *testing.T, cfg *Config, here, there, dir string) {
	t.Helper()
	fakePeerStatus(t, there, fmt.Sprintf(
		`{"schemaVersion":%d,"kind":"peer","dotVersion":"9.9.9 (fake)","unscannedWorktreeDirs":[%q],"profile":{"configured":true,"owner":%q,"workspacePath":%q,"target":{"path":%q}}}`,
		PeerStatusSchemaVersion, dir, cfg.Owner, there, here))
}

// unjudgedWorktree makes dir on this Mac a worktree whose .git file cannot be
// read, and returns that file.
func unjudgedWorktree(t *testing.T, dir string) string {
	t.Helper()
	makeFakeGitdir(t, dir, filepath.Join(t.TempDir(), "gitdir"), true)
	link := filepath.Join(dir, ".git")
	unreadableFile(t, link)
	return link
}

// A named copy carries the named paths only. A folder beside them that a scan
// could not read or judge, on either Mac, cannot travel in that run and does
// not stop it, in a preview as in a real run (#860).
func TestPeerSyncPathsIsNotStoppedByAFolderBesideTheNamedPath(t *testing.T) {
	for name, arrange := range map[string]func(t *testing.T, cfg *Config, here, there string){
		"a worktree link this Mac cannot read": func(t *testing.T, _ *Config, here, _ string) {
			unjudgedWorktree(t, filepath.Join(here, "dev/wt"))
		},
		"a folder this Mac cannot read": func(t *testing.T, _ *Config, here, _ string) {
			unreadableDir(t, filepath.Join(here, "docs/locked"))
		},
		"a folder the other Mac could not judge": func(t *testing.T, cfg *Config, here, there string) {
			peerCouldNotJudge(t, cfg, here, there, "dev/wt")
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, "/run/\n")
			writeTree(t, here, map[string]string{"run/a.txt": "a"})
			arrange(t, cfg, here, there)
			for _, dry := range []bool{true, false} {
				if _, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PushOnly = true; o.DryRun = dry }, "run/a.txt"); err != nil {
					t.Fatalf("dry run %v: a folder beside the named path stopped the copy: %v", dry, err)
				}
			}
			if got := readTree(t, there)["run/a.txt"]; got != "a" {
				t.Errorf("the peer has run/a.txt = %q, want the copied file", got)
			}
		})
	}
}

// A rule holds the named path back, so the copy is the same whether or not a
// folder above it is a worktree: a folder there that no scan could judge does
// not stop the run (#860).
func TestPeerSyncPathsCopiesAHeldBackPathBelowAFolderNoScanCouldJudge(t *testing.T) {
	for name, arrange := range map[string]func(t *testing.T, cfg *Config, here, there string){
		"this Mac": func(t *testing.T, _ *Config, here, _ string) {
			unjudgedWorktree(t, filepath.Join(here, "dev/proj"))
		},
		"the other Mac": func(t *testing.T, cfg *Config, here, there string) {
			peerCouldNotJudge(t, cfg, here, there, "dev/proj")
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, "/dev/proj/build/\n")
			writeTree(t, here, map[string]string{"dev/proj/build/o.txt": "o"})
			arrange(t, cfg, here, there)
			for _, dry := range []bool{true, false} {
				if _, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PushOnly = true; o.DryRun = dry }, "dev/proj/build"); err != nil {
					t.Fatalf("dry run %v: a folder above the held-back path stopped the copy: %v", dry, err)
				}
			}
			if got := readTree(t, there)["dev/proj/build/o.txt"]; got != "o" {
				t.Errorf("the peer has dev/proj/build/o.txt = %q, want the copied file", got)
			}
		})
	}
}

func TestPeerSyncPathsWorktreeBelowFailedCheck(t *testing.T) {
	const parent, wt = "dev/proj", "dev/proj/trial"
	const file = wt + "/sub/file.txt"
	for _, pull := range []bool{false, true} {
		for _, named := range []string{wt, wt + "/sub", file} {
			t.Run(fmt.Sprintf("pull=%v/%s", pull, named), func(t *testing.T) {
				cfg, here, there := peerPathsSandbox(t, "")
				from, to := here, there
				if pull {
					from, to = there, here
				}
				unjudgedWorktree(t, filepath.Join(from, parent))
				makeFakeGitdir(t, filepath.Join(from, wt), t.TempDir(), true)
				writeTree(t, from, map[string]string{file: "new", parent + "/plain.txt": "beside"})
				peerWorktree(t, from, wt+"/sub/inner")
				if pull {
					peerCouldNotJudge(t, cfg, here, there, parent)
				}
				// An existing file on this Mac still needs the other Mac's
				// answer about its ancestors.
				if named == file {
					writeTree(t, to, map[string]string{file: "old"})
					then := time.Unix(1000000000, 0)
					if err := os.Chtimes(filepath.Join(to, file), then, then); err != nil {
						t.Fatal(err)
					}
				}
				want := carriedTree(t, to)
				for _, dry := range []bool{true, false} {
					copyOne := func(o *PeerSyncOptions) { o.PullOnly, o.PushOnly, o.DryRun = pull, !pull, dry }
					res, err := syncPaths(t, cfg, copyOne, named)
					if err != nil {
						t.Errorf("dry run %v: %v", dry, err)
						continue
					}
					if !slices.Equal(slices.Concat(res.Pushed, res.Pulled), []string{file}) {
						t.Errorf("dry run %v: pushed %q, pulled %q", dry, res.Pushed, res.Pulled)
					}
					if !dry {
						if named == file {
							from := backupSubFromWorkspace
							if pull {
								from = backupSubFromGdrive
							}
							want[filepath.Join(conflictsDirName, res.ConflictStamp, from, file)] = "old"
						}
						want[file] = "new"
					}
					wantTree(t, "receiver", carriedTree(t, to), want)
				}
				_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PullOnly, o.PushOnly = pull, !pull }, parent+"/plain.txt")
				if pull {
					wantWords(t, "sibling", err, parent, "dot peer status --json")
				} else {
					wantWords(t, "sibling", err, parent+"/.git", "chmod u+r")
				}
				if _, err := os.Stat(cfg.LocalPaths.WorktreesFile); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("named copy touched the regular worktree store: %v", err)
				}
			})
		}
	}
}

func TestPeerSyncPathsWorktreeBelowFailedCheckOldPeer(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "")
	peerWorktree(t, there, "dev/proj/trial")
	installFakePeerSSH(t, fmt.Sprintf(
		`{"schemaVersion":%d,"kind":"peer","dotVersion":"9.9.9 (fake)","unscannedWorktreeDirs":["dev/proj"],"namedFoldersScanned":["dev/proj/trial"],"profile":{"configured":true,"owner":%q,"workspacePath":%q,"target":{"path":%q}}}`,
		PeerStatusSchemaVersion, cfg.Owner, there, here))
	_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PullOnly = true }, "dev/proj/trial")
	wantWords(t, "old peer", err, "could not check dev/proj", "dot peer status --json")
}

// No rule and no known worktree holds the named path back, so it is part of
// the regular sync unless a folder at it or above it is a worktree. When no
// scan could judge that folder, the run ends with the folder, its cause and
// its fix, not with the refusal that takes it for a plain folder (#860).
func TestPeerSyncPathsNamesTheFolderNoScanCouldJudgeAboveARegularPath(t *testing.T) {
	for _, named := range []string{"dev/wt", "dev/wt/sub", "dev/wt/sub/s.txt"} {
		t.Run("this Mac/"+named, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, "/run/\n")
			writeTree(t, here, map[string]string{"dev/wt/sub/s.txt": "s"})
			link := unjudgedWorktree(t, filepath.Join(here, "dev/wt"))
			for _, dry := range []bool{true, false} {
				_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PushOnly = true; o.DryRun = dry }, named)
				if err == nil || !strings.Contains(err.Error(), link) || !strings.Contains(err.Error(), "(chmod u+r)") || strings.Contains(err.Error(), "part of the regular sync, so") {
					t.Errorf("dry run %v: %v, want the file %s and the fix (chmod u+r)", dry, err, link)
				}
			}
			wantTree(t, "the peer", readTree(t, there), map[string]string{"peer-only.txt": "peer\n"})
		})
		t.Run("the other Mac/"+named, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, "/run/\n")
			writeTree(t, here, map[string]string{"dev/wt/sub/s.txt": "s"})
			peerCouldNotJudge(t, cfg, here, there, "dev/wt")
			for _, dry := range []bool{true, false} {
				_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PushOnly = true; o.DryRun = dry }, named)
				if err == nil || !strings.Contains(err.Error(), "the peer could not check dev/wt") || !strings.Contains(err.Error(), "dot peer status --json") || strings.Contains(err.Error(), "part of the regular sync, so") {
					t.Errorf("dry run %v: %v, want the folder dev/wt and the command that names its cause", dry, err)
				}
			}
			wantTree(t, "the peer", readTree(t, there), map[string]string{"peer-only.txt": "peer\n"})
		})
	}
}

// Whichever step of the worktree check fails for a folder the named path hangs
// on, the run ends with that folder, the cause and the fix, in a preview as in
// a real run, and nothing reaches the other Mac. That holds for a path of the
// regular sync below the folder and for a named folder that a rule holds back,
// whose worktrees the copy has to leave out (#860).
func TestPeerSyncPathsNamesTheFolderForEveryFailedWorktreeCheck(t *testing.T) {
	for _, step := range unjudgedFolders() {
		for _, named := range []struct{ ignore, path, wt string }{
			{"/run/\n", "dev/wt/sub/s.txt", "dev/wt"},
			{"/out/\n", "out", "out/wt"},
		} {
			t.Run(step.name+"/"+named.path, func(t *testing.T) {
				cfg, here, there := peerPathsSandbox(t, named.ignore)
				writeTree(t, here, map[string]string{named.wt + "/sub/s.txt": "s"})
				wt := filepath.Join(here, named.wt)
				step.arrange(t, wt)
				want := step
				if step.closed && strings.HasPrefix(named.path, named.wt+"/") {
					// The named path itself cannot be read. That refusal comes
					// first and words the same fix its own way.
					want.fix = "make the folders above it readable"
				}
				for _, dry := range []bool{true, false} {
					_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PushOnly = true; o.DryRun = dry }, named.path)
					namesFolderCauseAndFix(t, fmt.Sprintf("dry run %v", dry), err, wt, want)
					if err != nil && strings.Contains(err.Error(), "part of the regular sync, so") {
						t.Errorf("dry run %v: %v takes the folder for a plain one", dry, err)
					}
				}
				wantTree(t, "the peer", readTree(t, there), map[string]string{"peer-only.txt": "peer\n"})
			})
		}
	}
}

// The path probe only knows that a folder above the named path is closed on
// the other Mac. Its worktree scan stopped at that folder, so the refusal names
// the folder and the command that prints the cause there, whether or not a rule
// holds the path back (#860).
func TestPeerSyncPathsNamesTheFolderTheOtherMacCannotRead(t *testing.T) {
	for name, ignore := range map[string]string{"a path of the regular sync": "/run/\n", "a held-back path": "/dev/wt/sub/\n"} {
		t.Run(name, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, ignore)
			writeTree(t, here, map[string]string{"dev/wt/sub/s.txt": "s"})
			peerCouldNotJudge(t, cfg, here, there, "dev/wt")
			closed := filepath.Join(there, "dev/wt")
			unreadableDir(t, closed)
			for _, run := range []struct{ pull, dry bool }{{false, true}, {false, false}, {true, true}, {true, false}} {
				_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PushOnly, o.PullOnly, o.DryRun = !run.pull, run.pull, run.dry }, "dev/wt/sub/s.txt")
				if err == nil {
					t.Fatalf("%+v: the copy went below a folder the other Mac cannot read", run)
				}
				for _, want := range []string{"cannot be read on the other Mac", `"dev/wt"`, "dot peer status --json"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("%+v: %v, want %s in the refusal", run, err, want)
					}
				}
			}
			if err := os.Chmod(closed, 0o755); err != nil {
				t.Fatal(err)
			}
			wantTree(t, "the peer", readTree(t, there), map[string]string{"peer-only.txt": "peer\n", "dev/wt/inner/": "empty"})
		})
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
	fakePeerStatus(t, there, fmt.Sprintf(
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
				fakePeerStatus(t, there, fmt.Sprintf(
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

// The preview finds a name in the folder it read once by spellingKey, and the
// run by comparing each entry (strings.EqualFold). The two find the same names:
// a letter in any case and Unicode form, and no word that folds to more or
// fewer letters.
func TestSpellingKeyAgreesWithTheMatchOfTheRun(t *testing.T) {
	names := []string{
		"a", "A", "b", "k", "K", string(unicode.SimpleFold('k')), "s", "S", "ſ", "ss", "SS", "ß", "ẞ", "σ", "ς", "Σ",
		"i", "I", "İ", "ı", "ǆ", "ǅ", "Ǆ", "é", "É", norm.NFD.String("é"), norm.NFD.String("É"), "e",
		"한글", norm.NFD.String("한글"), "ﬁ", "fi", "FI", "ﬃ", "ffi", "ŉ", "ʼn", "Result.csv", "result.CSV", "result.csv ",
		"a\xffb", "A\xfeB", "a" + string(unicode.ReplacementChar) + "b",
	}
	for _, a := range names {
		for _, b := range names {
			got, want := spellingKey(a) == spellingKey(b), strings.EqualFold(norm.NFC.String(a), norm.NFC.String(b))
			if got != want {
				t.Errorf("spellingKey groups %q with %q: %v, and the run takes the one for the other: %v", a, b, got, want)
			}
		}
	}
	for _, pair := range [][2]string{{"ﬁxtures", "fixtures"}, {"Maß", "MASS"}} {
		if spellingKey(pair[0]) == spellingKey(pair[1]) {
			t.Errorf("spellingKey groups %q with %q", pair[0], pair[1])
		}
	}
	if spellingKey("Result.CSV") != spellingKey("result.csv") || spellingKey(norm.NFD.String("É")) != spellingKey("é") {
		t.Error("spellingKey keeps letter case or Unicode form apart")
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

// A regular file can occupy the Drive intake name on a receiving disk.
// A named inbox must leave that name alone in both directions (#879).
func TestPeerSyncPathsDriveIntake(t *testing.T) {
	const intake = "inbox/GDrive"
	for _, kind := range []string{"file", "existing file", "folder", "link"} {
		for _, pull := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/pull=%v", kind, pull), func(t *testing.T) {
				cfg, from, to := peerPathsSandbox(t, "/inbox/\n")
				if pull {
					from, to = to, from
				}
				keep := map[string]string{"inbox/keep.txt": "keep", "inbox/sub/inbox/GDrive": "nested"}
				writeTree(t, from, keep)
				switch kind {
				case "folder":
					writeTree(t, from, map[string]string{intake + "/inside": "private"})
				case "link":
					if err := os.Symlink("keep.txt", filepath.Join(from, intake)); err != nil {
						t.Fatal(err)
					}
				default:
					writeTree(t, from, map[string]string{intake: "newer file"})
					if kind == "existing file" {
						writeTree(t, to, map[string]string{intake: "old"})
						past := time.Now().Add(-time.Hour)
						if err := os.Chtimes(filepath.Join(to, intake), past, past); err != nil {
							t.Fatal(err)
						}
					}
				}
				want := readTree(t, to)
				for _, dry := range []bool{true, false} {
					res, err := syncPaths(t, cfg, func(o *PeerSyncOptions) {
						o.DryRun, o.PullOnly, o.PushOnly = dry, pull, !pull
					}, "inbox")
					if err != nil {
						t.Fatal(err)
					}
					if got := slices.Concat(res.Pulled, res.Pushed); !slices.Equal(got, slices.Sorted(maps.Keys(keep))) {
						t.Errorf("dry run %v: copied %q, want only the sibling and nested file", dry, got)
					}
					if !dry {
						maps.Copy(want, keep)
					}
					wantTree(t, "receiver", readTree(t, to), want)
				}
			})
		}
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

// A volume that ignores case opens .git under .GIT and a link under LINK. The
// fixed refusals keep their own messages for a name in another letter case, and
// every other such name is refused with the spelling to type: nothing is copied
// under a name that was not typed.
func TestPeerSyncPathsRefusesAnotherLetterCaseWithTheSpellingOfTheDisk(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/x/\n")
	writeTree(t, here, map[string]string{"x/.env": "s", "x/.ENV.EXAMPLE": "s"})
	writeTree(t, here, map[string]string{"x/Run/a": "a", "x/Run/.git/config": "g", "x/Run/.env": "s", "x/Run/.env.example": "e", "x/real/a": "a"})
	if _, err := os.Lstat(filepath.Join(here, "X")); err != nil {
		t.Skip("this volume tells letter case apart")
	}
	if err := os.Symlink("real", filepath.Join(here, "x/link")); err != nil {
		t.Fatal(err)
	}
	thereBefore := readTree(t, there)
	for _, tc := range []struct {
		named string
		want  []string
	}{
		{"x/run/.GIT", []string{"Git data"}},
		{"x/.ENV", []string{`"x/.env" is held back as a secret`, "allow.txt"}},
		{"x/.env.example", []string{`"x/.ENV.EXAMPLE" is held back as a secret`, "allow.txt"}},
		{"x/run/.ENV", []string{`"x/Run/.env" is held back as a secret`}},
		{"x/Run/.ENV", []string{"held back as a secret"}},
		{"x/Run/.ENV.EXAMPLE", []string{`"x/Run/.ENV.EXAMPLE" is spelled "x/Run/.env.example" on this Mac`, "as its folder lists it", "or rename it"}},
		{"x/LINK", []string{`"x/LINK" is a symlink`, "on this Mac", "name the real path"}},
		{"X/run/.GIT", []string{"Git data"}},
		{"X/run/.ENV", []string{"held back as a secret"}},
		{"X/link", []string{`"X/link" is a symlink`, "on this Mac", "name the real path"}},
		{"X/run", []string{`"X/run" is spelled "x/Run" on this Mac`, "as its folder lists it", "or rename it"}},
		{"x/run/b", []string{`"x/run/b" is spelled "x/Run/b" on this Mac`, "as its folder lists it", "or rename it"}},
	} {
		_, err := syncPaths(t, cfg, nil, tc.named)
		if err == nil {
			t.Errorf("%s: not refused", tc.named)
			continue
		}
		for _, want := range tc.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error %q does not say %s", tc.named, err, want)
			}
		}
	}
	wantTree(t, "the peer", readTree(t, there), thereBefore)
	if _, err := syncPaths(t, cfg, nil, "x/Run"); err != nil {
		t.Fatal(err)
	}
	if _, ok := readTree(t, there)["x/Run/a"]; !ok {
		t.Errorf("the peer got %v", readTree(t, there))
	}
	writeTree(t, there, map[string]string{"x/Only/a": "a"})
	if _, err := syncPaths(t, cfg, nil, "x/only"); err == nil || !strings.Contains(err.Error(), "spelled another way") || !strings.Contains(err.Error(), "on the other Mac") {
		t.Errorf("x/only: %v", err)
	}
}

// A directory-only allow rule cannot open a file, even when the volume
// resolves two spellings of the name to the same entry.
func TestPeerSyncPathsListedSecretRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, kind, typed string
		want              []string
	}{
		{"link", peerPathLink, "x/.ENV", []string{`"x/.env" is held back as a secret`, "symlink", "name the real path"}},
		{"allowed folder", peerPathDir, "x/.ENV.d", []string{`"x/.ENV.d" is spelled "x/.env.d" on this Mac`, "as its folder lists it"}},
		{"file", peerPathFile, "x/.env.d", []string{`"x/.env.d" is held back as a secret`, "allow.txt"}},
		{"file in another case", peerPathFile, "x/.ENV.d", []string{`"x/.env.d" is held back as a secret`, "allow.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, "/x/\n", "/x/.env.d/")
			switch tc.kind {
			case peerPathLink:
				writeTree(t, here, map[string]string{"x/real": "keep"})
				if err := os.Symlink("real", filepath.Join(here, "x/.env")); err != nil {
					t.Fatal(err)
				}
			case peerPathDir:
				writeTree(t, here, map[string]string{"x/.env.d/note": "keep"})
			case peerPathFile:
				writeTree(t, here, map[string]string{"x/.env.d": "keep"})
			}
			if _, err := os.Lstat(filepath.Join(here, tc.typed)); err != nil {
				if errors.Is(err, fs.ErrNotExist) && strings.Contains(tc.typed, ".ENV") {
					t.Skip("this volume tells letter case apart")
				}
				t.Fatal(err)
			}
			calls := recordSSH(t)
			wantNamedRefusal(t, cfg, here, there, tc.typed, tc.want...)
			if tc.kind == peerPathDir {
				// An alternate worktree spelling would normally prompt a peer
				// probe. A secret name must still stop here, even as a parent
				// of the requested path when the peer has a file there.
				peerWorktree(t, here, "x/.env.d")
				writeTree(t, here, map[string]string{"x/.env.d/sub/note": "keep"})
				writeTree(t, there, map[string]string{"x/.env.d": "peer file"})
				wantNamedRefusal(t, cfg, here, there, tc.typed, tc.want...)
				for _, suffix := range []string{"/note", "/sub/note"} {
					named := tc.typed + suffix
					wantNamedRefusal(t, cfg, here, there, named,
						fmt.Sprintf("%q is spelled %q on this Mac", named, "x/.env.d"+suffix), "as its folder lists it")
				}
			}
			if _, err := os.Stat(calls); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("expected no SSH calls, stat: %v", err)
			}
		})
	}
}

// Four times as many parts should cost roughly four times as many bytes.
// Keeping every parent prefix instead takes about sixteen times as much.
func TestRefuseOneNamePairsLinearSpace(t *testing.T) {
	allocated := func(depth int) uint64 {
		prefix := strings.Repeat("x/", depth-1)
		rels := []string{prefix + "a", prefix + "b"}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		err := refuseOneNamePairs(rels)
		runtime.ReadMemStats(&after)
		if err != nil {
			t.Fatal(err)
		}
		return after.TotalAlloc - before.TotalAlloc
	}
	small, large := allocated(500), allocated(2000)
	t.Logf("pair check at 500 and 2000 parts: %d and %d bytes", small, large)
	if large > 8*small {
		t.Errorf("pair check allocated %d bytes at 500 parts and %d at 2000", small, large)
	}
}

// Two names of one run that a disk can keep as one are refused before either
// Mac is touched, in either order, whichever of the two exists. The pair may be
// the last names, or folders around the named paths.
func TestPeerSyncPathsRefusesTwoNamesTheReceiverKeepsAsOne(t *testing.T) {
	composed := "x/é.txt"
	marks, marksOtherOrder := "x/"+markRun(false), "x/"+markRun(true)
	for _, pair := range []struct {
		name          string
		first, second string
		meet          [2]string // the parts that are one name
		absent        bool
	}{
		{"last name", "x/run/Result.csv", "x/run/result.csv", [2]string{"x/run/Result.csv", "x/run/result.csv"}, false},
		{"folder above", "x/Run/a.txt", "x/run/b.txt", [2]string{"x/Run", "x/run"}, false},
		{"multibyte parent", "자료/ß/a", "자료/ss/b", [2]string{"자료/ß", "자료/ss"}, true},
		{"sharp s", "x/Maß.csv", "x/MASS.csv", [2]string{"x/Maß.csv", "x/MASS.csv"}, false},
		{"ligature", "x/ﬁle", "x/file", [2]string{"x/ﬁle", "x/file"}, false},
		{"Unicode forms, neither exists", composed, norm.NFD.String(composed), [2]string{composed, norm.NFD.String(composed)}, true},
		{"a letter newer than the tables of the build", "x/Ɤ.txt", "x/ɤ.txt", [2]string{"x/Ɤ.txt", "x/ɤ.txt"}, true},
		{"a long run of marks in two orders", marks, marksOtherOrder, [2]string{marks, marksOtherOrder}, true},
		{"a letter that folds to its capital", "x/Ꭰ.txt", "x/ꭰ.txt", [2]string{"x/Ꭰ.txt", "x/ꭰ.txt"}, true},
	} {
		for _, mode := range []struct {
			name string
			edit func(*PeerSyncOptions)
		}{
			{"both ways", nil},
			{"pull", func(o *PeerSyncOptions) { o.PullOnly = true }},
			{"push", func(o *PeerSyncOptions) { o.PushOnly = true }},
			{"preview", func(o *PeerSyncOptions) { o.DryRun = true }},
		} {
			for _, names := range [][]string{{pair.first, pair.second}, {pair.second, pair.first}} {
				t.Run(pair.name+"/"+mode.name+"/"+names[0], func(t *testing.T) {
					cfg, here, there := peerPathsSandbox(t, "/x/\n")
					sender := here
					if mode.name == "pull" {
						sender = there
					}
					if !pair.absent {
						writeTree(t, sender, map[string]string{pair.first: "one"})
					}
					hereBefore, thereBefore := readTree(t, here), readTree(t, there)
					_, err := syncPaths(t, cfg, mode.edit, names...)
					if err == nil {
						t.Fatal("not refused")
					}
					for _, want := range []string{
						fmt.Sprintf("%q", pair.first), fmt.Sprintf("%q", pair.second),
						fmt.Sprintf("%q", pair.meet[0]), fmt.Sprintf("%q", pair.meet[1]),
						"one name", "rename one of the two", "separate runs",
					} {
						if !strings.Contains(err.Error(), want) {
							t.Errorf("error %q does not say %s", err, want)
						}
					}
					wantTree(t, "this Mac", readTree(t, here), hereBefore)
					wantTree(t, "the peer", readTree(t, there), thereBefore)
				})
			}
		}
	}
}

// Why the pair is refused. Each named path has a transfer of its own, and on a
// receiver that ignores letter case the second one finds the file of the first:
// one file is left where two were named. A sender that holds both names needs a
// disk that tells letter case apart, so here the two files come from two
// folders.
func TestTwoNamesOfOneRunAgainstRealRsync(t *testing.T) {
	rsync := requirePeerRsync(t)
	stage := t.TempDir()
	writeTree(t, stage, map[string]string{"one/run/Result.csv": "first", "two/run/result.csv": "other"})
	if _, err := os.Lstat(filepath.Join(stage, "one/run/result.csv")); err != nil {
		t.Skip("this volume tells letter case apart")
	}
	stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, rel := range []string{"one/run/Result.csv", "two/run/result.csv"} {
		if err := os.Chtimes(filepath.Join(stage, rel), stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	receiver := filepath.Join(stage, "receiver")
	for _, from := range []string{"one", "two"} {
		if _, err := peerScheduleRunner(false).Run(context.Background(), rsync, "-a", "--update", filepath.Join(stage, from)+"/", receiver+"/"); err != nil {
			t.Fatal(err)
		}
	}
	if got := readTree(t, receiver); len(got) != 1 || got["run/Result.csv"] != "first" {
		t.Fatalf("two transfers left %v, want the first file alone: this rsync or disk no longer loses the second name", got)
	}

	for _, way := range []struct {
		name string
		edit func(*PeerSyncOptions)
	}{
		{"push", func(o *PeerSyncOptions) { o.PushOnly = true }},
		{"pull", func(o *PeerSyncOptions) { o.PullOnly = true }},
	} {
		t.Run(way.name, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, "/run/\n")
			sender, receiver := here, there
			if way.name == "pull" {
				sender, receiver = there, here
			}
			writeTree(t, sender, map[string]string{"run/Result.csv": "first"})
			before := readTree(t, receiver)
			_, err := syncPaths(t, cfg, way.edit, "run/Result.csv", "run/result.csv")
			if err == nil {
				t.Fatal("not refused")
			}
			for _, want := range []string{`"run/Result.csv"`, `"run/result.csv"`, "rename one of the two"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not say %s", err, want)
				}
			}
			wantTree(t, "the receiver", readTree(t, receiver), before)
		})
	}
}

// The pair check reads no disk, so its key must not keep apart what a covered
// disk keeps as one: where the disk opens one name for a file made under
// another, the two are refused as a pair.
func TestPairKeyIsAsWideAsTheDisk(t *testing.T) {
	names := []string{
		"a", "A", "b", "k", "K", string(unicode.SimpleFold('k')), "s", "S", "ſ", "ss", "SS", "ß", "ẞ", "σ", "ς", "Σ",
		"i", "I", "İ", "ı", "ǆ", "ǅ", "Ǆ", "é", "É", norm.NFD.String("é"), norm.NFD.String("É"), "e",
		"한글", norm.NFD.String("한글"), "ﬁ", "fi", "FI", "ﬃ", "ffi", "ŉ", "ʼn", "Result.csv", "result.CSV", "result.csv ",
		"Ɤ", "ɤ", // one name since Unicode 16, which is newer than the tables of the release build
		markRun(false), markRun(true),
		"Ꭰ", "ꭰ", // Cherokee: the small letter folds to the capital
	}
	cfg, here, _ := peerPathsSandbox(t, "")
	filter, err := newSyncFilter(cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	for i, a := range names {
		dir := fmt.Sprintf("d%d", i)
		writeTree(t, here, map[string]string{dir + "/.keep": ""})
		if err := os.WriteFile(filepath.Join(here, dir, a), nil, 0o644); err != nil {
			if i == 0 {
				t.Fatal(err)
			}
			continue // a disk older than the name does not take it
		}
		if _, err := os.Lstat(filepath.Join(here, dir, "A")); i == 0 && err != nil {
			t.Skip("this volume tells letter case apart")
		}
		for _, b := range names {
			if _, err := os.Lstat(filepath.Join(here, dir, b)); a == b || err != nil {
				continue
			}
			_, err := localPeerPaths(cfg, filter, []string{dir + "/" + a, dir + "/" + b})
			if err == nil || !strings.Contains(err.Error(), "one name") {
				t.Errorf("the disk opens %q for %q, and the two are not refused as a pair: %v", b, a, err)
			}
		}
	}
}

// markRun is a letter with 31 marks, the dot below last or first. The two
// orders are one name in every Unicode form, and the run is one mark longer
// than the 30 after which norm.NFD puts a joiner in, which no disk does.
func markRun(dotFirst bool) string {
	acute, dot := strings.TrimPrefix(norm.NFD.String("á"), "a"), strings.TrimPrefix(norm.NFD.String("ạ"), "a")
	if dotFirst {
		return "a" + dot + strings.Repeat(acute, 30)
	}
	return "a" + strings.Repeat(acute, 30) + dot
}

// recordSSH puts an ssh first on PATH that notes each call in the returned file
// and then runs the ssh that was first before.
func recordSSH(t *testing.T) string {
	t.Helper()
	next, err := osexec.LookPath("ssh")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	writeStub(t, filepath.Join(bin, "ssh"), "#!/bin/sh\necho asked >> "+shellQuote(calls)+"\nexec "+shellQuote(next)+" \"$@\"\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return calls
}

// A name typed in another letter case is not rewritten to the spelling of this
// disk: the other Mac may hold both spellings, and would be asked for a file
// that nobody named. The run stops before the other Mac is asked.
func TestPeerSyncPathsDoesNotRespellLetterCaseForAPull(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/top/\n")
	writeTree(t, here, map[string]string{"top/fixtures/a": "a"})
	writeTree(t, there, map[string]string{"top/fixtures/b": "b"})
	if _, err := os.Lstat(filepath.Join(here, "top/Fixtures")); err != nil {
		t.Skip("this volume tells letter case apart")
	}
	calls := recordSSH(t)
	hereBefore := readTree(t, here)
	_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PullOnly = true }, "top/Fixtures/b")
	if err == nil {
		t.Fatal("not refused")
	}
	for _, want := range []string{`"top/Fixtures/b"`, `"top/fixtures/b"`, "on this Mac", "as its folder lists it", "or rename it"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not say %s", err, want)
		}
	}
	if asked, err := os.ReadFile(calls); err == nil {
		t.Errorf("the other Mac was asked %d times", strings.Count(string(asked), "\n"))
	}
	wantTree(t, "this Mac", readTree(t, here), hereBefore)
}

// A disk that ignores letter case opens fixtures for the ligature too. The name
// is refused like any other spelling, with the name to type.
func TestPeerSyncPathsRefusesALigatureWithTheSpellingMessage(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/top/\n")
	writeTree(t, here, map[string]string{"top/fixtures/b": "b"})
	if _, err := os.Lstat(filepath.Join(here, "top/ﬁxtures")); err != nil {
		t.Skip("this volume does not open fixtures for the ligature")
	}
	thereBefore := readTree(t, there)
	_, err := syncPaths(t, cfg, nil, "top/ﬁxtures/b")
	if err == nil {
		t.Fatal("not refused")
	}
	for _, want := range []string{`"top/ﬁxtures/b"`, `"top/fixtures/b"`, "on this Mac", "as its folder lists it", "or rename it"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not say %s", err, want)
		}
	}
	for _, not := range []string{"does not list", "readable"} {
		if strings.Contains(err.Error(), not) {
			t.Errorf("error %q says %q", err, not)
		}
	}
	wantTree(t, "the peer", readTree(t, there), thereBefore)
}

// A symlink is refused on this Mac before the other Mac is asked, also when it
// is reached through a ligature: an unreachable peer must not hide the answer.
func TestPeerSyncPathsRefusesALinkBeforeThePeerIsAsked(t *testing.T) {
	cfg, here, _ := peerPathsSandbox(t, "/top/\n")
	writeTree(t, here, map[string]string{"top/fixtures/real/a": "a"})
	if err := os.Symlink("real", filepath.Join(here, "top/fixtures/link")); err != nil {
		t.Fatal(err)
	}
	names := []string{"top/fixtures/link"}
	if _, err := os.Lstat(filepath.Join(here, "top/ﬁxtures")); err == nil {
		names = append(names, "top/ﬁxtures/link")
	}
	calls := recordSSH(t)
	for _, name := range names {
		for _, dry := range []bool{true, false} {
			_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.DryRun = dry }, name)
			if err == nil {
				t.Fatalf("%s: not refused", name)
			}
			for _, want := range []string{fmt.Sprintf("%q is a symlink", name), "on this Mac", "name the real path"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%s: error %q does not say %s", name, err, want)
				}
			}
		}
	}
	if asked, err := os.ReadFile(calls); err == nil {
		t.Errorf("the other Mac was asked %d times", strings.Count(string(asked), "\n"))
	}
}

// Two hard links of one file can be one name under full case folding on a
// volume that tells letter case apart. A name typed in the other Unicode form
// is the entry with that name, not the first entry that folds like it.
func TestListedAsPrefersTheSameNameOverAFoldedHardLink(t *testing.T) {
	dir := t.TempDir()
	plain, ligature := norm.NFC.String("filé.txt"), norm.NFC.String("ﬁlé.txt")
	writeTree(t, dir, map[string]string{plain: ""})
	if err := os.Link(filepath.Join(dir, plain), filepath.Join(dir, ligature)); err != nil {
		t.Skip("this volume keeps the two names as one")
	}
	typed := norm.NFD.String(ligature)
	info, err := os.Lstat(filepath.Join(dir, typed))
	if err != nil {
		t.Skip("this volume keeps the two Unicode forms apart")
	}
	entry, sameName, err := listedAs(dir, typed, info)
	if err != nil || entry != ligature || !sameName {
		t.Errorf("listedAs = %q, %v, %v, want %q as the same name", entry, sameName, err, ligature)
	}
}

func TestPeerSyncPathsDeepListedSpelling(t *testing.T) {
	cfg, here, _ := peerPathsSandbox(t, "/x/\n")
	folder := "A" + strings.Repeat("한", 27)
	parent := "x/" + strings.Repeat(folder+"/", 5)
	typedParent := norm.NFD.String(strings.ToLower(parent))
	stored, typed := parent+"results.csv", typedParent+"results.csv"
	writeTree(t, here, map[string]string{stored: "r"})
	first := norm.NFD.String(strings.ToLower(folder))
	if _, err := os.Lstat(filepath.Join(here, "x", first)); errors.Is(err, fs.ErrNotExist) {
		t.Skip("this volume distinguishes case or Unicode forms")
	} else if err != nil {
		t.Fatal(err)
	}
	calls := recordSSH(t)
	_, err := syncPaths(t, cfg, nil, typed)
	want := fmt.Sprintf("%q is spelled %q on this Mac", typed, stored)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("want the typed and listed spelling, got %v", err)
	}
	if _, err := os.Stat(calls); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("expected no SSH calls, stat: %v", err)
	}
	// The decomposed last part also needs the folder-relative retry.
	last := strings.Repeat("한", 80)
	writeTree(t, here, map[string]string{parent + last: "r"})
	walked, state, listed, err := localPeerPathState(here, typedParent+norm.NFD.String(last))
	if err != nil || state != peerPathSpelling || listed != parent+last || walked != typedParent+last {
		t.Errorf("long last part: walked %q, state %q, listed %q, err %v", walked, state, listed, err)
	}
}

// A folder that the disk lists in the composed form is walked as listed. The
// decomposed form of a Korean name is three times as long, so a deep path typed
// in it is longer than the longest path a lookup takes, while the path on the
// disk is not.
func TestPeerSyncPathsWalksADeepPathAsTheDiskListsIt(t *testing.T) {
	cfg, here, _ := peerPathsSandbox(t, "/x/\n")
	folder := strings.Repeat("한", 27)
	stored := "x/" + strings.Repeat(folder+"/", 5) + "results.csv"
	typed := norm.NFD.String(stored)
	writeTree(t, here, map[string]string{stored: "r"})
	if _, err := os.Lstat(filepath.Join(here, "x", norm.NFD.String(folder))); err != nil {
		t.Skip("this volume keeps the two Unicode forms apart")
	}
	if entries, err := os.ReadDir(filepath.Join(here, "x")); err != nil || len(entries) != 1 || entries[0].Name() != folder {
		t.Skip("this volume does not list the composed form")
	}
	if len(here)+len(typed) < 1100 {
		t.Fatalf("the typed path is %d bytes, too short to tell", len(here)+len(typed))
	}
	filter, err := newSyncFilter(cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	paths, err := localPeerPaths(cfg, filter, []string{typed})
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 1 || paths[0].rel != stored || paths[0].here != peerPathFile {
		t.Errorf("paths = %+v, want the file %q", paths, stored)
	}
}

// Even with every parent spelled as listed, the last part alone can put the
// lookup over the path limit. The listed path still fits a real transfer.
func TestPeerSyncPathsLongDecomposedName(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/x/\n")
	folder := strings.Repeat("한", 27)
	parent := "x/" + strings.Repeat(folder+"/", 5)
	name := strings.Repeat("한", 80)
	stored := parent + name
	typed := parent + norm.NFD.String(name)
	writeTree(t, here, map[string]string{stored: "result"})
	if _, err := os.Lstat(filepath.Join(here, "x", norm.NFD.String(folder))); errors.Is(err, fs.ErrNotExist) {
		t.Skip("this volume keeps the two Unicode forms apart")
	} else if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(here, typed)); err == nil {
		t.Skip("the joined path fits on this volume")
	} else if !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Fatal(err)
	}
	if err := os.Symlink(name, filepath.Join(here, stored+"L")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ suffix, state string }{
		{"", peerPathFile}, {"L", peerPathLink}, {"M", peerPathMissing},
	} {
		walked, state, _, err := localPeerPathState(here, typed+tc.suffix)
		if err != nil || state != tc.state {
			t.Errorf("want %s, got %s: %v", tc.state, state, err)
		} else if state != peerPathMissing && walked != stored+tc.suffix {
			t.Errorf("walked %q, want the listed path %q", walked, stored+tc.suffix)
		}
	}
	if _, err := syncPaths(t, cfg, nil, typed); err != nil {
		t.Fatal(err)
	}
	if got := readTree(t, there)[stored]; got != "result" {
		t.Errorf("peer got %q, want the file under its listed name", got)
	}
}

func TestLocalPeerPathStateNameTooLong(t *testing.T) {
	_, _, _, err := localPeerPathState(t.TempDir(), norm.NFD.String(strings.Repeat("한", 300)))
	if !errors.Is(err, syscall.ENAMETOOLONG) || !strings.Contains(err.Error(), "shorten") || strings.Contains(err.Error(), "readable") {
		t.Errorf("want the length error and advice to shorten the name, got %v", err)
	}
}

// The Unicode form is the one spelling that is still taken from the disk: a
// name typed in the composed form reaches the file that the disk lists in the
// decomposed form, and the other way round.
func TestPeerSyncPathsCopiesANameTypedInTheOtherUnicodeForm(t *testing.T) {
	composed := "x/자료/결과.txt"
	decomposed := norm.NFD.String(composed)
	for _, tc := range []struct{ name, stored, typed string }{
		{"typed composed", decomposed, composed},
		{"typed decomposed", composed, decomposed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, "/x/\n")
			writeTree(t, here, map[string]string{tc.stored: "r"})
			if _, err := os.Lstat(filepath.Join(here, tc.typed)); err != nil {
				t.Skip("this volume keeps the two Unicode forms apart")
			}
			if _, err := syncPaths(t, cfg, nil, tc.typed); err != nil {
				t.Fatal(err)
			}
			if got := readTree(t, there)[tc.stored]; got != "r" {
				t.Errorf("the peer got %v, want %q as this disk lists it", readTree(t, there), tc.stored)
			}
		})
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

// peerWorktree makes rel a linked worktree of the other Mac, with one file.
func peerWorktree(t *testing.T, there, rel string) {
	t.Helper()
	writeTree(t, there, map[string]string{rel + "/w.txt": "worktree"})
	makeFakeGitdir(t, filepath.Join(there, rel), filepath.Join(t.TempDir(), "gitdir"), true)
}

// wantNamedRefusal runs a named copy in both directions, as a preview and for
// real. Each run stops with an error that says every word of words, and no run
// changes a file on either Mac.
func wantNamedRefusal(t *testing.T, cfg *Config, here, there, named string, words ...string) {
	t.Helper()
	hereBefore, thereBefore := readTree(t, here), readTree(t, there)
	for _, dry := range []bool{true, false} {
		for _, pull := range []bool{true, false} {
			_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.DryRun, o.PullOnly, o.PushOnly = dry, pull, !pull }, named)
			if err == nil {
				t.Errorf("dry run %v, pull %v: not refused", dry, pull)
				continue
			}
			for _, word := range words {
				if !strings.Contains(err.Error(), word) {
					t.Errorf("dry run %v, pull %v: %v; want %q in it", dry, pull, err, word)
				}
			}
		}
	}
	wantTree(t, "this Mac", readTree(t, here), hereBefore)
	wantTree(t, "the peer", readTree(t, there), thereBefore)
}

// The status scan of the other Mac stops at a worktree folder, at a volatile
// folder and at each worktree it finds. A worktree that only the other Mac has
// below one of those stays there all the same (#855).
func TestPeerSyncPathsNamedFolderScanKeepsAPeerWorktreeOutOfAPull(t *testing.T) {
	for _, tc := range []struct{ name, ignore, named, worktree string }{
		{"below a named worktree folder", "", ".worktrees", ".worktrees/topic"},
		{"below a volatile folder", "", "scratchpad/temp/run", "scratchpad/temp/run/feature"},
		{"in a named worktree", "/run/\n", "run/topic", "run/topic/tmp/inner"},
		{"in a folder with a quote in its name", "", ".cache/it's a \"run\"", ".cache/it's a \"run\"/feature"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, tc.ignore)
			writeTree(t, there, map[string]string{tc.named + "/notes.txt": "notes"})
			if tc.ignore != "" {
				peerWorktree(t, there, tc.named)
			}
			peerWorktree(t, there, tc.worktree)
			want := []string{tc.named + "/notes.txt"}
			if tc.ignore != "" {
				want = append(want, tc.named+"/w.txt")
			}
			for _, dry := range []bool{true, false} {
				res, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PullOnly, o.DryRun = true, dry }, tc.named)
				if err != nil {
					t.Fatalf("dry run %v: %v", dry, err)
				}
				got := slices.DeleteFunc(slices.Clone(res.Pulled), func(rel string) bool { return strings.HasSuffix(rel, "/") })
				if !slices.Equal(got, want) {
					t.Errorf("dry run %v: pulled %q, want %q", dry, got, want)
				}
			}
			if _, err := os.Lstat(filepath.Join(here, tc.worktree)); err == nil {
				t.Errorf("the worktree %s of the other Mac arrived", tc.worktree)
			}
		})
	}
}

// This Mac has a plain folder where the other Mac has a worktree that its status
// does not list. A push writes nothing into that worktree (#855).
func TestPeerSyncPathsNamedFolderScanKeepsAPushOutOfAPeerWorktree(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "")
	writeTree(t, here, map[string]string{".worktrees/notes.txt": "notes", ".worktrees/topic/w.txt": "newer", ".worktrees/topic/h.txt": "h"})
	peerWorktree(t, there, ".worktrees/topic")
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(there, ".worktrees/topic/w.txt"), old, old); err != nil {
		t.Fatal(err)
	}
	want := readTree(t, there)
	want[".worktrees/notes.txt"] = "notes"
	for _, dry := range []bool{true, false} {
		res, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PushOnly, o.DryRun = true, dry }, ".worktrees")
		if err != nil {
			t.Fatalf("dry run %v: %v", dry, err)
		}
		if !slices.Equal(res.Pushed, []string{".worktrees/notes.txt"}) {
			t.Errorf("dry run %v: pushed %q, want only .worktrees/notes.txt", dry, res.Pushed)
		}
	}
	wantTree(t, "the peer", readTree(t, there), want)
}

// longWorktree is a path whose rule is size bytes, without a closing slash. A
// bracket takes two bytes in a rule and one in the path, which keeps the path
// short enough for the disk.
func longWorktree(t *testing.T, size int) string {
	t.Helper()
	rel := "run/" + strings.Repeat("[", 255) + "/"
	left := size - len("/"+escapeRsyncPattern(rel))
	rel += strings.Repeat("[", left/2) + strings.Repeat("x", left%2)
	if got := len("/" + escapeRsyncPattern(rel)); got != size {
		t.Fatalf("the rule is %d bytes, want %d", got, size)
	}
	return rel
}

func TestPeerSyncPathsUnrelatedLongRule(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/other/\n")
	if err := SavePeerWorktrees(cfg.LocalPaths.WorktreesFile, []string{longWorktree(t, 1024)}); err != nil {
		t.Fatal(err)
	}
	writeTree(t, there, map[string]string{"other/a.txt": "plain"})
	if _, err := syncPaths(t, cfg, nil, "other"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(here, "other/a.txt")); err != nil || string(got) != "plain" {
		t.Errorf("named copy got %q, error %v", got, err)
	}
}

// rsync keeps a rule of 1023 bytes and drops one of 1024. The rule without the
// closing slash does the work, so a worktree with a rule of 1023 bytes stays out
// and the run goes on, whichever Mac has it (#855).
func TestPeerSyncPathsNamedFolderScanLeavesOutAWorktreeAtTheRuleLimit(t *testing.T) {
	deep := longWorktree(t, rsyncRuleLimit-1)
	for _, pull := range []bool{true, false} {
		t.Run(fmt.Sprintf("pull %v", pull), func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, "/run/\n")
			from, to := here, there
			if pull {
				from, to = there, here
			}
			writeTree(t, from, map[string]string{"run/a.txt": "a"})
			peerWorktree(t, from, deep)
			for _, dry := range []bool{true, false} {
				res, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.DryRun, o.PullOnly, o.PushOnly = dry, pull, !pull }, "run")
				if err != nil {
					t.Fatalf("dry run %v: %v", dry, err)
				}
				for _, rel := range append(res.Pulled, res.Pushed...) {
					if strings.HasSuffix(rel, "w.txt") {
						t.Errorf("dry run %v: a file of the worktree was copied", dry)
					}
				}
			}
			if _, err := os.Lstat(filepath.Join(to, "run/a.txt")); err != nil {
				t.Error(err)
			}
			if _, err := os.Lstat(filepath.Join(to, deep)); err == nil {
				t.Error("the worktree arrived")
			}
		})
	}
}

// A worktree that the other Mac lists in its status is checked like one that a
// scan found: rsync would drop its rule and copy it, so the run stops. Beside
// the named folder, or where the copy never goes, it stops nothing (#855).
func TestPeerSyncPathsNamedFolderScanRefusesAReportedWorktreeWhoseRuleRsyncDrops(t *testing.T) {
	report := func(t *testing.T, cfg *Config, here, there, rel string) {
		fakePeerStatus(t, there, fmt.Sprintf(
			`{"schemaVersion":%d,"kind":"peer","dotVersion":"9.9.9 (fake)","worktrees":[%q],"profile":{"configured":true,"owner":%q,"workspacePath":%q,"target":{"path":%q}}}`,
			PeerStatusSchemaVersion, rel, cfg.Owner, there, here))
	}
	// Both disks have plain folders. No scan can supply the rule if the
	// copy forgets the one list that reports it.
	for _, source := range []string{"status only", "stored only"} {
		t.Run(source, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, "/run/\n")
			deep := longWorktree(t, rsyncRuleLimit)
			writeTree(t, here, map[string]string{deep + "/a.txt": "a"})
			writeTree(t, there, map[string]string{deep + "/b.txt": "b"})
			if source == "status only" {
				report(t, cfg, here, there, deep)
			} else if err := SavePeerWorktrees(cfg.LocalPaths.WorktreesFile, []string{deep}); err != nil {
				t.Fatal(err)
			}
			wantNamedRefusal(t, cfg, here, there, "run", "1024 bytes", "rsync ignores a rule", "then retry")
		})
	}
	t.Run("in the named folder", func(t *testing.T) {
		cfg, here, there := peerPathsSandbox(t, "/run/\n")
		deep := longWorktree(t, rsyncRuleLimit)
		report(t, cfg, here, there, deep)
		writeTree(t, here, map[string]string{"run/a.txt": "a"})
		writeTree(t, there, map[string]string{"run/b.txt": "b"})
		peerWorktree(t, there, deep)
		wantNamedRefusal(t, cfg, here, there, "run", "1024 bytes", "rsync ignores a rule", "then retry")
	})
	for _, rel := range []string{"run/node_modules/" + strings.Repeat("[", 255) + "/" + strings.Repeat("[", 255), "other/" + strings.Repeat("[", 255) + "/" + strings.Repeat("[", 255)} {
		t.Run("in "+rel[:9], func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, "/run/\n")
			report(t, cfg, here, there, rel)
			writeTree(t, there, map[string]string{"run/b.txt": "b"})
			peerWorktree(t, there, rel)
			res, err := syncPaths(t, cfg, nil, "run")
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(res.Pulled, []string{"run/b.txt"}) {
				t.Errorf("pulled %q, want only run/b.txt", res.Pulled)
			}
		})
	}
}

// No rule can name a worktree with a line break. The other Mac follows no rule
// in its scan, so it also lists one that the copy never reaches (#855).
func TestPeerSyncPathsNamedFolderScanRefusesAPeerWorktreeWithALineBreak(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/run/\n")
	writeTree(t, there, map[string]string{"run/b.txt": "b"})
	peerWorktree(t, there, "run/node_modules/odd\nname")
	res, err := syncPaths(t, cfg, nil, "run")
	if err != nil {
		t.Fatalf("a worktree in a folder that the copy leaves out stopped the run: %v", err)
	}
	if !slices.Equal(res.Pulled, []string{"run/b.txt"}) {
		t.Errorf("pulled %q, want only run/b.txt", res.Pulled)
	}
	writeTree(t, here, map[string]string{"run/a.txt": "a"})
	peerWorktree(t, there, "run/odd\nname")
	wantNamedRefusal(t, cfg, here, there, "run", "line break", `"run/odd\nname"`, "rename it")
}

func TestPeerSyncPathsHiddenWorktreeInvalidUTF8(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/run/\n")
	bad := "run/bad-" + string([]byte{255})
	if err := os.MkdirAll(filepath.Join(there, bad), 0o755); err != nil {
		if errors.Is(err, syscall.EILSEQ) || errors.Is(err, syscall.EINVAL) {
			t.Skip("filesystem rejects invalid UTF-8 names")
		}
		t.Fatal(err)
	}
	peerWorktree(t, there, bad)
	named := "run/bad-�/new.txt"
	writeTree(t, here, map[string]string{named: "new", bad + "/file": "other"})
	before := readTree(t, there)
	for _, name := range []string{named, bad + "/file"} {
		_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PushOnly = true }, name)
		wantWords(t, "unrepresentable name", err, "UTF-8", "rename")
	}
	wantTree(t, "the peer", readTree(t, there), before)
}

func TestPeerSyncPathsNamedFolderScanInvalidUTF8(t *testing.T) {
	for _, tc := range []struct {
		parent string
		failed bool
	}{
		{"run/.cache/deep", false},
		{"run/.cache", true},
		{"run/visible", false},
		{"run", true},
	} {
		t.Run(tc.parent, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, "/run/\n/run/.cache/\n")
			writeTree(t, there, map[string]string{"run/file.txt": "plain"})
			bad := tc.parent + "/bad-" + string([]byte{255}) + "/nested"
			dir := filepath.Join(there, bad)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				if errors.Is(err, syscall.EILSEQ) || errors.Is(err, syscall.EINVAL) {
					t.Skip("filesystem rejects invalid UTF-8 names")
				}
				t.Fatal(err)
			}
			if tc.failed {
				if err := os.Symlink(".git", filepath.Join(dir, ".git")); err != nil {
					t.Fatal(err)
				}
				reportScan(t, cfg, here, there, "unscannedWorktreeDirs", bad)
			} else {
				peerWorktree(t, there, bad)
				reportWorktrees(t, cfg, here, there, bad)
			}
			scan, err := DetectNamedPeerWorktrees(there, `["run"]`)
			if err != nil || len(scan.NamedFolderWorktrees) != 0 || !slices.Equal(scan.NamedFolderUnscannedDirs, []string{tc.parent}) {
				t.Fatalf("want only %q unscanned, got %+v, %v", tc.parent, scan, err)
			}
			if !strings.HasPrefix(tc.parent, "run/.cache") {
				writeTree(t, here, map[string]string{"run/local.txt": "local"})
				wantNamedRefusal(t, cfg, here, there, "run", tc.parent, "UTF-8", "rename")
				return
			}
			res, err := syncPaths(t, cfg, nil, "run")
			if err != nil || !slices.Equal(res.Pulled, []string{"run/file.txt"}) {
				t.Fatalf("want just the plain file, got %+v, %v", res, err)
			}
		})
	}
}

func TestPeerSyncPathsNamedFolderScanReportsCause(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/run/\n")
	writeTree(t, here, map[string]string{"run/local.txt": "local"})
	writeTree(t, there, map[string]string{"run/loop/peer.txt": "peer"})
	if err := os.Symlink(".git", filepath.Join(there, "run/loop/.git")); err != nil {
		t.Fatal(err)
	}
	// The regular status can name the same folder without the cause.
	peerCouldNotJudge(t, cfg, here, there, "run/loop")
	for _, dry := range []bool{true, false} {
		_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.DryRun = dry }, "run")
		wantWords(t, "self-link", err, "run/loop/.git", "repair that path", "on the other Mac")
		if err != nil && strings.Contains(err.Error(), "chmod") {
			t.Errorf("a link loop is not a permission problem: %v", err)
		}
	}
}

func TestPeerSyncPathsNamedFolderScanMissingCause(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/run/\n")
	writeTree(t, there, map[string]string{"run/unknown/file": "peer"})
	installFakePeerSSH(t, fmt.Sprintf(
		`{"schemaVersion":%d,"kind":"peer","dotVersion":"9.9.9 (fake)","namedSpellingWorktrees":[],"namedFoldersScanned":["run"],"namedFolderUnscannedDirs":["run/unknown"],"profile":{"configured":true,"owner":%q,"workspacePath":%q,"target":{"path":%q}}}`,
		PeerStatusSchemaVersion, cfg.Owner, there, here))
	_, err := syncPaths(t, cfg, nil, "run")
	wantWords(t, "missing cause", err, "run/unknown", "dot update", "on the other Mac")
	if err != nil && strings.Contains(err.Error(), "chmod") {
		t.Errorf("no permission failure was reported: %v", err)
	}
}

// A folder of the other Mac that could hide a worktree stops the run before the
// first transfer, unless the copy leaves it out anyway (#855).
func TestPeerSyncPathsNamedFolderScanStopsAtAPeerFolderItCannotRead(t *testing.T) {
	for _, tc := range []struct {
		name, dir, advice string
		arrange           func(t *testing.T, cfg *Config, here, there string)
		carried           bool
	}{
		{"a closed folder", "run/private", "chmod u+rx", func(t *testing.T, _ *Config, _, there string) {
			unreadableDir(t, filepath.Join(there, "run/private"))
		}, true},
		{"a worktree whose .git file is closed", "run/feature", "chmod u+r)", func(t *testing.T, _ *Config, _, there string) {
			writeTree(t, there, map[string]string{"run/feature/w.txt": "w"})
			unjudgedWorktree(t, filepath.Join(there, "run/feature"))
		}, true},
		{"a folder of its status scan", "run/private", "dot peer status --json", func(t *testing.T, cfg *Config, here, there string) {
			writeTree(t, there, map[string]string{"run/private/p.txt": "p"})
			peerCouldNotJudge(t, cfg, here, there, "run/private")
		}, true},
		{"a closed folder that a rule leaves out", "", "", func(t *testing.T, _ *Config, _, there string) {
			unreadableDir(t, filepath.Join(there, "run/node_modules/closed"))
		}, false},
		{"a closed folder where this Mac has a worktree", "", "", func(t *testing.T, _ *Config, here, there string) {
			peerWorktree(t, here, "run/feature")
			unreadableDir(t, filepath.Join(there, "run/feature/closed"))
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, here, there := peerPathsSandbox(t, "/run/\n")
			writeTree(t, here, map[string]string{"run/a.txt": "a", "run/private/topic/h.txt": "h"})
			writeTree(t, there, map[string]string{"run/b.txt": "b"})
			tc.arrange(t, cfg, here, there)
			if !tc.carried {
				if _, err := syncPaths(t, cfg, nil, "run"); err != nil {
					t.Fatalf("a folder that the copy leaves out stopped the run: %v", err)
				}
				return
			}
			for _, dry := range []bool{true, false} {
				for _, pull := range []bool{true, false} {
					_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.DryRun, o.PullOnly, o.PushOnly = dry, pull, !pull }, "run")
					if err == nil {
						t.Errorf("dry run %v, pull %v: not refused", dry, pull)
						continue
					}
					for _, word := range []string{tc.dir, "on the other Mac", tc.advice, "then retry"} {
						if !strings.Contains(err.Error(), word) {
							t.Errorf("dry run %v, pull %v: %v; want %q in it", dry, pull, err, word)
						}
					}
				}
			}
			for _, path := range []string{filepath.Join(here, "run/b.txt"), filepath.Join(there, "run/a.txt")} {
				if _, err := os.Lstat(path); err == nil {
					t.Errorf("the refused run copied %s", path)
				}
			}
		})
	}
}

// A peer that only checks the exact spelling cannot rule out a worktree
// above a named file either (#878).
func TestPeerSyncPathsNamedFolderScanNeedsTheOtherDotToKnowIt(t *testing.T) {
	cfg, here, there := peerPathsSandbox(t, "/run/\n")
	writeTree(t, here, map[string]string{"run/a.txt": "a"})
	writeTree(t, there, map[string]string{"run/b.txt": "b"})
	for _, reply := range []string{"", `"namedFoldersScanned":["run"],`, `"namedFoldersScanned":["run"],"namedSpellingWorktrees":null,`} {
		installFakePeerSSH(t, fmt.Sprintf(
			`{"schemaVersion":%d,"kind":"peer","dotVersion":"2.0.0 (old)",%s"profile":{"configured":true,"owner":%q,"workspacePath":%q,"target":{"path":%q}}}`,
			PeerStatusSchemaVersion, reply, cfg.Owner, there, here))
		for _, name := range []string{"run", "run/b.txt"} {
			_, err := syncPaths(t, cfg, func(o *PeerSyncOptions) { o.PullOnly = true }, name)
			wantWords(t, "older peer", err, name, "on the other Mac", "dot update", "then retry")
			if _, err := os.Lstat(filepath.Join(here, "run/b.txt")); !os.IsNotExist(err) {
				t.Fatal("copied before checking the other dot")
			}
		}
	}
}

package syncer

import (
	"context"
	"errors"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// An allow rule only lifts the secret deny list; the exclusions before it still
// win, and the peer store has one more of them (#829).
func TestFilterReport_AllowRuleIsAnExceptionToTheDenyList(t *testing.T) {
	f := newIntakeFixture(t)
	f.cfg.AllowPatterns = []string{"/notes/.env"}
	for _, tc := range []struct {
		profile  string
		wantPeer bool
	}{{DefaultProfile, false}, {PeerProfile, true}} {
		f.cfg.Profile = tc.profile
		layers, err := FilterReport(f.cfg)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(layers, func(l FilterLayer) bool { return strings.HasPrefix(l.Name, "3. allow.txt") })
		if i < 0 {
			t.Fatal("the report has no allow layer")
		}
		got := layers[i].Detail[0]
		for _, want := range []string{"1 exception(s) to the secret deny list (layer 4)", "can sync", "unless layer 1 excludes them", "layer 2", "does not reach into an excluded directory"} {
			if !strings.Contains(got, want) {
				t.Errorf("%s: allow layer = %q, want %q in it", tc.profile, got, want)
			}
		}
		if strings.Contains(got, "local mirror push") == tc.wantPeer {
			t.Errorf("%s: allow layer = %q; only the mirror drops names by their ending", tc.profile, got)
		}
		for _, peerOnly := range []string{"linked worktree", "peer cache"} {
			if strings.Contains(got, peerOnly) != tc.wantPeer {
				t.Errorf("%s: allow layer = %q, names %s = %v, want %v", tc.profile, got, peerOnly, !tc.wantPeer, tc.wantPeer)
			}
		}
	}
}

// A missing exclude.txt or ignore.txt is named before the inventory, in both
// kinds of preview. An empty file is not a missing one.
func TestPeerPreview_NamesAMissingFilterFile(t *testing.T) {
	for _, missing := range []string{"exclude.txt", "ignore.txt"} {
		t.Run(missing, func(t *testing.T) {
			cfg, _, _ := driveMetadataPeers(t, nil)
			realRsync, err := osexec.LookPath(cfg.rsyncBin())
			if err != nil {
				t.Fatal(err)
			}
			bin, calls := t.TempDir(), filepath.Join(t.TempDir(), "calls")
			writeStub(t, filepath.Join(bin, "rsync"), "#!/bin/sh\ncase \"$*\" in *--version*) ;; *) echo \"$*\" >>"+shellQuote(calls)+";; esac\nexec "+shellQuote(realRsync)+" \"$@\"\n")
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			store := t.TempDir()
			cfg.ExcludesFile, cfg.IgnoreFile = filepath.Join(store, "exclude.txt"), filepath.Join(store, "ignore.txt")
			for _, path := range []string{cfg.ExcludesFile, cfg.IgnoreFile} {
				if err := os.WriteFile(path, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			previews := map[string]func() error{
				"peer diff": func() error {
					_, err := PeerDiff(context.Background(), PeerDiffOptions{Config: cfg, Probe: peerScheduleRunner(false)})
					return err
				},
				"peer sync --dry-run": func() error {
					_, err := PeerSync(context.Background(), PeerSyncOptions{Config: cfg, Runner: peerScheduleRunner(true), Probe: peerScheduleRunner(false), SkipHome: true, DryRun: true})
					return err
				},
			}
			for name, run := range previews {
				if err := run(); err != nil {
					t.Fatalf("%s with both files empty: %v", name, err)
				}
			}
			if _, err := os.Stat(calls); err != nil {
				t.Fatalf("the previews ran no recorded inventory: %v", err)
			}
			_ = os.Remove(calls)
			gone := filepath.Join(store, missing)
			if err := os.Remove(gone); err != nil {
				t.Fatal(err)
			}
			// The lost rules may have covered a directory the walk cannot read.
			locked := filepath.Join(cfg.LocalPaths.WorkspaceRoot, "locked")
			if err := os.Mkdir(locked, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
			for name, run := range previews {
				err := run()
				if err == nil {
					t.Fatalf("%s accepted a store without %s", name, missing)
				}
				if want := "filter file " + gone + " is missing; restore it"; !strings.Contains(err.Error(), want) {
					t.Errorf("%s: %v\nwant %q", name, err, want)
				}
				// The command exits 1, not with a status of rsync.
				var coded interface{ ExitCode() int }
				if errors.As(err, &coded) {
					t.Errorf("%s: exit status %d, want the general 1", name, coded.ExitCode())
				}
			}
			if ran, err := os.ReadFile(calls); err == nil {
				t.Errorf("an inventory ran without %s:\n%s", missing, ran)
			}
			if _, err := os.Lstat(gone); !os.IsNotExist(err) {
				t.Errorf("a preview wrote %s (stat err: %v)", gone, err)
			}
		})
	}
}

// The preview cannot write the workspace .gitignore back, so it plans a deletion
// that a real run does not perform. The item says so, and only that item.
func TestPeerDiff_GitignoreDeletionSaysTheFileComesBack(t *testing.T) {
	cfg, local, peer := driveMetadataPeers(t, nil)
	baseline, err := LoadBaselineManifest(cfg.LocalPaths.BaselineFile)
	if err != nil {
		t.Fatal(err)
	}
	gone := []string{".gitignore", "notes/.gitignore", "gone.md"}
	for _, rel := range gone {
		writeDriveFile(t, peer, rel, "node_modules/\n")
		if err := os.Chtimes(filepath.Join(peer, rel), peerHomeFixedTime, peerHomeFixedTime); err != nil {
			t.Fatal(err)
		}
		baseline[rel] = peerHomeFP(t, peer, rel)
	}
	if err := SaveBaselineManifest(cfg.LocalPaths.BaselineFile, baseline); err != nil {
		t.Fatal(err)
	}
	if err := markPeerBaselineTarget(cfg); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(local, ".gitignore"))
	plan := func() *PeerDiffResult {
		t.Helper()
		res, err := PeerDiff(context.Background(), PeerDiffOptions{Config: cfg, Probe: peerScheduleRunner(false), Itemize: true})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	res := plan()
	for _, rel := range gone {
		i := slices.IndexFunc(res.Items.Items, func(it PeerPlanItem) bool { return it.Path == rel && it.Action == "delete" })
		if i < 0 {
			t.Fatalf("no deletion of %s in %q", rel, planKeys(res.Items))
		}
		warning, reason := res.Items.Items[i].Warning, res.Items.Items[i].Reason
		if strings.Contains(reason, "a real sync writes") != (rel == ".gitignore") {
			t.Errorf("%s: reason = %q", rel, reason)
		}
		if rel == ".gitignore" && !strings.Contains(warning, "writes the workspace .gitignore again") {
			t.Errorf("%s: warning = %q", rel, warning)
		} else if rel != ".gitignore" && warning != "" {
			t.Errorf("%s: warning = %q, want none", rel, warning)
		}
	}
	if got := res.Items.Deletes[PlanScopeWorkspace].Out; got != len(gone) {
		t.Errorf("deletions out = %d, want %d: the warning must not change the count", got, len(gone))
	}
	if _, err := os.Lstat(filepath.Join(local, ".gitignore")); !os.IsNotExist(err) {
		t.Fatalf("peer diff wrote .gitignore (stat err: %v)", err)
	}

	// What the warning promises: a real run lays the store out first.
	if err := EnsureLocalLayout(cfg.LocalPaths); err != nil {
		t.Fatal(err)
	}
	after := plan().Plan
	if !slices.Contains(after.Push, ".gitignore") || slices.Contains(after.DeleteRemote, ".gitignore") {
		t.Errorf("after the layout: push %q, delete on the peer %q; want .gitignore pushed", after.Push, after.DeleteRemote)
	}
}

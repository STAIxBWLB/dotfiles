package syncer

import (
	"context"
	"errors"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// An allow rule only lifts the secret deny list; the exclusions before it still
// win, in both stores (#829).
func TestFilterReport_AllowRuleIsAnExceptionToTheDenyList(t *testing.T) {
	f := newIntakeFixture(t)
	f.cfg.AllowPatterns = []string{"/notes/.env"}
	for _, profile := range []string{DefaultProfile, PeerProfile} {
		f.cfg.Profile = profile
		layers, err := FilterReport(f.cfg)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(layers, func(l FilterLayer) bool { return strings.HasPrefix(l.Name, "3. allow.txt") })
		if i < 0 {
			t.Fatal("the report has no allow layer")
		}
		got := layers[i].Detail[0]
		for _, want := range []string{"1 exception(s) to the secret deny list (layer 4)", "can sync", "unless layer 1 excludes them or another exclusion wins first", "not the files that will sync"} {
			if !strings.Contains(got, want) {
				t.Errorf("%s: allow layer = %q, want %q in it", profile, got, want)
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

// Restoring one file with `dot sync filters set` writes a default for the
// other, so the first refusal names both (#837).
func TestPeerPreview_NamesBothMissingFilterFiles(t *testing.T) {
	cfg, _, _ := driveMetadataPeers(t, nil)
	store := t.TempDir()
	cfg.ExcludesFile, cfg.IgnoreFile = filepath.Join(store, "exclude.txt"), filepath.Join(store, "ignore.txt")
	_, diffErr := PeerDiff(context.Background(), PeerDiffOptions{Config: cfg, Probe: peerScheduleRunner(false)})
	_, syncErr := PeerSync(context.Background(), PeerSyncOptions{Config: cfg, Runner: peerScheduleRunner(true), Probe: peerScheduleRunner(false), SkipHome: true, DryRun: true})
	for name, err := range map[string]error{"peer diff": diffErr, "peer sync --dry-run": syncErr} {
		if err == nil {
			t.Fatalf("%s accepted a store without filter files", name)
		}
		for _, want := range []string{cfg.ExcludesFile, cfg.IgnoreFile, "are missing; restore both"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v\nwant %q", name, err, want)
			}
		}
	}

	// A file that cannot be read does not hide the missing one.
	if err := os.Mkdir(cfg.IgnoreFile, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := PeerDiff(context.Background(), PeerDiffOptions{Config: cfg, Probe: peerScheduleRunner(false)})
	if err == nil || !strings.Contains(err.Error(), cfg.ExcludesFile+" is missing") || !strings.Contains(err.Error(), cfg.IgnoreFile) {
		t.Errorf("one missing, one unreadable: %v", err)
	}
}

// The Mac that runs a sync writes its lost workspace .gitignore back first, so
// a planned deletion may not happen. The item says so in both directions, and
// only that item.
func TestPeerDiff_GitignoreDeletionSaysTheFileComesBack(t *testing.T) {
	for _, lostHere := range []bool{true, false} {
		t.Run(fmt.Sprintf("lostHere=%v", lostHere), func(t *testing.T) {
			cfg, local, peer := driveMetadataPeers(t, nil)
			lost, kept := peer, local
			if lostHere {
				lost, kept = local, peer
			}
			baseline, err := LoadBaselineManifest(cfg.LocalPaths.BaselineFile)
			if err != nil {
				t.Fatal(err)
			}
			gone := []string{".gitignore", "notes/.gitignore", "gone.md"}
			for _, rel := range gone {
				writeDriveFile(t, kept, rel, "node_modules/\n")
				if err := os.Chtimes(filepath.Join(kept, rel), peerHomeFixedTime, peerHomeFixedTime); err != nil {
					t.Fatal(err)
				}
				baseline[rel] = peerHomeFP(t, kept, rel)
			}
			if err := SaveBaselineManifest(cfg.LocalPaths.BaselineFile, baseline); err != nil {
				t.Fatal(err)
			}
			if err := markPeerBaselineTarget(cfg); err != nil {
				t.Fatal(err)
			}
			_ = os.Remove(filepath.Join(lost, ".gitignore"))
			// A diff also runs on the Mac that does not own the sync.
			cfg.Owner = "the-other-mac"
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
				if strings.Contains(reason, "if the Mac that lost the file runs the sync, it can send a new file instead") != (rel == ".gitignore") {
					t.Errorf("%s: reason = %q", rel, reason)
				}
				if rel == ".gitignore" && (!strings.Contains(warning, "it can send that new file, which can replace the other copy") || !strings.Contains(warning, "this deletion can happen") || !strings.Contains(warning, "Restore .gitignore on the Mac that lost it")) {
					t.Errorf("%s: warning = %q", rel, warning)
				} else if rel != ".gitignore" && warning != "" {
					t.Errorf("%s: warning = %q, want none", rel, warning)
				}
			}
			d := res.Items.Deletes[PlanScopeWorkspace]
			if got := d.In + d.Out; got != len(gone) || (d.Out == 0) == lostHere {
				t.Errorf("deletions = %+v, want %d in one direction: the warning must not change the count", d, len(gone))
			}
			if _, err := os.Lstat(filepath.Join(lost, ".gitignore")); !os.IsNotExist(err) {
				t.Fatalf("peer diff wrote .gitignore (stat err: %v)", err)
			}

			// What the warning promises: a real run on the Mac that lost the
			// file lays its store out first, and the new file wins.
			if err := EnsureLocalLayout(ResolveLocalPathsForProfile(lost, PeerProfile)); err != nil {
				t.Fatal(err)
			}
			after := plan().Plan
			sent, deleted := after.Pull, after.DeleteLocal
			if lostHere {
				sent, deleted = after.Push, after.DeleteRemote
			}
			if !slices.Contains(sent, ".gitignore") || slices.Contains(deleted, ".gitignore") {
				t.Errorf("after the layout: sent %q, deleted %q; want .gitignore sent", sent, deleted)
			}
		})
	}
}

// A filter file that cannot be read is named with what to check. A refused rule
// keeps its own advice.
func TestPeerPreview_UnreadableFilterFileSaysWhatToCheck(t *testing.T) {
	cfg, _, _ := driveMetadataPeers(t, nil)
	store := t.TempDir()
	cfg.ExcludesFile, cfg.IgnoreFile = filepath.Join(store, "exclude.txt"), filepath.Join(store, "ignore.txt")
	if err := os.WriteFile(cfg.ExcludesFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	diff := func() string {
		t.Helper()
		_, err := PeerDiff(context.Background(), PeerDiffOptions{Config: cfg, Probe: peerScheduleRunner(false)})
		if err == nil {
			t.Fatal("peer diff accepted the filter file")
		}
		return err.Error()
	}
	const advice = "a file this user can read"

	// A directory fails to read for every user, root included.
	if err := os.Mkdir(cfg.IgnoreFile, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := diff(); !strings.Contains(got, cfg.IgnoreFile) || !strings.Contains(got, advice) {
		t.Errorf("unreadable file: %q, want its path and %q", got, advice)
	}
	if err := os.Remove(cfg.IgnoreFile); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.IgnoreFile, []byte("/a/ \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := diff(); !strings.Contains(got, "remove it") || strings.Contains(got, advice) {
		t.Errorf("refused rule: %q, want only the advice for the rule", got)
	}
}

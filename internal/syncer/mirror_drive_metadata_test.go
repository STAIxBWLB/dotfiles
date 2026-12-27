package syncer

import (
	"context"
	"io/fs"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/config"
	"github.com/STAIxBWLB/dotfiles/internal/template"
)

// driveMetadataTree lists the files below root, without the sync store, the
// backups and the .gitignore dot writes.
func driveMetadataTree(t *testing.T, root string) []string {
	t.Helper()
	got := []string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == ".dotfiles" || d.Name() == ".sync-conflicts" {
			return filepath.SkipDir
		}
		if !d.IsDir() && d.Name() != ".gitignore" {
			rel, _ := filepath.Rel(root, path)
			got = append(got, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// driveMetadataClients are the rsync clients a mirror run can use here.
func driveMetadataClients(t *testing.T) map[string]string {
	t.Helper()
	clients := map[string]string{}
	if modern, _, err := LocalRsyncPath(context.Background(), peerScheduleRunner(false)); err == nil {
		clients["rsync 3.x"] = modern
	}
	if out, err := osexec.Command("/usr/bin/rsync", "--version").CombinedOutput(); err == nil && strings.Contains(string(out), "openrsync") {
		clients["openrsync"] = "/usr/bin/rsync"
	}
	if len(clients) == 0 {
		t.Skip("no rsync to run")
	}
	return clients
}

// useOnlyRsync makes the run fail, not pick another client, when the rules need
// more than the given one can read.
func useOnlyRsync(t *testing.T, f *intakeFixture, client string) {
	t.Helper()
	f.cfg.RsyncPath = client
	withLocalRsyncCandidates(t, client)
}

// driveMetadataFixture allows Drive names: files and directories, some in other
// letter case. It returns the files to write and those that may move.
func driveMetadataFixture(t *testing.T, client string) (f *intakeFixture, files, moves []string) {
	t.Helper()
	f = newIntakeFixture(t)
	useOnlyRsync(t, f, client)
	drive := []string{"notes/board.gjam", "notes/plan.GDoc", "notes/map.GMap", "notes/dir.gsheet/export.pdf", "notes/atlas.gMAP/legend.pdf"}
	f.cfg.AllowPatterns = []string{"/notes/dir.gsheet/", "/notes/atlas.gMAP/"}
	for _, rel := range drive {
		f.cfg.AllowPatterns = append(f.cfg.AllowPatterns, "/"+rel)
	}
	moves = []string{"notes/a.md", "notes/gdoc", "notes/x.gdoc.md"}
	return f, append(drive, moves...), moves
}

// An allow rule does not make a push send a Drive metadata file its preview
// leaves out (#819).
func TestMirrorPush_AllowedDriveMetadataStaysHere(t *testing.T) {
	for name, client := range driveMetadataClients(t) {
		t.Run(name, func(t *testing.T) {
			f, files, moves := driveMetadataFixture(t, client)
			f.cfg.Propagation.Delete = false // one rsync over the whole tree
			for _, rel := range files {
				f.writeLocal(rel, "local")
			}
			plan, err := PlanPush(f.cfg)
			if err != nil {
				t.Fatal(err)
			}
			if want := append([]string{".gitignore"}, moves...); !slices.Equal(plan.Creates, want) {
				t.Errorf("preview creates %v, want %v", plan.Creates, want)
			}
			if err := Push(context.Background(), f.runner, f.cfg, false); err != nil {
				t.Fatal(err)
			}
			if got := driveMetadataTree(t, f.mirror); !slices.Equal(got, moves) {
				t.Errorf("the mirror got %v, want %v", got, moves)
			}
		})
	}
}

// Nor does it bring one in with a fetch, asked for by name or not.
func TestFetch_AllowedDriveMetadataStaysThere(t *testing.T) {
	for name, client := range driveMetadataClients(t) {
		t.Run(name, func(t *testing.T) {
			f, files, moves := driveMetadataFixture(t, client)
			for _, rel := range files {
				f.writeMirror(rel, "mirror")
			}
			res, err := Fetch(context.Background(), f.runner, f.cfg, []string{"notes", "notes/board.gjam"}, false)
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{"notes/board.gjam"}; !slices.Equal(res.Excluded, want) {
				t.Errorf("reported as excluded: %v, want %v", res.Excluded, want)
			}
			if got := driveMetadataTree(t, f.local); !slices.Equal(got, moves) {
				t.Errorf("the workspace got %v, want %v", got, moves)
			}
		})
	}
}

// Nor with the plain pull an SSH target gets.
func TestPullCommand_AllowedDriveMetadataStaysThere(t *testing.T) {
	for name, client := range driveMetadataClients(t) {
		t.Run(name, func(t *testing.T) {
			f, files, moves := driveMetadataFixture(t, client)
			for _, rel := range files {
				f.writeMirror(rel, "mirror")
			}
			// Runs the remote command here, with the same client.
			bin := t.TempDir()
			writeStub(t, filepath.Join(bin, "ssh"), "#!/bin/sh\nshift 2\nexec '"+client+"' \"$@\"\n")
			t.Setenv("PATH", bin+":/usr/bin:/bin")
			f.cfg.Target = Target{Kind: TargetSSH, Host: "mirror", Path: f.mirror}
			res, err := PullCommand(context.Background(), PullCommandOptions{Config: f.cfg, Runner: f.runner, State: &config.UserState{}})
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome != PullCompleteDirect {
				t.Errorf("outcome %v (%v), want the direct pull", res.Outcome, res.LockErr)
			}
			if got := driveMetadataTree(t, f.local); !slices.Equal(got, moves) {
				t.Errorf("the workspace got %v, want %v", got, moves)
			}
		})
	}
}

// Every extension the shipped excludes list as Google's own is in the fixed set.
func TestDriveMetadata_CoversShippedExcludes(t *testing.T) {
	shipped, err := template.NewEngine().ReadStatic(excludesTemplatePath)
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(shipped), "# Google Docs native")
	section, _, _ = strings.Cut(section, "\n\n")
	patterns := strings.Split(section, "\n")[1:]
	if len(patterns) == 0 {
		t.Fatal("excludes.txt has no Google Docs section")
	}
	for _, pattern := range patterns {
		if !slices.Contains(driveMetadataPatterns(), pattern) {
			t.Errorf("excludes.txt lists %s, the fixed set does not", pattern)
		}
	}
}

// A volume that ignores letter case takes the long s for an s and the Kelvin
// sign for a k, so the first names are the plain extensions there. The dotted
// capital I of the last one is no i to it.
var (
	foldedDriveNames = []string{"notes/budget.gſheet", "notes/deck.GSLIDEſ", "notes/map.gmaplin\u212a", "notes/site.gſite/export.pdf"}
	otherSiteName    = "notes/test.gSİte"
)

// The preview and rsync read odd letters in an extension the same way (#823).
func TestMirrorPush_FoldedDriveNamesStayHere(t *testing.T) {
	for name, client := range driveMetadataClients(t) {
		t.Run(name, func(t *testing.T) {
			f := newIntakeFixture(t)
			useOnlyRsync(t, f, client)
			f.cfg.Propagation.Delete = false
			f.cfg.AllowPatterns = append([]string{"/notes/site.gſite/"}, foldedDriveNames...)
			moves := []string{"notes/a.md", "notes/gſheet"}
			for _, rel := range append(slices.Clone(moves), foldedDriveNames...) {
				f.writeLocal(rel, "local")
			}
			plan, err := PlanPush(f.cfg)
			if err != nil {
				t.Fatal(err)
			}
			if want := append([]string{".gitignore"}, moves...); !slices.Equal(plan.Creates, want) {
				t.Errorf("preview creates %q, want %q", plan.Creates, want)
			}
			if err := Push(context.Background(), f.runner, f.cfg, false); err != nil {
				t.Fatal(err)
			}
			if got := driveMetadataTree(t, f.mirror); !slices.Equal(got, moves) {
				t.Errorf("the mirror got %q, want %q", got, moves)
			}
		})
	}
}

// A push that deletes removes what its preview names, and no Drive name.
func TestMirrorPush_DeletesNoFoldedDriveName(t *testing.T) {
	f := newIntakeFixture(t)
	useOnlyRsync(t, f, requirePeerRsync(t))
	f.cfg.Propagation.Delete = true
	f.writeLocal("notes/a.md", "same")
	gone := []string{"notes/gone.md", otherSiteName}
	stays := append([]string{"notes/plain.gsheet"}, foldedDriveNames...)
	baseline := map[string]Fingerprint{}
	for _, rel := range append(slices.Clone(gone), stays...) {
		f.writeMirror(rel, "mirror")
		fp, err := FingerprintFile(filepath.Join(f.mirror, rel), FingerprintStrict)
		if err != nil {
			t.Fatal(err)
		}
		baseline[rel] = fp
	}
	if err := SaveBaselineManifest(f.cfg.LocalPaths.BaselineFile, baseline); err != nil {
		t.Fatal(err)
	}
	plan, err := PlanPush(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(plan.Deletes, gone) || len(plan.Conflicts) != 0 {
		t.Errorf("preview deletes %q with conflicts %v, want %q and none", plan.Deletes, plan.Conflicts, gone)
	}
	if err := Push(context.Background(), f.runner, f.cfg, false); err != nil {
		t.Fatal(err)
	}
	want := append([]string{"notes/a.md"}, stays...)
	slices.Sort(want)
	got := driveMetadataTree(t, f.mirror)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("the mirror holds %q, want %q", got, want)
	}
}

// The filter report names the rule that beats an allow rule here.
func TestFilterReport_NamesDriveMetadata(t *testing.T) {
	f := newIntakeFixture(t)
	layers, err := FilterReport(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if first := strings.Join(layers[0].Detail, "\n"); !strings.Contains(first, "*.gjam") {
		t.Errorf("the always-on layer does not name *.gjam:\n%s", first)
	}
}

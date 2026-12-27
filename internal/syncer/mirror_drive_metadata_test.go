package syncer

import (
	"context"
	"io/fs"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// driveMetadataTree lists the files below root, without the sync store and the
// .gitignore dot writes for it.
func driveMetadataTree(t *testing.T, root string) []string {
	t.Helper()
	got := []string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == ".dotfiles" {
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
	clients := map[string]string{"rsync 3.x": requirePeerRsync(t)}
	if out, err := osexec.Command("/usr/bin/rsync", "--version").CombinedOutput(); err == nil && strings.Contains(string(out), "openrsync") {
		clients["openrsync"] = "/usr/bin/rsync"
	}
	return clients
}

// driveMetadataFixture allows three Drive names: a file, one in other letter
// case, and a directory. It returns the files to write and those that may move.
func driveMetadataFixture(t *testing.T, client string) (f *intakeFixture, files, moves []string) {
	t.Helper()
	f = newIntakeFixture(t)
	f.cfg.RsyncPath = client
	f.cfg.AllowPatterns = []string{"/notes/board.gjam", "/notes/plan.GDoc", "/notes/dir.gsheet/", "/notes/dir.gsheet/**"}
	moves = []string{"notes/a.md", "notes/gdoc", "notes/x.gdoc.md"}
	return f, append([]string{"notes/board.gjam", "notes/plan.GDoc", "notes/dir.gsheet/export.pdf"}, moves...), moves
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

package syncer

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A volume that ignores letter case takes the long s for an s and the Kelvin
// sign for a k, so these name the same files as the plain extensions (#823).
var foldedDriveNames = []string{"notes/budget.gſheet", "notes/deck.GSLIDEſ", "notes/map.gmaplin\u212a", "notes/site.gſite/export.pdf"}

func TestMirrorPush_FoldedDriveNamesStayHere(t *testing.T) {
	for name, client := range driveMetadataClients(t) {
		t.Run(name, func(t *testing.T) {
			f := newIntakeFixture(t)
			f.cfg.RsyncPath = client
			f.cfg.Propagation.Delete = false
			f.cfg.AllowPatterns = []string{"/notes/**"}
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

// driveMetadataPeers returns a peer pair whose baseline holds four unchanged
// files, which keep the plan clear of the probable-reset refusal, and extra.
func driveMetadataPeers(t *testing.T, extra map[string]Fingerprint) (cfg *Config, local, peer string) {
	t.Helper()
	cfg, paths, _, _ := peerHomeTrackedFixture(t, "mem\n")
	local, peer = strings.TrimRight(cfg.LocalPath, "/"), cfg.Target.Path
	baseline := map[string]Fingerprint{}
	for _, rel := range []string{"a.md", "b.md", "c.md", "d.md"} {
		for _, root := range []string{local, peer} {
			writeDriveFile(t, root, rel, "same")
			if err := os.Chtimes(filepath.Join(root, rel), peerHomeFixedTime, peerHomeFixedTime); err != nil {
				t.Fatal(err)
			}
		}
		baseline[rel] = peerHomeFP(t, local, rel)
	}
	for rel, fp := range extra {
		baseline[rel] = fp
	}
	if err := SaveBaselineManifest(paths.BaselineFile, baseline); err != nil {
		t.Fatal(err)
	}
	if err := markPeerBaselineTarget(cfg); err != nil {
		t.Fatal(err)
	}
	return cfg, local, peer
}

func writeDriveFile(t *testing.T, root, rel, body string) {
	t.Helper()
	abs := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func driveMetadataPeerPlan(t *testing.T, cfg *Config) []string {
	t.Helper()
	res, err := PeerSync(context.Background(), PeerSyncOptions{Config: cfg, Runner: peerScheduleRunner(false), Probe: peerScheduleRunner(false), SkipHome: true, Itemize: true})
	if err != nil {
		t.Fatal(err)
	}
	return planKeys(res.Plan)
}

func TestPeerSync_LeavesFoldedDriveNamesAlone(t *testing.T) {
	cfg, local, peer := driveMetadataPeers(t, nil)
	writeDriveFile(t, local, "notes/budget.gsheet", "local copy")
	writeDriveFile(t, peer, "notes/budget.gſheet", "peer")
	if got := driveMetadataPeerPlan(t, cfg); len(got) != 0 {
		t.Errorf("plan = %q, want nothing", got)
	}
	if body, err := os.ReadFile(filepath.Join(local, "notes/budget.gsheet")); err != nil || string(body) != "local copy" {
		t.Errorf("the local file = %q, %v, want it unchanged", body, err)
	}
}

// An old baseline key below a Drive-named directory does not stop the pass when
// a file has taken the place of that directory (#823).
func TestPeerSync_IgnoresOldBaselineBelowDriveName(t *testing.T) {
	cfg, local, _ := driveMetadataPeers(t, map[string]Fingerprint{"notes/board.gjam/export.pdf": {Size: 4, Mtime: peerHomeFixedTime}})
	writeDriveFile(t, local, "notes/board.gjam", "local copy")
	if got := driveMetadataPeerPlan(t, cfg); len(got) != 0 {
		t.Errorf("plan = %q, want nothing", got)
	}
}

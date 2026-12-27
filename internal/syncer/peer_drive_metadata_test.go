package syncer

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The local inventory leaves out a Drive metadata file by its extension, so the
// peer's listing must too. Otherwise the peer's copy looks new and replaces the
// local one, or looks deleted here and is removed on the peer (#812).
func TestPeerSync_LeavesDriveMetadataAlone(t *testing.T) {
	cfg, paths, _, _ := peerHomeTrackedFixture(t, "mem\n")
	cfg.AllowPatterns = []string{"/notes/draft.gdoc", "/notes/old.GSheet"}
	local, peer := strings.TrimRight(cfg.LocalPath, "/"), cfg.Target.Path
	write := func(root, rel, body string) {
		t.Helper()
		abs := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// draft is in no baseline, old is in it from an earlier run, and board is
	// hidden by no allow or exclude rule at all.
	names := []string{"notes/draft.gdoc", "notes/old.GSheet", "notes/board.gjam"}
	for _, rel := range names {
		write(local, rel, "local copy")
		write(peer, rel, "peer")
	}
	// A directory with such a name is left out whole, as the shipped excludes
	// do: rsync would replace the other machine's file to create it.
	write(local, "notes/push.gjam/export.pdf", "local copy")
	write(peer, "notes/push.gjam", "peer")
	write(local, "notes/pull.gnote", "local copy")
	write(peer, "notes/pull.gnote/export.pdf", "peer")
	write(peer, "notes/a.md", "a")
	baseline := map[string]Fingerprint{"notes/old.GSheet": peerHomeFP(t, peer, "notes/old.GSheet")}
	// Unchanged files keep the plan clear of the probable-reset refusal.
	for _, rel := range []string{"b.md", "c.md", "d.md"} {
		for _, root := range []string{local, peer} {
			write(root, rel, "same")
			if err := os.Chtimes(filepath.Join(root, rel), peerHomeFixedTime, peerHomeFixedTime); err != nil {
				t.Fatal(err)
			}
		}
		baseline[rel] = peerHomeFP(t, local, rel)
	}
	if err := SaveBaselineManifest(paths.BaselineFile, baseline); err != nil {
		t.Fatal(err)
	}
	if err := markPeerBaselineTarget(cfg); err != nil {
		t.Fatal(err)
	}

	res, err := PeerSync(context.Background(), PeerSyncOptions{Config: cfg, Runner: peerScheduleRunner(false), Probe: peerScheduleRunner(false), SkipHome: true, Itemize: true})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := planKeys(res.Plan), []string{"workspace pull create notes/a.md"}; !slices.Equal(got, want) {
		t.Errorf("plan = %q, want %q", got, want)
	}
	for _, rel := range names {
		for root, want := range map[string]string{local: "local copy", peer: "peer"} {
			if body, err := os.ReadFile(filepath.Join(root, rel)); err != nil || string(body) != want {
				t.Errorf("%s = %q, %v, want %q", filepath.Join(root, rel), body, err, want)
			}
		}
	}
	for _, path := range []string{filepath.Join(peer, "notes/push.gjam"), filepath.Join(local, "notes/pull.gnote")} {
		if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
			t.Errorf("the run replaced the file %s: %v, %v", path, info, err)
		}
	}
}

// The shipped excludes name every extension the Go side skips.
func TestExcludePatterns_CoverDriveMetadata(t *testing.T) {
	patterns := loadTestExcludePatterns(t)
	for ext := range driveMetadataExt {
		if !slices.Contains(patterns, "*"+ext) {
			t.Errorf("excludes.txt lacks *%s", ext)
		}
	}
}

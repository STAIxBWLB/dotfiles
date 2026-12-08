package syncer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #545: a peer sync run reads each host-path list once. Lists replaced after
// the early validation (here, as the workspace pull starts) change nothing
// the host passes transfer.
func TestPeerSyncUsesHostListsReadAtValidation(t *testing.T) {
	cfg, localHome, peerHome := peerPlanFixture(t)
	replaced := false
	progress := func(e PeerEvent) {
		if e.Kind != PeerEventPullStart || replaced {
			return
		}
		replaced = true
		for _, list := range []string{PeerHomePathsFile(cfg.LocalPaths), PeerHomeTrackedFile(cfg.LocalPaths)} {
			if err := os.WriteFile(list, []byte("other\n"), 0o644); err != nil {
				t.Error(err)
			}
		}
	}
	r := peerScheduleRunner(false)
	if _, err := PeerSync(context.Background(), PeerSyncOptions{Config: cfg, Runner: r, Probe: r, Progress: progress}); err != nil {
		t.Fatal(err)
	}
	if !replaced {
		t.Fatal("the lists were never replaced mid-run")
	}
	if cfg.homeLists != nil {
		t.Error("the run's list snapshot outlived the run")
	}
	if body, err := os.ReadFile(filepath.Join(localHome, "mem/peer-new.txt")); err != nil || string(body) != "new" {
		t.Errorf("tracked pass did not use the validated list: %q, %v", body, err)
	}
	if body, err := os.ReadFile(filepath.Join(localHome, ".claude.json")); err != nil || !strings.Contains(string(body), `"b":2`) {
		t.Errorf("additive pull did not use the validated list: %q, %v", body, err)
	}
	if _, err := os.Stat(filepath.Join(peerHome, ".gitconfig")); err != nil {
		t.Errorf("additive push did not use the validated list: %v", err)
	}
}

// #545: a tracked-home baseline that will not load names the manifest, how
// to inspect it, and that removing it re-plans from the current trees.
func TestPeerHomeBaselineCorruptNamesManifestAndNextStep(t *testing.T) {
	cfg, _, _, _ := peerHomeTrackedFixture(t, "mem\n")
	file := peerHomeBaselineFile(cfg.LocalPaths)
	if err := os.WriteFile(file, []byte("not a manifest\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, run := range map[string]func() error{
		"planner": func() error {
			_, err := planPeerHomeTracked(context.Background(), peerScheduleRunner(false), cfg, nil, true)
			return err
		},
		"retire": func() error { return retireSkippedPeerHomeBaseline(cfg) },
	} {
		err := run()
		if err == nil {
			t.Fatalf("%s: corrupt baseline accepted", name)
		}
		for _, want := range []string{file, "inspect it with", "remove it so the next run re-plans from the current trees"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %q lacks %q", name, err, want)
			}
		}
	}
}

// #545: a tracked-home baseline that cannot be written names the manifest
// and the permission and space to check.
func TestPeerHomeBaselineUnwritableNamesManifestAndNextStep(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	cfg, _, _, _ := peerHomeTrackedFixture(t, "mem\n")
	store := cfg.LocalPaths.StoreDir
	if err := os.Chmod(store, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(store, 0o755) })
	err := commitPeerHomeBaseline(cfg, PeerSnapshot{"mem/a": {Present: true, FP: Fingerprint{Size: 1}}})
	if err == nil {
		t.Fatal("write into a read-only store succeeded")
	}
	for _, want := range []string{peerHomeBaselineFile(cfg.LocalPaths), "check that you can write to " + store, "free space"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q lacks %q", err, want)
		}
	}
}

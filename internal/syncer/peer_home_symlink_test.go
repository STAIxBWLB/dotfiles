package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	dotexec "github.com/STAIxBWLB/dotfiles/internal/exec"
)

func writePeerHomeLink(t *testing.T, home, rel, target string) {
	t.Helper()
	path := filepath.Join(home, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func TestPeerHomeSymlinkInventory(t *testing.T) {
	home := t.TempDir()
	writePeerHomeLink(t, home, "skills/dangling", "missing")
	snap, err := inventoryPeerHomeTracked(home, []string{"skills"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !snap["skills/dangling"].Present {
		t.Fatal("dangling symlink missing from home inventory")
	}
}

func TestPeerHomeSymlinkDelete(t *testing.T) {
	cfg, _, local, peer := peerHomeTrackedFixture(t, "skills\n")
	writePeerHomeFile(t, local, "skills/keep", "keep", peerHomeFixedTime)
	writePeerHomeFile(t, peer, "skills/keep", "keep", peerHomeFixedTime)
	writePeerHomeLink(t, local, "skills/tool", "missing")
	writePeerHomeLink(t, peer, "skills/tool", "missing")
	if complete, _, err := peerHomeTrackedSync(context.Background(), peerScheduleRunner(false), peerScheduleRunner(false), cfg, nil, false, false, false); err != nil || !complete {
		t.Fatalf("bootstrap: %v, complete=%v", err, complete)
	}
	if err := os.Remove(filepath.Join(local, "skills/tool")); err != nil {
		t.Fatal(err)
	}
	if complete, _, err := peerHomeTrackedSync(context.Background(), peerScheduleRunner(false), peerScheduleRunner(false), cfg, nil, false, false, false); err != nil || !complete {
		t.Fatalf("delete: %v, complete=%v", err, complete)
	}
	if _, err := os.Lstat(filepath.Join(peer, "skills/tool")); !os.IsNotExist(err) {
		t.Fatalf("deleted link still present on peer: %v", err)
	}
	tombs, err := LoadTombstones(cfg.LocalPaths.TombstonesFile)
	if err != nil || len(tombs) != 1 || tombs[0].RelPath != "skills/tool" {
		t.Fatalf("tombstones: %+v, %v", tombs, err)
	}
	if target, err := os.Readlink(singleQuarantinedHomeFile(t, peer, "skills/tool")); err != nil || target != "missing" {
		t.Fatalf("quarantined link=%q, %v", target, err)
	}
}

func TestPeerHomeSymlinkCreateRetargetConflict(t *testing.T) {
	cfg, _, local, peer := peerHomeTrackedFixture(t, "skills\n")
	rel := "skills/tool -> named"
	writePeerHomeLink(t, local, rel, "first target -> path")
	run := func() *homeTrackedPlan {
		t.Helper()
		complete, plan, err := peerHomeTrackedSync(context.Background(), peerScheduleRunner(false), peerScheduleRunner(false), cfg, nil, false, false, false)
		if err != nil || !complete {
			t.Fatalf("sync: %v, complete=%v", err, complete)
		}
		return plan
	}
	check := func(home, want string) {
		t.Helper()
		target, err := os.Readlink(filepath.Join(home, rel))
		if err != nil || target != want {
			t.Fatalf("link=%q, %v, want %q", target, err, want)
		}
	}
	run()
	check(peer, "first target -> path")
	writePeerHomeLink(t, local, rel, "local target -> path")
	run()
	check(peer, "local target -> path")
	writePeerHomeLink(t, peer, rel, "other target -> path")
	run()
	check(local, "other target -> path")
	writePeerHomeLink(t, local, rel, "local wins")
	writePeerHomeLink(t, peer, rel, "peer loses")
	tp := run()
	if len(tp.plan.Conflicts) != 1 {
		t.Fatalf("conflicts=%+v", tp.plan.Conflicts)
	}
	check(peer, "local wins")
	if target, err := os.Readlink(singleQuarantinedHomeFile(t, peer, rel)); err != nil || target != "peer loses" {
		t.Fatalf("quarantined link=%q, %v", target, err)
	}
}

func TestPeerHomeSymlinkPeerDelete(t *testing.T) {
	cfg, _, local, peer := peerHomeTrackedFixture(t, "skills\n")
	for _, home := range []string{local, peer} {
		writePeerHomeFile(t, home, "skills/keep", "keep", peerHomeFixedTime)
		writePeerHomeLink(t, home, "skills/tool", "missing")
	}
	for i := 0; i < 2; i++ {
		complete, _, err := peerHomeTrackedSync(context.Background(), peerScheduleRunner(false), peerScheduleRunner(false), cfg, nil, false, false, false)
		if err != nil || !complete {
			t.Fatalf("cycle %d: %v, complete=%v", i, err, complete)
		}
		if i == 0 {
			if err := os.Remove(filepath.Join(peer, "skills/tool")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := os.Lstat(filepath.Join(local, "skills/tool")); !os.IsNotExist(err) {
		t.Fatalf("peer-deleted link still local: %v", err)
	}
	if target, err := os.Readlink(singleQuarantinedHomeFile(t, local, "skills/tool")); err != nil || target != "missing" {
		t.Fatalf("quarantined link=%q, %v", target, err)
	}
}

func TestPeerHomeSymlinkNoTraversal(t *testing.T) {
	home, outside := t.TempDir(), t.TempDir()
	writePeerHomeFile(t, outside, "keep", "outside", peerHomeFixedTime)
	writePeerHomeLink(t, home, "skills/directory", outside)
	writePeerHomeLink(t, home, "direct", outside)
	snap, err := inventoryPeerHomeTracked(home, []string{"skills", "direct"}, nil)
	if err != nil || len(snap) != 2 || !snap["direct"].Present || !snap["skills/directory"].Present {
		t.Fatalf("link inventory=%+v, %v", snap, err)
	}
	if _, err := inventoryPeerHomeTracked(home, []string{"skills/directory/keep"}, nil); err == nil {
		t.Fatal("tracked entry traversed symlink parent")
	}
	cfg := &Config{Home: home}
	if err := deletePeerHomeLocal(cfg, "2026-01-02T03-04-05.000000Z", []string{"skills/directory/keep"}, false, nil); err == nil {
		t.Fatal("local delete traversed symlink parent")
	}
	if body, err := os.ReadFile(filepath.Join(outside, "keep")); err != nil || string(body) != "outside" {
		t.Fatalf("outside target changed=%q, %v", body, err)
	}
}

func TestPeerHomeSymlinkRemoteAncestorRefusal(t *testing.T) {
	cfg, _, _, peer := peerHomeTrackedFixture(t, "skills/sub\n")
	outside := t.TempDir()
	writePeerHomeFile(t, outside, "sub/file", "outside", peerHomeFixedTime)
	writePeerHomeLink(t, peer, "skills", outside)
	if _, err := peerHomeRemoteInventory(context.Background(), peerScheduleRunner(false), cfg, []string{"skills/sub"}, nil, false, nil); err == nil {
		t.Fatal("remote inventory traversed symlink ancestor")
	}
	if err := pushPeerHomePass(context.Background(), peerScheduleRunner(false), cfg, []string{"skills/sub/file"}, "2026-01-02T03-04-05.000000Z", false, false); err == nil {
		t.Fatal("remote push traversed symlink ancestor")
	}
}

func TestPeerHomeSymlinkFingerprintsAndMigration(t *testing.T) {
	a := fingerprintLinkTarget("target-a", peerHomeFixedTime)
	b := fingerprintLinkTarget("target-b", peerHomeFixedTime)
	if peerFingerprintEqual(a, b) {
		t.Fatal("same-size same-mtime retarget undetected")
	}
	if peerFingerprintEqual(a, Fingerprint{Size: a.Size, Mtime: a.Mtime}) {
		t.Fatal("link aliases regular file")
	}
	for _, fp := range []Fingerprint{a, b} {
		got, err := DecodeCompactFingerprint(fp.CompactEncode())
		if err != nil || got != fp {
			t.Fatalf("fingerprint roundtrip=%+v, %v", got, err)
		}
	}
	cfg, _, local, peer := peerHomeTrackedFixture(t, "skills\n")
	writePeerHomeFile(t, local, "skills/keep", "keep", peerHomeFixedTime)
	writePeerHomeFile(t, peer, "skills/keep", "keep", peerHomeFixedTime)
	// Simulate an existing regular-only home baseline and a link missing locally
	// before the upgrade. With no prior link entry, this is a peer-only create.
	seedPeerHomeBaseline(t, cfg, map[string]Fingerprint{"skills/keep": peerHomeFP(t, local, "skills/keep")})
	writePeerHomeLink(t, peer, "skills/old", "missing")
	complete, tp, err := peerHomeTrackedSync(context.Background(), peerScheduleRunner(false), peerScheduleRunner(false), cfg, nil, false, false, false)
	if err != nil || !complete || len(tp.plan.DeleteLocal)+len(tp.plan.DeleteRemote) != 0 {
		t.Fatalf("migration: %+v, %v, complete=%v", tp, err, complete)
	}
	baseline, err := LoadBaselineManifest(peerHomeBaselineFile(cfg.LocalPaths))
	if err != nil || baseline["skills/old"].Sha == "" {
		t.Fatalf("migration baseline=%+v, %v", baseline, err)
	}
	if target, err := os.Readlink(filepath.Join(local, "skills/old")); err != nil || target != "missing" {
		t.Fatalf("historical absence should import peer link=%q, %v", target, err)
	}
}

func TestPeerHomeSymlinkDeleteCap(t *testing.T) {
	cfg, _, local, peer := peerHomeTrackedFixture(t, "skills\n")
	cfg.MaxDelete = 1
	for _, home := range []string{local, peer} {
		for _, rel := range []string{"skills/a", "skills/b", "skills/c", "skills/d"} {
			writePeerHomeLink(t, home, rel, "missing")
		}
	}
	complete, _, err := peerHomeTrackedSync(context.Background(), peerScheduleRunner(false), peerScheduleRunner(false), cfg, nil, false, false, false)
	if err != nil || !complete {
		t.Fatalf("bootstrap: %v", err)
	}
	for _, rel := range []string{"skills/a", "skills/b"} {
		if err := os.Remove(filepath.Join(local, rel)); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := peerHomeTrackedSync(context.Background(), peerScheduleRunner(false), peerScheduleRunner(false), cfg, nil, false, false, false); err == nil {
		t.Fatal("symlink deletes bypassed max_delete")
	}
	for _, rel := range []string{"skills/a", "skills/b"} {
		if _, err := os.Lstat(filepath.Join(peer, rel)); err != nil {
			t.Fatalf("cap refusal removed peer link: %v", err)
		}
	}
}

func TestPeerHomeSymlinkRemoteParserRejectsAmbiguity(t *testing.T) {
	for _, raw := range []string{
		"@@cL+++++++++\t7\t2026/02/03-04:05:06\tskills/link\t -> bad\\#012target",
		"@@cL+++++++++\t7\t2026/02/03-04:05:06\tskills/link\t -> bad\ttarget",
		"@@cL+++++++++\t7\t2026/02/03-04:05:06\tskills/link\tinvalid",
	} {
		if _, err := parsePeerHomeRemoteInventory(raw, nil, nil); err == nil {
			t.Fatalf("ambiguous record accepted: %q", raw)
		}
	}
}

func TestPeerHomeRemoteParserKeepsTabNameWhole(t *testing.T) {
	raw := "@@cS+++++++++\t0\t2026/02/03-04:05:06\tskills/fi\tfo\t\n" +
		"@@>f+++++++++\t4\t2026/02/03-04:05:06\tskills/fi\t\n"
	_, err := parsePeerHomeRemoteInventory(raw, map[string]Fingerprint{"skills/fi": {Size: 4}}, nil)
	if err == nil || !strings.Contains(err.Error(), "unsafe path") || !strings.Contains(err.Error(), `skills/fi\tfo`) {
		t.Fatalf("tab-bearing FIFO name: %v", err)
	}
	if strings.Contains(err.Error(), "non-regular on the peer") {
		t.Fatalf("cut name matched baseline: %v", err)
	}
}

func TestPeerHomeSymlinkRemoteParserNonRegularRecords(t *testing.T) {
	warnings := "@@cS+++++++++\t0\t2026/02/03-04:05:06\tskills/fifo\t\n@@cS+++++++++\t0\t2026/02/03-04:05:06\tskills/socket\t\n"
	file := "@@>f+++++++++\t4\t2026/02/03-04:05:06\tskills/keep\t\n"
	snap, err := parsePeerHomeRemoteInventory(warnings+file, nil, nil)
	if err != nil || len(snap) != 1 || !snap["skills/keep"].Present {
		t.Fatalf("unknown non-regular inventory=%+v, %v", snap, err)
	}
	for _, rel := range []string{"skills/fifo", "skills/socket"} {
		if _, err := parsePeerHomeRemoteInventory(warnings+file, map[string]Fingerprint{rel: {Size: 4}}, nil); err == nil || !strings.Contains(err.Error(), "non-regular on the peer") {
			t.Fatalf("baseline transition %q accepted: %v", rel, err)
		}
	}
	for _, bad := range []string{"unexpected stdout\n", "skipping non-regular file \"skills/fifo\"\n"} {
		if _, err := parsePeerHomeRemoteInventory(bad+file, nil, nil); err == nil {
			t.Fatalf("unexpected stdout %q accepted", bad)
		}
	}
}

func TestPeerHomeSymlinkRemoteInventoryIgnoresUnknownFIFO(t *testing.T) {
	cfg, _, _, peer := peerHomeTrackedFixture(t, "skills\n")
	writePeerHomeFile(t, peer, "skills/keep", "keep", peerHomeFixedTime)
	path := filepath.Join(peer, "skills/fifo")
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	snap, err := peerHomeRemoteInventory(context.Background(), peerScheduleRunner(false), cfg, []string{"skills"}, nil, false, nil)
	if err != nil || len(snap) != 1 || !snap["skills/keep"].Present {
		t.Fatalf("actual-rsync FIFO inventory=%+v, %v", snap, err)
	}
	if _, err := peerHomeRemoteInventory(context.Background(), peerScheduleRunner(false), cfg, []string{"skills"}, map[string]Fingerprint{"skills/fifo": {Size: 4}}, false, nil); err == nil || !strings.Contains(err.Error(), "non-regular on the peer") {
		t.Fatalf("actual-rsync baseline FIFO transition accepted: %v", err)
	}
}

func TestPeerHomeAncestorCommandsLargeFlatTree(t *testing.T) {
	var rels []string
	for i := 0; i < 10000; i++ {
		rels = append(rels, fmt.Sprintf("skills/%s-%05d", strings.Repeat("f", 40), i))
	}
	if len(strings.Join(rels, " ")) < 128*1024 {
		t.Fatal("fixture must exceed a single-argument limit")
	}
	commands, err := peerHomeAncestorCommands(rels)
	if err != nil || len(commands) != 1 {
		t.Fatalf("flat tree commands=%d, %v", len(commands), err)
	}
	if len(commands[0]) > peerHomePreflightCommandLimit || !strings.HasSuffix(commands[0], " "+shellQuote(rels[0])) {
		t.Fatalf("flat parent did not use a bounded representative: %s", commands[0])
	}
	// Even a duplicate-parent input must still have its own path validated.
	if _, err := peerHomeAncestorCommands(append(rels, "skills/../escape")); err == nil {
		t.Fatal("deduplication bypassed path validation")
	}
}

func TestPeerHomeAncestorCommandsBoundDistinctParents(t *testing.T) {
	var rels []string
	for i := 0; i < 1500; i++ {
		parent := fmt.Sprintf("skills/parent-%04d-%s'quoted", i, strings.Repeat("p", 90))
		rels = append(rels, parent+"/first", parent+"/second")
	}
	commands, err := peerHomeAncestorCommands(rels)
	if err != nil || len(commands) < 2 {
		t.Fatalf("distinct-parent batches=%d, %v", len(commands), err)
	}
	joined := strings.Join(commands, "\n")
	for _, command := range commands {
		if len(command) > peerHomePreflightCommandLimit {
			t.Fatalf("command exceeds bound: %d", len(command))
		}
	}
	for i, rel := range rels {
		count := strings.Count(joined, " "+shellQuote(rel))
		want := 1
		if i%2 == 1 {
			want = 0
		}
		if count != want {
			t.Fatalf("parent representative coverage %q=%d, want%d", rel, count, want)
		}
	}
	if _, err := peerHomeAncestorCommands([]string{"skills/" + strings.Repeat("p", peerHomePreflightCommandLimit) + "/file"}); err == nil {
		t.Fatal("oversized single argument accepted")
	}
}

func TestPeerHomeAncestorPreflightLargeTrees(t *testing.T) {
	cfg, _, _, peer := peerHomeTrackedFixture(t, "skills\n")
	writePeerHomeFile(t, peer, "skills/keep", "keep", peerHomeFixedTime)
	baseline := map[string]Fingerprint{}
	for i := 0; i < 10000; i++ {
		baseline[fmt.Sprintf("skills/%s-%05d", strings.Repeat("f", 40), i)] = Fingerprint{Size: 4}
	}
	snap, err := peerHomeRemoteInventory(context.Background(), peerScheduleRunner(false), cfg, []string{"skills"}, baseline, false, nil)
	if err != nil || !snap["skills/keep"].Present {
		t.Fatalf("actual-rsync large flat baseline inventory=%+v, %v", snap, err)
	}
	var rels []string
	for i := 0; i < 1500; i++ {
		rels = append(rels, fmt.Sprintf("skills/parent-%04d-%s/file", i, strings.Repeat("p", 90)))
	}
	if err := preflightPeerHomeAncestors(context.Background(), peerScheduleRunner(false), cfg, rels); err != nil {
		t.Fatalf("safe distinct-parent batches: %v", err)
	}
	// The unsafe parent is deliberately in the final batch. The later check
	// must still run, even when all prior batches successfully inspected home.
	unsafe := filepath.Dir(rels[len(rels)-1])
	writePeerHomeLink(t, peer, unsafe, t.TempDir())
	if err := preflightPeerHomeAncestors(context.Background(), peerScheduleRunner(false), cfg, rels); err == nil {
		t.Fatal("late-batch symlink ancestor bypassed safety coverage")
	}
}

func TestPeerHomeTombstoneWriteFailurePrecedesDelete(t *testing.T) {
	cfg, _, local, peer := peerHomeTrackedFixture(t, "skills\n")
	for _, home := range []string{local, peer} {
		writePeerHomeFile(t, home, "skills/keep", "keep", peerHomeFixedTime)
		writePeerHomeLink(t, home, "skills/tool", "missing")
	}
	run := func() error {
		_, _, err := peerHomeTrackedSync(context.Background(), peerScheduleRunner(false), peerScheduleRunner(false), cfg, nil, false, false, false)
		return err
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(local, "skills/tool")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(cfg.LocalPaths.TombstonesFile, 0700); err != nil {
		t.Fatal(err)
	}
	if err := run(); err == nil || !strings.Contains(err.Error(), "recording home tombstones") {
		t.Fatalf("audit write failure=%v", err)
	}
	if target, err := os.Readlink(filepath.Join(peer, "skills/tool")); err != nil || target != "missing" {
		t.Fatalf("unrecorded peer deletion occurred: %q, %v", target, err)
	}
	if _, err := os.Lstat(filepath.Join(peer, homeConflictDirName)); !os.IsNotExist(err) {
		t.Fatalf("audit failure still created peer quarantine: %v", err)
	}
	baseline, err := LoadBaselineManifest(peerHomeBaselineFile(cfg.LocalPaths))
	if err != nil || baseline["skills/tool"].Sha == "" {
		t.Fatalf("audit failure retired baseline evidence=%+v, %v", baseline, err)
	}
	if err := os.Remove(cfg.LocalPaths.TombstonesFile); err != nil {
		t.Fatal(err)
	}
	if err := run(); err != nil {
		t.Fatalf("retry: %v", err)
	}
	tombs, err := LoadTombstones(cfg.LocalPaths.TombstonesFile)
	if err != nil || len(tombs) != 1 || tombs[0].RelPath != "skills/tool" {
		t.Fatalf("retry tombstones=%+v, %v", tombs, err)
	}
}

func TestPeerHomeTombstoneRetainedWhenDeleteFails(t *testing.T) {
	cfg, _, local, peer := peerHomeTrackedFixture(t, "skills\n")
	for _, home := range []string{local, peer} {
		writePeerHomeFile(t, home, "skills/keep", "keep", peerHomeFixedTime)
		writePeerHomeLink(t, home, "skills/tool", "missing")
	}
	run := func() error {
		_, _, err := peerHomeTrackedSync(context.Background(), peerScheduleRunner(false), peerScheduleRunner(false), cfg, nil, false, false, false)
		return err
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(local, "skills/tool")); err != nil {
		t.Fatal(err)
	}
	originalPath := os.Getenv("PATH")
	rsync := cfg.rsyncBin()
	// Config resolves the binary through PATH, so pin the real path before
	// placing a failure stub ahead of it.
	realRsync, err := osexec.LookPath(rsync)
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	writeStub(t, filepath.Join(bin, "rsync"), "#!/bin/sh\ncase \"$*\" in *--delete-missing-args*) exit 23;; esac\nexec "+shellQuote(realRsync)+" \"$@\"\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+originalPath)
	if err := run(); err == nil {
		t.Fatal("delete failure not propagated")
	}
	tombs, err := LoadTombstones(cfg.LocalPaths.TombstonesFile)
	if err != nil || len(tombs) != 1 || tombs[0].RelPath != "skills/tool" {
		t.Fatalf("failed delete lacks durable detected evidence=%+v, %v", tombs, err)
	}
	baseline, err := LoadBaselineManifest(peerHomeBaselineFile(cfg.LocalPaths))
	if err != nil || baseline["skills/tool"].Sha == "" {
		t.Fatalf("failed delete retired baseline=%+v, %v", baseline, err)
	}
	t.Setenv("PATH", originalPath)
	if err := run(); err != nil {
		t.Fatalf("delete retry: %v", err)
	}
	tombs, err = LoadTombstones(cfg.LocalPaths.TombstonesFile)
	if err != nil || len(tombs) < 1 || tombs[0].RelPath != "skills/tool" {
		t.Fatalf("retry lost detected evidence=%+v, %v", tombs, err)
	}
}

func TestPeerHomeLocalRetargetAfterPlanRefused(t *testing.T) {
	cfg, _, local, peer := peerHomeTrackedFixture(t, "skills\n")
	writePeerHomeLink(t, local, "skills/tool", "original")
	writePeerHomeLink(t, peer, "skills/tool", "original")
	seedPeerHomeBaseline(t, cfg, map[string]Fingerprint{"skills/tool": peerHomeFP(t, local, "skills/tool")})
	writePeerHomeLink(t, peer, "skills/tool", "peer edit")
	tp, err := planPeerHomeTracked(context.Background(), peerScheduleRunner(false), cfg, nil, false)
	if err != nil || len(tp.plan.Pull) != 1 {
		t.Fatalf("pull plan=%+v, %v", tp, err)
	}
	// Retarget during the remote ancestor probe, after planning and before
	// pull's final destination validation.
	originalSSH, err := osexec.LookPath("ssh")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	path := filepath.Join(local, "skills/tool")
	writeStub(t, filepath.Join(bin, "ssh"), "#!/bin/sh\ncase \"$*\" in *\"unsafe peer home ancestor\"*) rm -- "+shellQuote(path)+"; ln -s 'late edit' "+shellQuote(path)+";; esac\nexec "+shellQuote(originalSSH)+" \"$@\"\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := pullPeerHomePaths(context.Background(), peerScheduleRunner(false), cfg, tp.plan, false); err == nil || !strings.Contains(err.Error(), "changed after planning") {
		t.Fatalf("late retarget overwrite not refused: %v", err)
	}
	if target, err := os.Readlink(filepath.Join(local, "skills/tool")); err != nil || target != "late edit" {
		t.Fatalf("late edit overwritten=%q, %v", target, err)
	}
	if err := deletePeerHomeLocal(cfg, "2026-01-02T03-04-05.000000Z", []string{"skills/tool"}, false, tp.plan.LocalBefore); err == nil || !strings.Contains(err.Error(), "changed after planning") {
		t.Fatalf("late retarget deletion not refused: %v", err)
	}
}

func TestPeerHomeTopologyConflictsRefusedBeforeEffects(t *testing.T) {
	for _, localLink := range []bool{true, false} {
		t.Run(fmt.Sprintf("local-link=%v", localLink), func(t *testing.T) {
			cfg, _, local, peer := peerHomeTrackedFixture(t, "skills\n")
			linkHome, dirHome := local, peer
			if !localLink {
				linkHome, dirHome = peer, local
			}
			writePeerHomeLink(t, linkHome, "skills/tool", "missing")
			writePeerHomeFile(t, dirHome, "skills/tool/keep", "must survive", peerHomeFixedTime)
			// A nearby sortable sibling must not hide the descendant search.
			writePeerHomeFile(t, local, "skills/tool.", "nearby", peerHomeFixedTime)
			complete, _, err := peerHomeTrackedSync(context.Background(), peerScheduleRunner(false), peerScheduleRunner(false), cfg, nil, false, false, false)
			if complete || !errors.Is(err, errPeerHomeTransition) || !strings.Contains(err.Error(), "topology") {
				t.Fatalf("topology conflict not held: complete=%v err=%v", complete, err)
			}
			if body, err := os.ReadFile(filepath.Join(dirHome, "skills/tool/keep")); err != nil || string(body) != "must survive" {
				t.Fatalf("populated directory mutated=%q, %v", body, err)
			}
			if target, err := os.Readlink(filepath.Join(linkHome, "skills/tool")); err != nil || target != "missing" {
				t.Fatalf("link mutated=%q, %v", target, err)
			}
		})
	}
}

func TestPeerHomePreflightBoundsConnectionAndDeadline(t *testing.T) {
	bin := t.TempDir()
	log := filepath.Join(bin, "argv")
	writeStub(t, filepath.Join(bin, "ssh"), "#!/bin/sh\nprintf '%s\\n' \"$@\" > "+shellQuote(log)+"\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg := &Config{Target: Target{Kind: TargetSSH, Host: "fake-peer"}}
	if err := runPeerHomePreflight(context.Background(), peerScheduleRunner(false), cfg, "true"); err != nil {
		t.Fatal(err)
	}
	argv, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, option := range []string{"ConnectTimeout=5", "ServerAliveInterval=5", "ServerAliveCountMax=2"} {
		if !strings.Contains(string(argv), option+"\n") {
			t.Fatalf("bounded probe missing %q: %s", option, argv)
		}
	}
	writeStub(t, filepath.Join(bin, "ssh"), "#!/bin/sh\nexec /bin/sleep 2\n")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := runPeerHomePreflight(ctx, peerScheduleRunner(false), cfg, "true"); err == nil || time.Since(start) > time.Second {
		t.Fatalf("probe did not honor caller deadline: %v, elapsed=%v", err, time.Since(start))
	}
}

func TestPeerHomeEscapedSymlinkTargetsActualRsync(t *testing.T) {
	cfg, _, local, peer := peerHomeTrackedFixture(t, "skills\n")
	targets := []string{"has\ttab", "has\nnewline", "has\rcarriage", `literal\#012target`, `literal\#12`, "대상/도구"}
	for i, target := range targets {
		writePeerHomeLink(t, peer, fmt.Sprintf("skills/link%d", i), target)
	}
	snap, err := peerHomeRemoteInventory(context.Background(), peerScheduleRunner(false), cfg, []string{"skills"}, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, target := range targets {
		rel := fmt.Sprintf("skills/link%d", i)
		want := fingerprintLinkTarget(target, peerHomeFixedTime)
		if snap[rel].FP.Sha != want.Sha || snap[rel].FP.Size != want.Size {
			t.Fatalf("target %q fingerprint=%+v, want=%+v", target, snap[rel].FP, want)
		}
	}
	if complete, _, err := peerHomeTrackedSync(context.Background(), peerScheduleRunner(false), peerScheduleRunner(false), cfg, nil, false, false, false); err != nil || !complete {
		t.Fatalf("escaped-target pull: %v, complete=%v", err, complete)
	}
	for i, target := range targets {
		got, err := os.Readlink(filepath.Join(local, fmt.Sprintf("skills/link%d", i)))
		if err != nil || got != target {
			t.Fatalf("target byte preservation=%q, want%q, %v", got, target, err)
		}
	}
}

func TestPeerHomeLinkTargetDecoderRejectsMalformed(t *testing.T) {
	for _, test := range []struct {
		raw  string
		size int64
	}{
		{`bad\#888`, 4}, {`bad\#777`, 4}, {`bad\#000`, 4}, {"has\ttab", 99}, {`literal\#134#012`, 1},
	} {
		if _, err := decodePeerHomeLinkTarget(test.raw, test.size); err == nil {
			t.Fatalf("malformed target accepted: %+v", test)
		}
	}
}

func TestPeerHomeRemoteParserStillRejectsFilenameTabs(t *testing.T) {
	raw := "@@>f+++++++++\t4\t2026/02/03-04:05:06\tskills/has\ttab\t"
	if _, err := parsePeerHomeRemoteInventory(raw, nil, nil); err == nil {
		t.Fatal("TAB in regular filename accepted as a shortened path")
	}
}

func TestPeerHomeTopologyBaselineLinkVersusDescendants(t *testing.T) {
	baseline := map[string]Fingerprint{"skills/tool": fingerprintLinkTarget("old", peerHomeFixedTime)}
	snapshot := PeerSnapshot{"skills/tool/keep": {Present: true, FP: Fingerprint{Size: 4, Mtime: peerHomeFixedTime}}}
	if err := validatePeerHomeTopology(baseline, snapshot); err == nil {
		t.Fatal("baseline link versus populated directory transition accepted")
	}
}

// #522: a tracked directory replaced by a link on both machines retires its
// baseline files; on one machine only, the pass is held without effects.
func TestPeerHomeDirectoryToLinkTransition(t *testing.T) {
	for _, tc := range []struct {
		name                string
		list                string
		localLink, peerLink bool
		peerEmptyDir        bool
		peerTarget          string
	}{
		{name: "both", list: "skills\n", localLink: true, peerLink: true},
		{name: "both-nested-entries", list: "skills\nskills/tool\n", localLink: true, peerLink: true},
		{name: "local-only", list: "skills\n", localLink: true},
		{name: "local-only-peer-emptied", list: "skills\n", localLink: true, peerEmptyDir: true},
		{name: "peer-only", list: "skills\n", peerLink: true},
		{name: "both-different-targets", list: "skills\n", localLink: true, peerLink: true, peerTarget: "../other/tool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _, local, peer := peerHomeTrackedFixture(t, tc.list)
			for _, home := range []string{local, peer} {
				writePeerHomeFile(t, home, "skills/tool/SKILL.md", "v1", peerHomeFixedTime)
			}
			seedPeerHomeBaseline(t, cfg, map[string]Fingerprint{"skills/tool/SKILL.md": peerHomeFP(t, local, "skills/tool/SKILL.md")})
			peerTarget := "../pkg/tool"
			if tc.peerTarget != "" {
				peerTarget = tc.peerTarget
			}
			for _, side := range []struct {
				home, target string
				link         bool
			}{{local, "../pkg/tool", tc.localLink}, {peer, peerTarget, tc.peerLink}} {
				if side.link {
					if err := os.RemoveAll(filepath.Join(side.home, "skills/tool")); err != nil {
						t.Fatal(err)
					}
					writePeerHomeLink(t, side.home, "skills/tool", side.target)
				}
			}
			converged := tc.localLink && tc.peerLink && tc.peerTarget == ""
			if tc.peerEmptyDir {
				if err := os.Remove(filepath.Join(peer, "skills/tool/SKILL.md")); err != nil {
					t.Fatal(err)
				}
			}
			if tc.localLink && !converged {
				res, err := PeerDiff(context.Background(), PeerDiffOptions{Config: cfg, Probe: peerScheduleRunner(false), Itemize: true})
				if err != nil || res.Items == nil || res.Items.HostTrackedHeld == "" {
					t.Fatalf("diff preview did not hold the tracked pass: res=%+v err=%v", res, err)
				}
			}
			complete, _, held := peerHomeTrackedSync(context.Background(), peerScheduleRunner(false), peerScheduleRunner(false), cfg, nil, false, false, false)
			if held != nil && !errors.Is(held, errPeerHomeTransition) {
				t.Fatal(held)
			}
			baseline, lerr := LoadBaselineManifest(peerHomeBaselineFile(cfg.LocalPaths))
			if lerr != nil {
				t.Fatal(lerr)
			}
			if converged {
				if !complete || held != nil {
					t.Fatalf("converged transition: complete=%v held=%v", complete, held)
				}
				if _, ok := baseline["skills/tool/SKILL.md"]; ok {
					t.Error("baseline kept a file under the converged link")
				}
				if fp, ok := baseline["skills/tool"]; !ok || !strings.HasPrefix(fp.Sha, "link:") {
					t.Errorf("baseline lacks the converged link: %v", baseline)
				}
				return
			}
			if complete || held == nil {
				t.Fatalf("one-sided transition not held: complete=%v held=%v", complete, held)
			}
			if _, ok := baseline["skills/tool/SKILL.md"]; !ok {
				t.Error("a held pass rewrote the baseline")
			}
			if tc.peerTarget != "" {
				for home, want := range map[string]string{local: "../pkg/tool", peer: tc.peerTarget} {
					if got, err := os.Readlink(filepath.Join(home, "skills/tool")); err != nil || got != want {
						t.Fatalf("held pass changed a link: %q, %v", got, err)
					}
				}
				return
			}
			dirHome := peer
			if !tc.localLink {
				dirHome = local
			}
			if info, err := os.Lstat(filepath.Join(dirHome, "skills/tool")); err != nil || !info.IsDir() {
				t.Fatalf("held pass replaced the directory side: %v, %v", info, err)
			}
			if !tc.peerEmptyDir {
				if body, err := os.ReadFile(filepath.Join(dirHome, "skills/tool/SKILL.md")); err != nil || string(body) != "v1" {
					t.Fatalf("held pass touched the directory side: %q, %v", body, err)
				}
			}
		})
	}
}

func TestPeerHomeEmptyDirectoryVersusLinkHoldsBothDirections(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pushOnly bool
	}{
		{name: "push", pushOnly: true},
		{name: "pull"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _, local, peer := peerHomeTrackedFixture(t, "skills\n")
			linkHome, dirHome := local, peer
			if !tc.pushOnly {
				linkHome, dirHome = peer, local
			}
			const rel = "skills/empty"
			const target = "../tool"
			if err := os.MkdirAll(filepath.Join(dirHome, rel), 0o755); err != nil {
				t.Fatal(err)
			}
			writePeerHomeLink(t, linkHome, rel, target)
			seedPeerHomeBaseline(t, cfg, map[string]Fingerprint{})

			var held error
			ctx := context.Background()
			result, err := PeerSync(ctx, PeerSyncOptions{
				Config: cfg, Runner: peerScheduleRunner(false), Probe: peerScheduleRunner(false),
				Itemize: true, PushOnly: tc.pushOnly, PullOnly: !tc.pushOnly,
				Progress: func(event PeerEvent) {
					if event.Kind == PeerEventHomeTrackedHeld {
						held = event.Err
					}
				},
			})
			if err != nil || result.Complete || held == nil || result.Plan == nil {
				t.Fatalf("expected tracked hold: result=%+v, held=%v, err=%v", result, held, err)
			}
			if !strings.Contains(held.Error(), "make the same change on both machines") ||
				!strings.Contains(held.Error(), rel) || result.Plan.HostTrackedHeld != held.Error() {
				t.Fatalf("unexpected sync hold guidance: %v", held)
			}
			diff, err := PeerDiff(ctx, PeerDiffOptions{Config: cfg, Probe: peerScheduleRunner(false), Itemize: true})
			if err != nil || diff.Items == nil || diff.Items.HostTrackedHeld != held.Error() {
				t.Fatalf("diff did not report the same hold: %+v, %v", diff, err)
			}
			if entries, err := os.ReadDir(filepath.Join(dirHome, rel)); err != nil || len(entries) != 0 {
				t.Fatalf("directory changed: entries=%v, err=%v", entries, err)
			}
			if got, err := os.Readlink(filepath.Join(linkHome, rel)); err != nil || got != target {
				t.Fatalf("link changed: target=%q, err=%v", got, err)
			}
		})
	}
}

func TestPeerHomeTrackedHoldAdvice(t *testing.T) {
	baseline := map[string]Fingerprint{"skills/tool": fingerprintLinkTarget("old", peerHomeFixedTime)}
	topology := validatePeerHomeTopology(baseline, PeerSnapshot{
		"skills/tool/keep": {Present: true},
	})
	home := t.TempDir()
	writePeerHomeFile(t, home, "skills/tool", "leaf", peerHomeFixedTime)
	ancestor := validatePeerHomeAncestors(home, []string{"skills/tool/keep"})
	for _, tc := range []struct {
		err    error
		advice string
	}{
		{topology, "restore the directory layout or update the tracked selection"},
		{ancestor, "restore the ancestor as a directory or update the tracked selection"},
	} {
		if !errors.Is(tc.err, errPeerHomeTransition) {
			t.Fatalf("expected planning transition, got %v", tc.err)
		}
		message := (peerHomeTrackedHold{tc.err}).Error()
		if !strings.Contains(message, tc.advice) || strings.Contains(message, "make the same change") {
			t.Errorf("expected %q, got %q", tc.advice, message)
		}
	}
}

// A held tracked pass leaves the run incomplete, but the workspace exchange
// that already ran still commits its baseline, and the itemized plan says why
// the tracked pass is missing.
func TestPeerSyncTrackedHoldKeepsWorkspaceBaseline(t *testing.T) {
	cfg, paths, local, peer := peerHomeTrackedFixture(t, "skills\n")
	if err := os.WriteFile(filepath.Join(strings.TrimRight(cfg.LocalPath, "/"), "new.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, home := range []string{local, peer} {
		writePeerHomeFile(t, home, "skills/tool/SKILL.md", "v1", peerHomeFixedTime)
	}
	seedPeerHomeBaseline(t, cfg, map[string]Fingerprint{"skills/tool/SKILL.md": peerHomeFP(t, local, "skills/tool/SKILL.md")})
	if err := os.RemoveAll(filepath.Join(local, "skills/tool")); err != nil {
		t.Fatal(err)
	}
	writePeerHomeLink(t, local, "skills/tool", "../pkg/tool")
	var held error
	res, err := PeerSync(context.Background(), PeerSyncOptions{
		Config: cfg, Runner: peerScheduleRunner(false), Probe: peerScheduleRunner(false), Itemize: true,
		Progress: func(e PeerEvent) {
			if e.Kind == PeerEventHomeTrackedHeld {
				held = e.Err
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Complete || !res.BaselineSaved || held == nil || res.Plan == nil || res.Plan.HostTrackedHeld == "" {
		t.Fatalf("hold not reported: complete=%v saved=%v held=%v plan=%+v", res.Complete, res.BaselineSaved, held, res.Plan)
	}
	// Only a planning refusal is a hold; the same refusal during the
	// transfer stays fatal.
	if hold := (peerHomeTrackedHold{}); errors.As(fmt.Errorf("%w: x", errPeerHomeTransition), &hold) {
		t.Fatal("a transfer-time refusal reads as a hold")
	}
	baseline, err := LoadBaselineManifest(paths.BaselineFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := baseline["new.txt"]; !ok {
		t.Errorf("workspace baseline not committed during a tracked hold: %v", baseline)
	}
}

// #523: the workspace listing itemizes links and FIFOs instead of letting the
// receiver's warnings interleave with its records.
func TestPeerRemoteInventoryItemizesNonRegularWithRealRsync(t *testing.T) {
	cfg, _, _, _ := peerHomeTrackedFixture(t, "")
	ws := cfg.Target.Path
	if err := os.MkdirAll(filepath.Join(ws, "lms"), 0o755); err != nil {
		t.Fatal(err)
	}
	writePeerHomeFile(t, ws, "lms/keep.txt", "keep", peerHomeFixedTime)
	if err := os.Symlink("keep.txt", filepath.Join(ws, "lms/link.csv")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", filepath.Join(ws, "lms/dangling.csv")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(ws, "lms/fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	snap, err := peerRemoteInventory(context.Background(), peerScheduleRunner(false), cfg, runtimeFilters{}, nil)
	if err != nil || len(snap) != 1 || !snap["lms/keep.txt"].Present {
		t.Fatalf("actual-rsync workspace inventory=%+v, %v", snap, err)
	}
	for _, rel := range []string{"lms/link.csv", "lms/dangling.csv", "lms/fifo"} {
		if _, err := peerRemoteInventory(context.Background(), peerScheduleRunner(false), cfg, runtimeFilters{}, map[string]Fingerprint{rel: {Size: 4}}); err == nil || !strings.Contains(err.Error(), "non-regular on the peer") {
			t.Fatalf("baseline %s transition accepted: %v", rel, err)
		}
	}
}

// #523: a non-root receiver itemizes a device instead of warning about it.
// A test cannot create a device node, so it lists /dev/null with the shared
// inventory flags through both output formats.
func TestPeerInventoryArgsItemizeDeviceWithRealRsync(t *testing.T) {
	rsync, err := osexec.LookPath("rsync")
	if err != nil {
		t.Skip("rsync not installed")
	}
	if _, err := os.Stat("/dev/null"); err != nil {
		t.Skip("no /dev/null")
	}
	for _, c := range []struct {
		format string
		parse  func(string, map[string]Fingerprint) (PeerSnapshot, error)
	}{
		{"@@%i\t%l\t%M\t%n", func(out string, b map[string]Fingerprint) (PeerSnapshot, error) {
			return parsePeerRemoteInventory(out, time.UTC, b, false)
		}},
		{"@@%i\t%l\t%M\t%n\t%L", func(out string, b map[string]Fingerprint) (PeerSnapshot, error) {
			return parsePeerHomeRemoteInventory(out, b, nil)
		}},
	} {
		out, err := osexec.Command(rsync, peerInventoryArgs("--out-format="+c.format, "/dev/null", t.TempDir()+"/")...).CombinedOutput()
		if err != nil || !strings.HasPrefix(string(out), "@@cD") {
			t.Fatalf("%q: device not itemized: %v\n%s", c.format, err, out)
		}
		if snap, err := c.parse(string(out), nil); err != nil || len(snap) != 0 {
			t.Fatalf("%q: device listed: %+v, %v", c.format, snap, err)
		}
		if _, err := c.parse(string(out), map[string]Fingerprint{"null": {Size: 4}}); err == nil || !strings.Contains(err.Error(), "non-regular on the peer") {
			t.Fatalf("%q: baseline device transition accepted: %v", c.format, err)
		}
	}
}

// #533: both Macs rewrite .claude/skills/synced from the Claude account, so no
// host-path pass may compare, move or tombstone it.
func TestPeerHomeTrackedSkipsSyncedClaudeSkills(t *testing.T) {
	cfg, _, local, peer := peerHomeTrackedFixture(t, ".claude/skills\n")
	writePeerHomeFile(t, local, ".claude/skills/keep/SKILL.md", "keep", peerHomeFixedTime)
	writePeerHomeFile(t, peer, ".claude/skills/keep/SKILL.md", "keep", peerHomeFixedTime)
	writePeerHomeFile(t, local, ".claude/skills/synced/a/.last-complete-round", "here", peerHomeFixedTime)
	writePeerHomeFile(t, peer, ".claude/skills/synced/a/.last-complete-round", "peer", peerHomeFixedTime.Add(time.Hour))
	writePeerHomeFile(t, peer, ".claude/skills/synced/b/SKILL.md", "peer only", peerHomeFixedTime)
	seedPeerHomeBaseline(t, cfg, map[string]Fingerprint{
		".claude/skills/keep/SKILL.md":                 peerHomeFP(t, local, ".claude/skills/keep/SKILL.md"),
		".claude/skills/synced/gone/SKILL.md":          {Size: 1},
		".claude/skills/synced/a/.last-complete-round": {Size: 1},
	})
	tp, err := planPeerHomeTracked(context.Background(), peerScheduleRunner(false), cfg, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	for rel := range tp.local {
		if skippedPeerHomeRel(rel) {
			t.Errorf("local inventory has %s", rel)
		}
	}
	for rel := range tp.plan.RemoteBefore {
		if skippedPeerHomeRel(rel) {
			t.Errorf("remote inventory has %s", rel)
		}
	}
	if tp.plan.HasChanges() || tp.plan.HasConflicts() {
		t.Fatalf("plan touches synced skills: %+v", tp.plan)
	}
	tombs, err := computeHomeTombstones(tp.local, tp.baseline, tp.entries)
	if err != nil || len(tombs) != 0 {
		t.Fatalf("tombstones=%v, %v", tombs, err)
	}
}

// A path below .claude/skills/synced listed directly is not reached through
// its parent, so the rsync rule has to match descendants too.
func TestPeerHomeSkipsDirectlyListedSyncedSkill(t *testing.T) {
	const rel = ".claude/skills/synced/b/SKILL.md"
	cfg, _, local, peer := peerHomeTrackedFixture(t, rel+"\n")
	writePeerHomeFile(t, local, rel, "here", peerHomeFixedTime)
	writePeerHomeFile(t, peer, rel, "peer", peerHomeFixedTime.Add(time.Hour))
	if tp, err := planPeerHomeTracked(context.Background(), peerScheduleRunner(false), cfg, nil, false); err != nil || tp != nil {
		t.Fatalf("tracked plan for a skipped-only list = %+v, %v", tp, err)
	}
	if snap, err := peerHomeRemoteInventory(context.Background(), peerScheduleRunner(false), cfg, []string{rel}, nil, false, nil); err != nil || len(snap) != 0 {
		t.Fatalf("remote inventory = %+v, %v", snap, err)
	}
	if err := os.WriteFile(PeerHomePathsFile(cfg.LocalPaths), []byte(".claude/skills\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := additiveHomeEntries(cfg); err != nil || len(got) != 1 || got[0] != ".claude/skills" {
		t.Fatalf("additive entries = %v, %v; the skipped tracked entry must not take .claude/skills", got, err)
	}
	list := filepath.Join(t.TempDir(), "list")
	if err := os.WriteFile(list, []byte(rel+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	args := append(peerHomeAdditiveArgs(cfg, list, false, false), local+"/", dst+"/")
	if out, err := osexec.Command(cfg.rsyncBin(), args...).CombinedOutput(); err != nil {
		t.Fatalf("additive rsync: %v\n%s", err, out)
	}
	if _, err := os.Lstat(filepath.Join(dst, rel)); !os.IsNotExist(err) {
		t.Fatalf("additive pass copied %s: %v", rel, err)
	}
}

// .claude/skills/synced is excluded whatever its type or letter case, and an
// additive entry rsync could read with a transfer-root marker is refused.
func TestPeerHomeSkipsSyncedSkillSpellings(t *testing.T) {
	cfg, _, local, _ := peerHomeTrackedFixture(t, ".unrelated\n")
	writePeerHomeFile(t, local, ".claude/skills/a/SKILL.md", "a", peerHomeFixedTime)
	writePeerHomeFile(t, local, ".claude/skills/Synced/b/SKILL.md", "b", peerHomeFixedTime)
	if err := os.Symlink("a", filepath.Join(local, ".claude/skills/synced")); err != nil && !os.IsExist(err) {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "list")
	for _, bad := range []string{".claude/./skills", "../.claude/./skills", ".claude//skills", "./.claude", "# c\r.claude/./skills", "notes ", " .claude"} {
		if err := os.WriteFile(src, []byte(".claude/skills\n"+bad+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, err := peerHomeUntrackedList(cfg, src, true); err == nil {
			t.Errorf("unclean additive entry %q was accepted", bad)
		}
	}
	if err := os.WriteFile(src, []byte(".claude/skills\n; old/../.claude\n.claude/skills/Synced\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	list, cleanup, err := peerHomeUntrackedList(cfg, src, true)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	dst := t.TempDir()
	args := append(peerHomeAdditiveArgs(cfg, list, false, false), local+"/", dst+"/")
	if out, err := osexec.Command(cfg.rsyncBin(), args...).CombinedOutput(); err != nil {
		t.Fatalf("additive rsync: %v\n%s", err, out)
	}
	if _, err := os.Lstat(filepath.Join(dst, ".claude/skills/a/SKILL.md")); err != nil {
		t.Fatalf("listed sibling not copied in place: %v", err)
	}
	for _, rel := range []string{".claude/skills/synced", ".claude/skills/Synced", "skills", "Synced"} {
		if _, err := os.Lstat(filepath.Join(dst, rel)); !os.IsNotExist(err) {
			t.Errorf("additive pass copied %s: %v", rel, err)
		}
	}
	for _, rel := range []string{".Claude/Skills/SYNCED/x", ".claude/skills/synced"} {
		if !skippedPeerHomeRel(rel) {
			t.Errorf("skippedPeerHomeRel(%q) = false", rel)
		}
	}
}

// #538: a tracked list holding only skipped entries has no plan, so no plan
// commits the baseline. A complete two-way run still retires the skipped
// keys and keeps the others; one-way runs and previews leave it unchanged.
func TestPeerHomeTrackedRetiresSkippedKeysWithEmptyList(t *testing.T) {
	cfg, _, _, _ := peerHomeTrackedFixture(t, ".claude/skills/synced\n")
	seed := map[string]Fingerprint{
		".claude/skills/synced/a/SKILL.md": {Size: 1, Sha: "a"},
		".claude/skills/Synced/b/SKILL.md": {Size: 1, Sha: "b"},
		".claude/keep.md":                  {Size: 2, Sha: "k"},
	}
	seedPeerHomeBaseline(t, cfg, seed)
	file := peerHomeBaselineFile(cfg.LocalPaths)
	for _, run := range []struct{ dry, push, pull bool }{{true, false, false}, {false, true, false}, {false, false, true}} {
		if complete, tp, err := peerHomeTrackedSync(context.Background(), peerScheduleRunner(false), peerScheduleRunner(false), cfg, nil, run.dry, run.push, run.pull); err != nil || !complete || tp != nil {
			t.Fatalf("%+v: complete=%v tp=%v err=%v", run, complete, tp, err)
		}
		if got, err := LoadBaselineManifest(file); err != nil || len(got) != len(seed) {
			t.Fatalf("%+v changed the baseline: %v, %v", run, got, err)
		}
	}
	if _, _, err := peerHomeTrackedSync(context.Background(), peerScheduleRunner(false), peerScheduleRunner(false), cfg, nil, false, false, false); err != nil {
		t.Fatal(err)
	}
	got, err := LoadBaselineManifest(file)
	if err != nil || len(got) != 1 || got[".claude/keep.md"].Sha != "k" {
		t.Fatalf("two-way baseline = %v, %v", got, err)
	}
	if ready, err := peerHomeBaselineReady(cfg); err != nil || !ready {
		t.Fatalf("target marker lost: %v, %v", ready, err)
	}
}

// #538: the tracked list ends records at LF only, so a CR never splits one
// entry into two; a CR inside an entry is refused, a CRLF ending is not.
func TestPeerHomeTrackedListCarriageReturn(t *testing.T) {
	list := filepath.Join(t.TempDir(), "tracked")
	if err := os.WriteFile(list, []byte("report\rnotes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := readPeerHomeTrackedEntries(list, filepath.Dir(list)); err == nil || !strings.Contains(err.Error(), "carriage return") {
		t.Fatalf("report<CR>notes = %v, %v", got, err)
	}
	if err := os.WriteFile(list, []byte("report\r\n  notes \r\n# c\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := readPeerHomeTrackedEntries(list, filepath.Dir(list)); err != nil || strings.Join(got, ",") != "report,notes" {
		t.Fatalf("CRLF list = %v, %v", got, err)
	}
}

func TestPeerHomeExcludedAliasSelectionMatchesRsync(t *testing.T) {
	for _, alias := range []string{
		".claude/skills/ſynced",
		".claude/sKills/synced",
		".CLAUDE/Skills/SyNcEd",
	} {
		t.Run(alias, func(t *testing.T) {
			cfg, paths, local, peer := peerHomeTrackedFixture(t, "")
			const canonical = ".claude/skills/synced"
			const allowed = ".claude/skills/keep/SKILL.md"
			for _, home := range []string{local, peer} {
				writePeerHomeFile(t, home, canonical+"/SKILL.md", "account managed", peerHomeFixedTime)
				writePeerHomeFile(t, home, allowed, "keep", peerHomeFixedTime)
			}
			excluded, err := os.Stat(filepath.Join(local, canonical))
			if err != nil {
				t.Fatal(err)
			}
			if info, err := os.Stat(filepath.Join(local, alias)); err != nil || !os.SameFile(excluded, info) {
				t.Skip("fixture volume does not resolve this spelling as an alias")
			}
			skip := peerHomeSelectionExclusion(local)
			if !skip(alias+"/SKILL.md") || !skip(alias+"/missing.md") || skip(allowed) {
				t.Fatal("Go selection did not distinguish the excluded ancestor from its sibling")
			}
			list := PeerHomeTrackedFile(paths)
			body := alias + "/SKILL.md\n" + allowed + "\n"
			writePeerHomeFile(t, paths.StoreDir, filepath.Base(list), body, peerHomeFixedTime)
			seedPeerHomeBaseline(t, cfg, map[string]Fingerprint{
				alias + "/SKILL.md": peerHomeFP(t, local, alias+"/SKILL.md"),
				allowed:             peerHomeFP(t, local, allowed),
			})
			tp, err := planPeerHomeTracked(context.Background(), peerScheduleRunner(false), cfg, nil, false)
			if err != nil || tp == nil {
				t.Fatalf("tracked plan = %+v, %v", tp, err)
			}
			remote, next := tp.plan.RemoteBefore, tp.plan.NextBaseline
			if len(remote) != 1 || !remote[allowed].Present || len(next) != 1 || !next[allowed].Present ||
				tp.plan.HasChanges() || tp.plan.HasConflicts() {
				t.Fatalf("excluded alias reached the tracked plan: %+v", tp.plan)
			}
			if err := os.Remove(list); err != nil {
				t.Fatal(err)
			}
			list = PeerHomePathsFile(paths)
			writePeerHomeFile(t, paths.StoreDir, filepath.Base(list), body, peerHomeFixedTime)
			effective, cleanup, err := peerHomeUntrackedList(cfg, list, true)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			dst := t.TempDir()
			args := append(peerHomeAdditiveArgs(cfg, effective, false, false), local+"/", dst+"/")
			if out, err := osexec.Command(cfg.rsyncBin(), args...).CombinedOutput(); err != nil {
				t.Fatalf("additive rsync: %v\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(dst, allowed)); err != nil {
				t.Fatalf("sibling did not transfer: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dst, alias, "SKILL.md")); !os.IsNotExist(err) {
				t.Fatalf("excluded alias transferred: %v", err)
			}
		})
	}
}

func TestPeerHomeSelectionMissingAlias(t *testing.T) {
	skip := peerHomeSelectionExclusion(t.TempDir())
	if !skip(".claude/skills/ſynced/missing") || !skip(".claude/sKills/synced/missing") {
		t.Fatal("unresolved aliases must be withheld before contacting the peer")
	}
	if skip(".claude/skills/other/missing") {
		t.Fatal("an unrelated remote-only path was withheld")
	}
}

func TestPeerHomeExcludedAncestorAliasRefusesBothPasses(t *testing.T) {
	const canonical = ".claude/skills"
	const excluded = canonical + "/synced/SKILL.md"
	const sibling = canonical + "/keep/SKILL.md"
	for _, alias := range []string{".claude/ſkills", ".claude/sKills"} {
		t.Run(alias, func(t *testing.T) {
			cfg, paths, local, peer := peerHomeTrackedFixture(t, alias+"\n")
			for _, home := range []string{local, peer} {
				writePeerHomeFile(t, home, excluded, "account-managed", peerHomeFixedTime)
				writePeerHomeFile(t, home, sibling, "keep", peerHomeFixedTime)
			}
			runner := peerScheduleRunner(false)
			ctx := context.Background()
			expectRefusal := func(err error) {
				t.Helper()
				if err == nil || !strings.Contains(err.Error(), "contains excluded account-managed skills") ||
					!strings.Contains(err.Error(), "replace that entry with "+fmt.Sprintf("%q", canonical)) {
					t.Fatalf("expected actionable ancestor refusal, got %v", err)
				}
			}
			tp, err := planPeerHomeTracked(ctx, runner, cfg, nil, false)
			expectRefusal(err)
			if tp != nil {
				t.Fatalf("alias reached the tracked plan: %+v", tp)
			}
			if _, err := os.Stat(peerHomeBaselineFile(paths)); !os.IsNotExist(err) {
				t.Fatalf("alias wrote a tracked baseline: %v", err)
			}
			if err := os.Remove(PeerHomeTrackedFile(paths)); err != nil {
				t.Fatal(err)
			}
			additive := PeerHomePathsFile(paths)
			writePeerHomeFile(t, paths.StoreDir, filepath.Base(additive), alias+"\n", peerHomeFixedTime)
			list, _, err := peerHomeUntrackedList(cfg, additive, true)
			expectRefusal(err)
			if list != "" {
				t.Fatalf("alias reached the additive rsync list: %q", list)
			}

			// The suggested spelling keeps the other paths in both passes.
			writePeerHomeFile(t, paths.StoreDir, filepath.Base(PeerHomeTrackedFile(paths)), canonical+"\n", peerHomeFixedTime)
			tp, err = planPeerHomeTracked(ctx, runner, cfg, nil, false)
			if err != nil || tp == nil {
				t.Fatalf("canonical tracked plan: %+v, %v", tp, err)
			}
			for _, snapshot := range []PeerSnapshot{tp.local, tp.plan.RemoteBefore, tp.plan.NextBaseline} {
				if len(snapshot) != 1 || !snapshot[sibling].Present {
					t.Fatalf("tracked snapshot must hold only the sibling: %v", snapshot)
				}
			}
			if err := os.Remove(PeerHomeTrackedFile(paths)); err != nil {
				t.Fatal(err)
			}
			writePeerHomeFile(t, paths.StoreDir, filepath.Base(additive), canonical+"\n", peerHomeFixedTime)
			list, cleanup, err := peerHomeUntrackedList(cfg, additive, true)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			dst := t.TempDir()
			args := append(peerHomeAdditiveArgs(cfg, list, false, false), local+"/", dst+"/")
			if out, err := osexec.Command(cfg.rsyncBin(), args...).CombinedOutput(); err != nil {
				t.Fatalf("additive rsync: %v\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(dst, sibling)); err != nil {
				t.Fatalf("sibling did not transfer: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dst, excluded)); !os.IsNotExist(err) {
				t.Fatalf("excluded entry transferred: %v", err)
			}
		})
	}
}

func TestPeerHomeExcludedDirectoryThroughSymlinks(t *testing.T) {
	for _, tc := range []struct {
		name, link, target, covering, excluded string
	}{
		{"claude target at a different depth", ".claude", "dotfiles/claude", "dotfiles", "dotfiles/claude/skills/synced"},
		{"skills is a leaf link", ".claude/skills", "../dev/skills", "dev/skills", "dev/skills/synced"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sibling := filepath.Join(filepath.Dir(tc.excluded), "keep", "SKILL.md")
			cfg, paths, local, peer := peerHomeTrackedFixture(t, tc.covering+"\n")
			pinned := PeerHomeTrackedFile(paths)
			additive := PeerHomePathsFile(paths)
			for _, home := range []string{local, peer} {
				writePeerHomeFile(t, home, tc.excluded+"/SKILL.md", "account-managed", peerHomeFixedTime)
				writePeerHomeFile(t, home, sibling, "keep", peerHomeFixedTime)
				writePeerHomeLink(t, home, tc.link, tc.target)
			}
			ctx := context.Background()
			probe := peerScheduleRunner(false)
			tp, err := planPeerHomeTracked(ctx, probe, cfg, nil, false)
			if tp != nil || err == nil || !strings.Contains(err.Error(), "list the sibling paths you want to sync individually, outside "+fmt.Sprintf("%q", tc.excluded)) ||
				strings.Contains(err.Error(), "replace that entry with") {
				t.Fatalf("expected usable sibling advice with no tracked plan, got %+v, %v", tp, err)
			}
			if _, err := os.Stat(peerHomeBaselineFile(paths)); !os.IsNotExist(err) {
				t.Fatalf("refused plan wrote a baseline: %v", err)
			}

			// Follow the advice and keep a sibling. Existing direct entries
			// and baseline aliases of the excluded subtree must still retire.
			direct := tc.excluded + "/SKILL.md"
			if err := ValidatePeerHomePathSelection(local, pinned, direct+"\n", true); err == nil {
				t.Fatal("setter accepted the resolved excluded path")
			}
			alias := "alternate"
			writePeerHomeLink(t, local, alias, tc.excluded)
			seedPeerHomeBaseline(t, cfg, map[string]Fingerprint{
				direct: peerHomeFP(t, local, direct),
			})
			body := sibling + "\n" + direct + "\n" + alias + "/SKILL.md\n"
			writePeerHomeFile(t, paths.StoreDir, filepath.Base(pinned), body, peerHomeFixedTime)
			tp, err = planPeerHomeTracked(ctx, probe, cfg, nil, false)
			if err != nil || tp == nil {
				t.Fatalf("sibling tracked plan: %+v, %v", tp, err)
			}
			for _, snapshot := range []PeerSnapshot{tp.local, tp.plan.RemoteBefore, tp.plan.NextBaseline} {
				if len(snapshot) != 1 || !snapshot[sibling].Present {
					t.Fatalf("tracked snapshot must hold only the sibling: %v", snapshot)
				}
			}
			if complete, _, err := peerHomeTrackedSync(ctx, probe, probe, cfg, nil, false, false, false); err != nil || !complete {
				t.Fatalf("tracked sync after following advice: complete=%v, err=%v", complete, err)
			}
			if baseline, err := LoadBaselineManifest(peerHomeBaselineFile(paths)); err != nil || len(baseline) != 1 || baseline[sibling].Size == 0 {
				t.Fatalf("tracked baseline = %v, %v", baseline, err)
			}

			if err := os.Remove(pinned); err != nil {
				t.Fatal(err)
			}
			writePeerHomeFile(t, paths.StoreDir, filepath.Base(additive), tc.covering+"\n", peerHomeFixedTime)
			if list, _, err := peerHomeUntrackedList(cfg, additive, true); list != "" || err == nil ||
				!strings.Contains(err.Error(), "list the sibling paths you want to sync individually") {
				t.Fatalf("covering alias reached additive input: %q, %v", list, err)
			}
			writePeerHomeFile(t, paths.StoreDir, filepath.Base(additive), body, peerHomeFixedTime)
			list, cleanup, err := peerHomeUntrackedList(cfg, additive, true)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			dst := t.TempDir()
			args := append(peerHomeAdditiveArgs(cfg, list, false, false), local+"/", dst+"/")
			if out, err := osexec.Command(cfg.rsyncBin(), args...).CombinedOutput(); err != nil {
				t.Fatalf("additive rsync: %v\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(dst, sibling)); err != nil {
				t.Fatalf("sibling did not transfer: %v", err)
			}
			for _, rel := range []string{direct, alias + "/SKILL.md"} {
				if _, err := os.Stat(filepath.Join(dst, rel)); !os.IsNotExist(err) {
					t.Fatalf("excluded entry %s transferred: %v", rel, err)
				}
			}
		})
	}
}

func TestPeerOnlyExcludedAliasesStayOutOfHostPasses(t *testing.T) {
	for _, tc := range []struct {
		link, target, listed, excluded string
	}{
		{".claude", "dotfiles/claude", "dotfiles", "dotfiles/claude/skills/synced"},
		{".claude/skills", "../dev/skills", "dev", "dev/skills/synced"},
	} {
		for _, tracked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/tracked=%t", tc.link, tracked), func(t *testing.T) {
				cfg, paths, local, peer := peerHomeTrackedFixture(t, "")
				list := PeerHomePathsFile(paths)
				if tracked {
					list = PeerHomeTrackedFile(paths)
				}
				writePeerHomeFile(t, paths.StoreDir, filepath.Base(list), tc.listed+"\n", peerHomeFixedTime)
				localExcluded := tc.excluded + "/local-only.md"
				peerExcluded := tc.excluded + "/peer-only.md"
				if !tracked {
					// A skipped tracked entry must not take ownership of
					// the additive list's covering directory or its siblings.
					writePeerHomeFile(t, paths.StoreDir, filepath.Base(PeerHomeTrackedFile(paths)), peerExcluded+"\n", peerHomeFixedTime)
				}
				localSibling := filepath.Dir(tc.excluded) + "/from-local.md"
				peerSibling := filepath.Dir(tc.excluded) + "/from-peer.md"
				writePeerHomeFile(t, local, localExcluded, "local account data", peerHomeFixedTime)
				writePeerHomeFile(t, peer, peerExcluded, "peer account data", peerHomeFixedTime)
				writePeerHomeFile(t, local, localSibling, "local sibling", peerHomeFixedTime)
				writePeerHomeFile(t, peer, peerSibling, "peer sibling", peerHomeFixedTime)
				writePeerHomeLink(t, peer, tc.link, tc.target)
				skipped, peerNeedsSelections := PeerSkippedHomePaths(peer)
				localSkipped, localNeedsSelections := PeerSkippedHomePaths(local)
				if len(skipped) != 1 || skipped[0] != tc.excluded || len(localSkipped) != 0 || !peerNeedsSelections || localNeedsSelections {
					t.Fatalf("unexpected local/peer physical exclusion: %v / %v", localSkipped, skipped)
				}
				status := fmt.Sprintf(
					`{"schemaVersion":%d,"kind":"peer","dotVersion":"9.9.9 (fake)","skippedHomePaths":[%q],"profile":{"configured":true,"owner":%q,"workspacePath":%q,"target":{"path":%q}}}`,
					PeerStatusSchemaVersion, skipped[0], cfg.Owner, cfg.Target.Path, strings.TrimRight(cfg.LocalPath, "/"))
				installFakePeerHomeSSH(t, status, peer)
				if tracked {
					seedPeerHomeBaseline(t, cfg, map[string]Fingerprint{
						peerExcluded: peerHomeFP(t, peer, peerExcluded),
					})
				}
				runner := peerScheduleRunner(false)
				ctx := context.Background()
				diff, err := PeerDiff(ctx, PeerDiffOptions{Config: cfg, Probe: runner, Itemize: true})
				if err != nil || diff == nil || diff.Items == nil {
					t.Fatalf("peer diff: %+v, %v", diff, err)
				}
				for _, item := range diff.Items.Items {
					if underTrackedEntry(item.Path, skipped) {
						t.Fatalf("excluded path reached the diff plan: %+v", item)
					}
				}
				res, err := PeerSync(ctx, PeerSyncOptions{Config: cfg, Runner: runner, Probe: runner, Itemize: true})
				if err != nil || res == nil || res.Plan == nil || !res.Complete {
					t.Fatalf("peer sync: %+v, %v", res, err)
				}
				for _, item := range res.Plan.Items {
					if underTrackedEntry(item.Path, skipped) {
						t.Fatalf("excluded path reached the sync plan: %+v", item)
					}
				}
				for _, check := range []struct{ home, missing, sibling, want string }{
					{local, peerExcluded, peerSibling, "peer sibling"},
					{peer, localExcluded, localSibling, "local sibling"},
				} {
					if _, err := os.Stat(filepath.Join(check.home, check.missing)); !os.IsNotExist(err) {
						t.Fatalf("excluded file %q transferred: %v", check.missing, err)
					}
					if got, err := os.ReadFile(filepath.Join(check.home, check.sibling)); err != nil || string(got) != check.want {
						t.Fatalf("sibling %q did not transfer: %q, %v", check.sibling, got, err)
					}
				}
				if tracked {
					baseline, err := LoadBaselineManifest(peerHomeBaselineFile(paths))
					if err != nil || len(baseline) != 2 || baseline[localSibling].Size == 0 || baseline[peerSibling].Size == 0 {
						t.Fatalf("tracked baseline = %v, %v", baseline, err)
					}
				}
				if len(cfg.peerSkippedHomePaths) != 0 {
					t.Fatalf("status roots leaked past the run: %v", cfg.peerSkippedHomePaths)
				}
			})
		}
	}
}

// TestPeerHomeSelectionProbeProcess serves the selection query in the fake
// SSH peer. The CLI test exercises the status command's request decoding.
func TestPeerHomeSelectionProbeProcess(t *testing.T) {
	raw := os.Getenv(PeerStatusHomeSelectionsEnv)
	if raw == "" {
		return
	}
	var entries []string
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		t.Fatal(err)
	}
	skips, err := PeerHomeSelectionSkips(os.Getenv("HOME"), entries)
	if err != nil {
		t.Fatal(err)
	}
	if skips == nil {
		skips = []string{}
	}
	if err := json.NewEncoder(os.Stdout).Encode(skips); err != nil {
		t.Fatal(err)
	}
	os.Exit(0)
}

func TestPeerHomeExclusionAliases(t *testing.T) {
	for _, name := range []string{"outside-home", "line-separator", "unrelated-selection", "in-home", "in-home-tracked", "canonical-root", "unrelated-in-home", "non-directory-parent"} {
		t.Run(name, func(t *testing.T) {
			cfg, paths, local, peer := peerHomeTrackedFixture(t, "")
			root := t.TempDir()
			inHome := name == "in-home" || name == "in-home-tracked" || name == "canonical-root" || name == "unrelated-in-home" || name == "non-directory-parent"
			if inHome {
				root = filepath.Join(peer, "real")
			}
			if name == "line-separator" {
				root = filepath.Join(peer, "dir", "with\nseparator")
			}
			if name == "canonical-root" {
				root = filepath.Join(peer, ".claude")
			}
			writePeerHomeFile(t, root, "skills/synced/peer-only.md", "peer skills", peerHomeFixedTime)
			if name != "canonical-root" {
				writePeerHomeLink(t, peer, ".claude", root)
			}
			const excluded = "alias/skills/synced"
			listed := "alias/skills"
			if !inHome {
				listed += "/"
			}
			trackedExcluded := name == "in-home-tracked" || (!inHome && name != "unrelated-selection")
			switch name {
			case "unrelated-selection":
				listed = "other"
			case "unrelated-in-home", "non-directory-parent":
				listed = "other/skills"
				writePeerHomeFile(t, peer, "unrelated/skills/peer.md", "peer sibling", peerHomeFixedTime)
				writePeerHomeLink(t, peer, "other", "unrelated")
			default:
				writePeerHomeLink(t, peer, "alias", root)
			}
			// Keep tracked siblings in a separate selection so both host
			// passes run without the tracked symlink-ancestor hold.
			const tracked = "tracked/sibling"
			trackedEntries := tracked + "\n"
			if trackedExcluded {
				trackedEntries += excluded + "\n"
			}
			writePeerHomeFile(t, paths.StoreDir, filepath.Base(PeerHomeTrackedFile(paths)), trackedEntries, peerHomeFixedTime)
			const blocked = "regular-file/child"
			additiveEntries := listed + "\n"
			if name == "non-directory-parent" {
				writePeerHomeFile(t, peer, "regular-file", "not a directory", peerHomeFixedTime)
				additiveEntries += blocked + "\n"
			}
			writePeerHomeFile(t, paths.StoreDir, filepath.Base(PeerHomePathsFile(paths)), additiveEntries, peerHomeFixedTime)
			listed = strings.TrimSuffix(listed, "/")
			writePeerHomeFile(t, local, listed+"/local.md", "local sibling", peerHomeFixedTime)
			writePeerHomeFile(t, peer, listed+"/peer.md", "peer sibling", peerHomeFixedTime)
			writePeerHomeFile(t, local, tracked, "tracked sibling", peerHomeFixedTime)
			writePeerHomeFile(t, local, excluded+"/local-only.md", "local skills", peerHomeFixedTime)
			if trackedExcluded {
				seedPeerHomeBaseline(t, cfg, map[string]Fingerprint{
					excluded + "/local-only.md": peerHomeFP(t, local, excluded+"/local-only.md"),
				})
			}

			skips, needed := PeerSkippedHomePaths(peer)
			var wantSkips []string
			if inHome && name != "canonical-root" {
				wantSkips = []string{"real/skills/synced"}
			}
			if !needed || !slices.Equal(skips, wantSkips) {
				t.Fatalf("status roots = %q, want %q; selection query needed = %v", skips, wantSkips, needed)
			}
			binary, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("DOT_TEST_PEER_PROBE_BINARY", binary)
			skipJSON, err := json.Marshal(skips)
			if err != nil {
				t.Fatal(err)
			}
			status := fmt.Sprintf(
				`{"schemaVersion":%d,"kind":"peer","dotVersion":"9.9.9 (fake)","homeSelectionsNeeded":%t,"skippedHomePaths":%s,"profile":{"configured":true,"owner":%q,"workspacePath":%q,"target":{"path":%q}}}`,
				PeerStatusSchemaVersion, needed, skipJSON, cfg.Owner, cfg.Target.Path, strings.TrimRight(cfg.LocalPath, "/"))
			installFakePeerHomeSSH(t, status, peer)
			runner := peerScheduleRunner(false)
			ctx := context.Background()
			if name == "non-directory-parent" {
				aliases, err := PeerHomeSelectionSkips(peer, []string{listed, blocked})
				if err != nil || len(aliases) != 0 {
					t.Fatalf("alias check should leave the conflicting selection alone: %q, %v", aliases, err)
				}
				_, err = PeerSync(ctx, PeerSyncOptions{Config: cfg, Runner: runner, Probe: runner})
				var cmdErr *dotexec.CmdError
				if !errors.As(err, &cmdErr) || cmdErr.ExitCode != 23 ||
					!strings.Contains(cmdErr.Details(), blocked) || !strings.Contains(cmdErr.Details(), "Not a directory") {
					t.Fatalf("expected rsync to report the conflict, got %v", err)
				}
				return
			}
			diff, err := PeerDiff(ctx, PeerDiffOptions{Config: cfg, Probe: runner, Itemize: true})
			if err != nil || diff == nil || diff.Items == nil {
				t.Fatalf("peer diff: %+v, %v", diff, err)
			}
			for _, item := range diff.Items.Items {
				if underTrackedEntry(item.Path, []string{excluded}) {
					t.Errorf("excluded path reached the diff plan: %+v", item)
				}
			}
			res, err := PeerSync(ctx, PeerSyncOptions{Config: cfg, Runner: runner, Probe: runner, Itemize: true})
			if err != nil || res == nil || !res.Complete {
				t.Fatalf("peer sync: %+v, %v", res, err)
			}
			for _, check := range []struct{ home, rel, want string }{
				{local, listed + "/peer.md", "peer sibling"},
				{peer, listed + "/local.md", "local sibling"},
				{peer, tracked, "tracked sibling"},
			} {
				if body, err := os.ReadFile(filepath.Join(check.home, check.rel)); err != nil || string(body) != check.want {
					t.Fatalf("sibling %q: %q, %v", check.rel, body, err)
				}
			}
			for _, absent := range []string{
				filepath.Join(local, excluded, "peer-only.md"),
				filepath.Join(peer, excluded, "local-only.md"),
				filepath.Join(root, "skills/synced/local-only.md"),
			} {
				if _, err := os.Lstat(absent); !os.IsNotExist(err) {
					t.Errorf("excluded file %q transferred: %v", absent, err)
				}
			}
			baseline, err := LoadBaselineManifest(peerHomeBaselineFile(paths))
			if err != nil || len(baseline) != 1 || baseline[tracked].Size == 0 {
				t.Fatalf("tracked baseline = %v, %v", baseline, err)
			}
		})
	}
}

func TestPeerSelectionCannotSpellExcludedRoot(t *testing.T) {
	home := t.TempDir()
	writePeerHomeFile(t, home, "dir/with\nseparator/skills/synced/skill", "skills", peerHomeFixedTime)
	writePeerHomeLink(t, home, ".claude", "dir/with\nseparator")
	if _, err := PeerHomeSelectionSkips(home, []string{"dir"}); err == nil ||
		!strings.Contains(err.Error(), "line separator") || !strings.Contains(err.Error(), "list the sibling paths individually") {
		t.Fatalf("expected actionable refusal, got %v", err)
	}
}

func TestPeerHomeSelectionQueryRefusals(t *testing.T) {
	nonUTF8 := "alias-" + string([]byte{255})
	for _, tc := range []struct {
		name, entry, script, want string
	}{
		{"invalid entry", nonUTF8, "exit 42", "is not valid UTF-8 and cannot be sent to the peer"},
		{"invalid reply", "alias", "printf '%s' '" + `["` + nonUTF8 + `"]` + "'", "selection report is not valid UTF-8"},
		{"peer refusal", "alias/skills", "echo 'cannot resolve listed entry: not a directory; list sibling paths individually' >&2; exit 1", "cannot resolve listed entry: not a directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			writeStub(t, filepath.Join(bin, "ssh"), "#!/bin/sh\n"+tc.script+"\n")
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			cfg := &Config{
				Home:      t.TempDir(),
				Target:    Target{Kind: TargetSSH, Host: "fake-peer"},
				remoteDot: &remoteDot{Path: "dot"},
				homeLists: &peerHomeLists{additive: []string{tc.entry}},
			}
			err := resolvePeerHomeSelectionSkips(context.Background(), peerScheduleRunner(false), cfg, true)
			if err == nil || !strings.Contains(err.Error(), tc.want) ||
				strings.Contains(err.Error(), PeerStatusHomeSelectionsEnv) {
				t.Fatalf("unexpected query error: %v", err)
			}
		})
	}
}

func TestPeerHomeSelectionResolutionIdentifiesFailingPath(t *testing.T) {
	home := t.TempDir()
	external := t.TempDir()
	writePeerHomeFile(t, external, "skills/synced/SKILL.md", "skills", peerHomeFixedTime)
	writePeerHomeLink(t, home, ".claude", external)
	writePeerHomeFile(t, home, "file", "not a directory", peerHomeFixedTime)
	writePeerHomeLink(t, home, "cycle", "cycle")
	_, err := PeerHomeSelectionSkips(home, []string{"cycle/child"})
	if err == nil || !strings.Contains(err.Error(), "cannot resolve listed entry \"cycle/child\"") ||
		!strings.Contains(err.Error(), "too many links") {
		t.Fatalf("expected listed entry resolution error, got %v", err)
	}
	writePeerHomeLink(t, home, ".claude", filepath.Join(home, "file"))
	_, err = PeerHomeSelectionSkips(home, []string{"other"})
	if err == nil || !strings.Contains(err.Error(), "cannot resolve the synced skills root") || !errors.Is(err, unix.ENOTDIR) {
		t.Fatalf("expected skills root resolution error, got %v", err)
	}
}

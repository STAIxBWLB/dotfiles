package cli

import "testing"

// A diff only reports, so it creates no peer store either (#823).
func TestPeerDiffWritesNothingWithoutAStore(t *testing.T) {
	f := newSyncCLIFixture(t)
	before := snapshotTree(t, f.home)
	if _, _, err := runDotForTest("peer", "diff", "--home", f.home); err == nil {
		t.Error("a diff without a peer target reported no error")
	}
	for _, line := range addedSnapshotLines(before, snapshotTree(t, f.home)) {
		t.Errorf("dot peer diff wrote %s", snapshotLinePath(line))
	}
}

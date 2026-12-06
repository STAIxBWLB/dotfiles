// Moved out of the cli package with the inventory machinery it covers
// (plan 03-05, D-13). Assertions are unchanged.
package syncer

import (
	"strings"
	"testing"
	"time"

	"golang.org/x/text/unicode/norm"
)

func TestParsePeerRemoteInventoryAcceptsSpacesAndKorean(t *testing.T) {
	stdout := "@@12\t2026/08/10-12:34:56\t자료/한글 파일.txt\n" +
		"@@0\t2026/08/10-12:34:56\t자료/\n"
	got, err := parsePeerRemoteInventory(stdout, time.FixedZone("peer", 9*60*60), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	file, ok := got["자료/한글 파일.txt"]
	if !ok || !file.Present || file.FP.Size != 12 {
		t.Fatalf("inventory = %#v", got)
	}
}

func TestParsePeerRemoteInventoryRejectsMalformedOrUnsafeRecords(t *testing.T) {
	for _, stdout := range []string{
		"warning continuation\n",
		"@@1\t2026/08/10-12:34:56\t../escape.txt\n",
		"@@1\t2026/08/10-12:34:56\t/absolute.txt\n",
		"@@1\t2026/08/10-12:34:56\ta/../escape.txt\n",
		"@@-1\t2026/08/10-12:34:56\tbad.txt\n",
		"@@1\tbad-time\tbad.txt\n",
		"@@1\t2026/08/10-12:34:56\ttab\tname.txt\n",
		"@@1\t2026/08/10-12:34:56\tdup.txt\n@@1\t2026/08/10-12:34:56\tdup.txt\n",
	} {
		if _, err := parsePeerRemoteInventory(stdout, time.UTC, nil, false); err == nil {
			t.Errorf("accepted unsafe inventory %q", stdout)
		} else if !strings.Contains(err.Error(), "peer inventory") {
			t.Errorf("unexpected error %v", err)
		}
	}
}

func TestParsePeerRemoteInventoryIgnoresUnknownNonRegularButRejectsBaselineTransition(t *testing.T) {
	stdout := "skipping non-regular file \"links/current\"\n"
	if got, err := parsePeerRemoteInventory(stdout, time.UTC, nil, false); err != nil || len(got) != 0 {
		t.Fatalf("unknown symlink should be outside payload: got=%v err=%v", got, err)
	}
	baseline := map[string]Fingerprint{"links/current": {Size: 1}}
	if _, err := parsePeerRemoteInventory(stdout, time.UTC, baseline, false); err == nil || !strings.Contains(err.Error(), "non-regular on the peer") {
		t.Fatalf("baseline symlink transition error = %v", err)
	}
}

// #523: the receiver's warning landed inside a generator record, right after
// the high bytes of an NFD jamo whose 0x8b byte rsync escapes as \#213.
func TestParsePeerRemoteInventoryRejoinsRecordSplitByWarning(t *testing.T) {
	name := norm.NFD.String("자료/과업지시서.txt")
	cut := strings.Index(name, "\x8b")
	if cut < 0 {
		t.Fatal("test name has no 0x8b byte")
	}
	escaped := name[:cut] + `\#213` + name[cut+1:]
	split := cut + 1 // after the backslash, as in the failing log
	warnings := "skipping non-regular file \"lms/a.csv\"\nskipping non-regular file \"lms/b.csv\"\n"
	stdout := "@@1\t2026/08/10-12:34:56\t" + escaped[:split] + warnings + escaped[split:] + "\n" +
		"@@2\t2026/08/10-12:34:56\tnext.txt\n"
	got, err := parsePeerRemoteInventory(stdout, time.UTC, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !got[name].Present || !got["next.txt"].Present {
		t.Fatalf("inventory = %#v", got)
	}
	// The split-out warning still guards the baseline.
	if _, err := parsePeerRemoteInventory(stdout, time.UTC, map[string]Fingerprint{"lms/b.csv": {Size: 1}}, true); err == nil || !strings.Contains(err.Error(), "non-regular on the peer") {
		t.Fatalf("baseline guard lost: %v", err)
	}
	// The split can fall right before the record's own newline.
	if got, err := parsePeerRemoteInventory("@@1\t2026/08/10-12:34:56\tab"+warnings+"\n", time.UTC, nil, false); err != nil || !got["ab"].Present {
		t.Fatalf("split before newline: got=%v err=%v", got, err)
	}
	// A warning whose path holds the phrase is still split out whole and
	// still guards the baseline.
	inner := "skipping non-regular file \"dir/skipping non-regular file notes\"\n"
	if _, err := parsePeerRemoteInventory("@@1\t2026/08/10-12:34:56\tab"+inner+"\n", time.UTC, map[string]Fingerprint{"dir/skipping non-regular file notes": {Size: 1}}, false); err == nil || !strings.Contains(err.Error(), "non-regular on the peer") {
		t.Fatalf("warning with the phrase in its path: %v", err)
	}
	// A continuation may itself start with the phrase.
	if got, err := parsePeerRemoteInventory("@@1\t2026/08/10-12:34:56\tdocs/"+warnings+"skipping non-regular file notes.txt\n@@2\t2026/08/10-12:34:56\tnext.txt\n", time.UTC, nil, false); err != nil || !got["docs/skipping non-regular file notes.txt"].Present {
		t.Fatalf("continuation starting with the phrase: got=%v err=%v", got, err)
	}
	// A split before an "@@" in the name leaves a continuation that is not a record.
	if got, err := parsePeerRemoteInventory("@@1\t2026/08/10-12:34:56\tdocs/"+warnings+"@@draft.txt\n", time.UTC, nil, false); err != nil || !got["docs/@@draft.txt"].Present {
		t.Fatalf("continuation starting with @@: got=%v err=%v", got, err)
	}
	// A name ending in a quoted warning, split right before that suffix with
	// a warning interleaved, reads two ways: refuse it.
	ambiguous := "@@1\t2026/08/10-12:34:56\tdocs/skipping non-regular file \"fifo\"\nskipping non-regular file \"draft\"\n@@2\t2026/08/10-12:34:56\tnext.txt\n"
	if _, err := parsePeerRemoteInventory(ambiguous, time.UTC, nil, false); err == nil || !strings.Contains(err.Error(), "run the peer command again") {
		t.Fatalf("ambiguous split accepted: %v", err)
	}
	// The warning phrase inside an ordinary name is not a split.
	for _, name := range []string{"notes skipping non-regular file examples.txt", `a skipping non-regular file "b`, `notes skipping non-regular file "draft"`} {
		for _, next := range []string{"", "@@2\t2026/08/10-12:34:56\tnext.txt\n"} {
			got, err := parsePeerRemoteInventory("@@1\t2026/08/10-12:34:56\t"+name+"\n"+next, time.UTC, nil, false)
			if err != nil || !got[name].Present {
				t.Fatalf("ordinary name %q: got=%v err=%v", name, got, err)
			}
		}
	}
}

func TestParsePeerRemoteInventoryRequiresNFDWhenMigrationIsMarked(t *testing.T) {
	nfc := "@@1\t2026/08/10-12:34:56\t자료/카페.txt\n"
	if _, err := parsePeerRemoteInventory(nfc, time.UTC, nil, true); err == nil || !strings.Contains(err.Error(), "not NFD-normalized") {
		t.Fatalf("NFC inventory error = %v", err)
	}
	nfd := "@@1\t2026/08/10-12:34:56\t" + norm.NFD.String("자료/카페.txt") + "\n"
	if _, err := parsePeerRemoteInventory(nfd, time.UTC, nil, true); err != nil {
		t.Fatalf("NFD inventory rejected: %v", err)
	}
}

func TestValidateRemotePeerStatusRequiresSameCoordinatorAndPair(t *testing.T) {
	cfg := &Config{
		Owner:     "coordinator.local",
		LocalPath: "/Users/test/work/",
		Target:    Target{Kind: TargetSSH, Host: "peer", Path: "/Users/test/work"},
	}
	raw := `{"schemaVersion":1,"kind":"peer","profile":{"configured":true,"workspacePath":"/Users/test/work","owner":"coordinator","target":{"path":"/Users/test/work"}}}`
	if _, err := parseRemotePeerStatus(cfg, raw); err != nil {
		t.Fatalf("matching remote status rejected: %v", err)
	}
	for _, bad := range []string{
		`{"schemaVersion":1,"kind":"peer","profile":{"configured":true,"workspacePath":"/Users/test/work","owner":"other","target":{"path":"/Users/test/work"}}}`,
		`{"schemaVersion":1,"kind":"peer","profile":{"configured":true,"workspacePath":"/wrong","owner":"coordinator","target":{"path":"/Users/test/work"}}}`,
	} {
		if _, err := parseRemotePeerStatus(cfg, bad); err == nil {
			t.Fatalf("unsafe remote status accepted: %s", bad)
		}
	}
}

func TestRemotePeerCommandsResolveLocalAndHomebrewInstalls(t *testing.T) {
	for _, want := range []string{
		`$HOME/.local/bin/dot`,
		`/opt/homebrew/bin/dot`,
		`/usr/local/bin/dot`,
		`command -v dot`,
	} {
		if !strings.Contains(remoteDotProbe(remoteDotCandidates), want) {
			t.Fatalf("remote dot probe missing %q", want)
		}
	}
}

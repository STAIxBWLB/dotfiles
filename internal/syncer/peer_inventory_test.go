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
	stdout := "@@>f+++++++++\t12\t2026/08/10-12:34:56\t자료/한글 파일.txt\n" +
		"@@cd+++++++++\t0\t2026/08/10-12:34:56\t자료/\n"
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
		"@@>f+++++++++\t1\t2026/08/10-12:34:56\t../escape.txt\n",
		"@@>f+++++++++\t1\t2026/08/10-12:34:56\t/absolute.txt\n",
		"@@>f+++++++++\t1\t2026/08/10-12:34:56\ta/../escape.txt\n",
		"@@>f+++++++++\t-1\t2026/08/10-12:34:56\tbad.txt\n",
		"@@>f+++++++++\t1\tbad-time\tbad.txt\n",
		"@@>f+++++++++\t1\t2026/08/10-12:34:56\ttab\tname.txt\n",
		"@@>f+++++++++\t1\t2026/08/10-12:34:56\tdup.txt\n@@>f+++++++++\t1\t2026/08/10-12:34:56\tdup.txt\n",
	} {
		if _, err := parsePeerRemoteInventory(stdout, time.UTC, nil, false); err == nil {
			t.Errorf("accepted unsafe inventory %q", stdout)
		} else if !strings.Contains(err.Error(), "peer inventory") {
			t.Errorf("unexpected error %v", err)
		}
	}
}

func TestParsePeerRemoteInventoryIgnoresUnknownNonRegularButRejectsBaselineTransition(t *testing.T) {
	// -l -D itemizes links, FIFOs, sockets and devices as records (#523).
	for _, item := range []string{"cL+++++++++", "cS+++++++++", "cD+++++++++"} {
		stdout := "@@" + item + "\t7\t2026/08/10-12:34:56\tlinks/current\n"
		if got, err := parsePeerRemoteInventory(stdout, time.UTC, nil, false); err != nil || len(got) != 0 {
			t.Fatalf("%s: unknown non-regular entry should be outside payload: got=%v err=%v", item, got, err)
		}
		baseline := map[string]Fingerprint{"links/current": {Size: 1}}
		if _, err := parsePeerRemoteInventory(stdout, time.UTC, baseline, false); err == nil || !strings.Contains(err.Error(), "non-regular on the peer") {
			t.Fatalf("%s: baseline transition error = %v", item, err)
		}
	}
	// A tracked name with a literal \#ooo is printed with its backslash escaped.
	escaped := "@@cL+++++++++\t7\t2026/08/10-12:34:56\tlinks/a\\#134#123\n"
	if _, err := parsePeerRemoteInventory(escaped, time.UTC, map[string]Fingerprint{`links/a\#123`: {Size: 1}}, false); err == nil || !strings.Contains(err.Error(), "non-regular on the peer") {
		t.Fatalf("escaped baseline transition error = %v", err)
	}
	// An unknown item code, or a type that disagrees with the trailing "/",
	// is a damaged record, not an absent file.
	baseline := map[string]Fingerprint{"docs/a": {Size: 1}}
	for _, record := range []string{"cX+++++++++\t7\t2026/08/10-12:34:56\tnew.txt", "?S+++++++++\t7\t2026/08/10-12:34:56\tdocs/a", ">f+++++++++\t7\t2026/08/10-12:34:56\tdocs/a/", "cd+++++++++\t0\t2026/08/10-12:34:56\tdocs"} {
		if _, err := parsePeerRemoteInventory("@@"+record+"\n", time.UTC, baseline, false); err == nil || !strings.Contains(err.Error(), "malformed rsync record") || !strings.Contains(err.Error(), "dot peer doctor") {
			t.Fatalf("%q accepted: %v", record, err)
		}
	}
	if _, err := parsePeerHomeRemoteInventory("@@cX+++++++++\t7\t2026/08/10-12:34:56\tnew.txt\t\n", nil, nil); err == nil || !strings.Contains(err.Error(), "malformed rsync record") {
		t.Fatalf("tracked-home unknown entry type accepted: %v", err)
	}
	// A warning line no longer belongs in the listing, so it fails closed.
	if _, err := parsePeerRemoteInventory("skipping non-regular file \"links/current\"\n", time.UTC, nil, false); err == nil || !strings.Contains(err.Error(), "unexpected rsync output") || !strings.Contains(err.Error(), "dot peer doctor") {
		t.Fatalf("warning line accepted: %v", err)
	}
}

func TestParsePeerRemoteInventoryRequiresNFDWhenMigrationIsMarked(t *testing.T) {
	nfc := "@@>f+++++++++\t1\t2026/08/10-12:34:56\t자료/카페.txt\n"
	if _, err := parsePeerRemoteInventory(nfc, time.UTC, nil, true); err == nil || !strings.Contains(err.Error(), "not NFD-normalized") {
		t.Fatalf("NFC inventory error = %v", err)
	}
	nfd := "@@>f+++++++++\t1\t2026/08/10-12:34:56\t" + norm.NFD.String("자료/카페.txt") + "\n"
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

func TestRemotePeerStatusRefusesUnsafeSkippedHomePaths(t *testing.T) {
	const status = `{"schemaVersion":1,"kind":"peer","profile":{"configured":true}`
	for _, extra := range []string{
		`,"skippedHomePaths":["../outside"]}`,
		`,"skippedHomePaths":["/absolute"]}`,
		`,"skippedHomePaths":["line\nseparator"]}`,
	} {
		if _, err := parseRemotePeerStatusDoc(status + extra); err == nil || !strings.Contains(err.Error(), "invalid skipped home path") {
			t.Fatalf("invalid status exclusion %q: %v", extra, err)
		}
	}
	if doc, err := parseRemotePeerStatusDoc(status + "}"); err != nil || len(doc.SkippedHomePaths) != 0 {
		t.Fatalf("old status document: %+v, %v", doc, err)
	}
}

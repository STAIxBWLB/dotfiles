package syncer

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// The include layer counts the rules that apply, also when include.txt is
// missing and the built-in ones do, and names the letters that keep their case.
func TestFilterReport_CountsIncludeRulesThatApply(t *testing.T) {
	f := newIntakeFixture(t)
	unchanged := func() {}

	if err := os.WriteFile(f.cfg.IncludeFile, []byte("# note\n*.pdf\n\n*.zip\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := includeLayer(t, f, unchanged)
	if want := "2 patterns — " + f.cfg.IncludeFile; got[0] != want {
		t.Errorf("with include.txt: %q, want %q", got[0], want)
	}
	note := strings.Join(got[1:], "\n")
	for _, want := range []string{"brackets", "backslash"} {
		if !strings.Contains(note, want) {
			t.Errorf("letter-case note %q does not mention %s", note, want)
		}
	}

	if err := os.Remove(f.cfg.IncludeFile); err != nil {
		t.Fatal(err)
	}
	defaults, err := LoadDefaultIncludePatterns()
	if err != nil {
		t.Fatal(err)
	}
	got = includeLayer(t, f, unchanged)
	if want := fmt.Sprintf("%d patterns — built-in defaults, no %s", len(defaults), f.cfg.IncludeFile); got[0] != want {
		t.Errorf("without include.txt: %q, want %q", got[0], want)
	}
}

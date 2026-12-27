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
	f.cfg.FilterMode = FilterModeInclude
	detail := func() string {
		t.Helper()
		patterns, err := loadPatternFileOrDefault(f.cfg.IncludeFile, LoadDefaultIncludePatterns)
		if err != nil {
			t.Fatal(err)
		}
		f.cfg.IncludePatterns = patterns
		layers, err := FilterReport(f.cfg)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(layers[9].Detail, "\n")
	}

	if err := os.WriteFile(f.cfg.IncludeFile, []byte("# note\n*.pdf\n\n*.zip\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := detail()
	if !strings.HasPrefix(got, "2 patterns") || !strings.Contains(got, f.cfg.IncludeFile) || strings.Contains(got, "built-in") {
		t.Errorf("with include.txt: %q, want 2 patterns from %s", got, f.cfg.IncludeFile)
	}
	for _, want := range []string{"brackets", "backslash"} {
		if !strings.Contains(got, want) {
			t.Errorf("letter-case note %q does not mention %s", got, want)
		}
	}

	if err := os.Remove(f.cfg.IncludeFile); err != nil {
		t.Fatal(err)
	}
	defaults, err := LoadDefaultIncludePatterns()
	if err != nil {
		t.Fatal(err)
	}
	got = detail()
	if !strings.HasPrefix(got, fmt.Sprintf("%d patterns", len(defaults))) || !strings.Contains(got, "built-in") {
		t.Errorf("without include.txt: %q, want the %d built-in patterns", got, len(defaults))
	}
}

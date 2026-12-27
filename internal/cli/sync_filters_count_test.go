package cli

import "testing"

// rsync reads ; as a comment only in a file it loads itself.
func TestFilterPatternCount_SemicolonComment(t *testing.T) {
	content := "; note\n# note\n*.md\n"
	for kind, want := range map[string]int{"ignore": 1, "Exclude": 1, "allow": 2, "include": 2} {
		if got := filterPatternCount(kind, content); got != want {
			t.Errorf("filterPatternCount(%q) = %d, want %d", kind, got, want)
		}
	}
}

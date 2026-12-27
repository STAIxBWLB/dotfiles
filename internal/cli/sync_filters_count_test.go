package cli

import (
	"strings"
	"testing"
)

// rsync reads ; as a comment only in a file it loads itself.
func TestFilterPatternCount_SemicolonComment(t *testing.T) {
	content := "; note\n# note\n*.md\n"
	for kind, want := range map[string]int{"ignore": 1, "Exclude": 1, "allow": 2, "include": 2} {
		if got := filterPatternCount(kind, content); got != want {
			t.Errorf("filterPatternCount(%q) = %d, want %d", kind, got, want)
		}
	}
}

// The kind selects the file and the secret acknowledgement alike.
func TestSyncFiltersSet_PaddedAllowNeedsAcknowledgement(t *testing.T) {
	goldenSyncFixture(t)
	_, _, err := runGoldenSurface(goldenCase{args: []string{"sync", "filters", "set", " Allow "}, stdin: "id_rsa\n"})
	if err == nil || !strings.Contains(err.Error(), "--ack-secret-exposure") {
		t.Errorf("err = %v, want the acknowledgement refusal", err)
	}
}

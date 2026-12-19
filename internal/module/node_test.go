package module

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

func TestParseFnmHasVersion(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"empty", "", false},
		{"none-text", "No installed Node versions\n", false},
		{"single-version", "* v20.11.0 default\n", true},
		{"plain-version", "v22.5.1\n", true},
		{"multiple-versions", "  v18.19.0\n* v20.11.0 default\n  v22.5.1\n", true},
		{"system-only", "* system\n", false},
		{"non-numeric-suffix", "vX.Y.Z\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseFnmHasVersion(tc.in); got != tc.want {
				t.Fatalf("parseFnmHasVersion(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

const bunfigBody = `# Managed by dotfiles-v2 — do not edit manually
# Isolated layout keeps real package files under node_modules/.bun/, which Spotlight skips.
[install]
linker = "isolated"
`

func bunfigRunContext(t *testing.T) (*RunContext, string) {
	t.Helper()
	rc, _, home := twoHomeRunContext(t, &config.Config{})
	// Keep fnm and npm off PATH so Apply cannot install packages.
	t.Setenv("PATH", t.TempDir())
	return rc, filepath.Join(home, ".bunfig.toml")
}

func TestNodeModule_CheckReportsMissingBunfig(t *testing.T) {
	rc, dest := bunfigRunContext(t)
	res, err := (&NodeModule{}).Check(t.Context(), rc)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	want := "write " + dest
	for _, c := range res.Changes {
		if c.Description == want {
			return
		}
	}
	t.Fatalf("Check did not report the missing global bunfig as %q; changes: %+v", want, res.Changes)
}

func TestNodeModule_ApplyWritesBunfigOnce(t *testing.T) {
	rc, dest := bunfigRunContext(t)
	m := &NodeModule{}

	first, err := m.Apply(t.Context(), rc)
	if err != nil {
		t.Fatalf("first Apply: %v", err)
	}
	if !slices.Contains(first.Messages, "wrote "+dest) {
		t.Errorf("first Apply did not report writing %s; messages: %q", dest, first.Messages)
	}
	body, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("reading the written bunfig: %v", err)
	}
	if string(body) != bunfigBody {
		t.Errorf("bunfig content = %q, want %q", string(body), bunfigBody)
	}
	info, err := os.Stat(dest)
	if err != nil {
		t.Fatalf("stat the written bunfig: %v", err)
	}
	if got := info.Mode().Perm(); got != 0644 {
		t.Errorf("bunfig mode = %04o, want 0644", got)
	}

	// The unrelated missing-npm warning also sets ApplyResult.Changed.
	second, err := m.Apply(t.Context(), rc)
	if err != nil {
		t.Fatalf("second Apply: %v", err)
	}
	if slices.Contains(second.Messages, "wrote "+dest) {
		t.Errorf("second Apply rewrote %s; messages: %q", dest, second.Messages)
	}
	after, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("re-reading the bunfig: %v", err)
	}
	if string(after) != bunfigBody {
		t.Errorf("second Apply changed the bunfig to %q", string(after))
	}

	res, err := m.Check(t.Context(), rc)
	if err != nil {
		t.Fatalf("Check after apply: %v", err)
	}
	if !res.Satisfied || len(res.Changes) != 0 {
		t.Errorf("Check still reports changes after apply: %+v", res.Changes)
	}
}

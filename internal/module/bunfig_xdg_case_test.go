package module

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A volume that ignores letter case answers to every spelling of one directory,
// so an XDG_CONFIG_HOME that spells the selected home in other letter case names
// the same place. Dot writes the bunfig Bun reads there instead of calling the
// directory outside the home and falling back to the file Bun ignores.
func TestBunfigXDGThroughADifferentlyCasedHome(t *testing.T) {
	rc, _ := bunfigRunContext(t)
	home := filepath.Join(t.TempDir(), "CaseHome")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatalf("creating the home: %v", err)
	}
	alias := filepath.Join(filepath.Dir(home), "casehome")
	homeInfo, err := os.Stat(home)
	if err != nil {
		t.Fatalf("stating the home: %v", err)
	}
	aliasInfo, err := os.Stat(alias)
	if err != nil || !os.SameFile(homeInfo, aliasInfo) {
		t.Skip("this volume tells the two spellings of the home apart")
	}

	rc.HomeDir = home
	xdg := filepath.Join(alias, ".config")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	dest := filepath.Join(xdg, ".bunfig.toml")

	res, err := (&NodeModule{}).Apply(t.Context(), rc)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if slices.ContainsFunc(res.Messages, func(m string) bool {
		return strings.Contains(m, "outside the selected home")
	}) {
		t.Errorf("Apply calls %s outside the home %s: %q", xdg, home, res.Messages)
	}
	body, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("reading the bunfig Bun reads under XDG_CONFIG_HOME: %v", err)
	}
	if string(body) != bunfigBody {
		t.Errorf("bunfig content = %q, want %q", string(body), bunfigBody)
	}
}

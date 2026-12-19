package module

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A home reached through a symlink is the same home. With --home naming the
// link and XDG_CONFIG_HOME spelled through the directory that link resolves to,
// Bun reads the bunfig dot writes there, so dot writes that file instead of the
// home fallback and does not call the directory outside the selected home.
func TestBunfigXDGThroughASymlinkedHome(t *testing.T) {
	rc, _ := bunfigRunContext(t)
	resolved := rc.HomeDir
	link := filepath.Join(t.TempDir(), "home-link")
	if err := os.Symlink(resolved, link); err != nil {
		t.Fatalf("symlinking the home: %v", err)
	}
	rc.HomeDir = link
	xdg := filepath.Join(resolved, ".config")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	dest := filepath.Join(xdg, ".bunfig.toml")

	res, err := (&NodeModule{}).Apply(t.Context(), rc)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if slices.ContainsFunc(res.Messages, func(m string) bool {
		return strings.Contains(m, "outside the selected home")
	}) {
		t.Errorf("Apply calls %s outside the home %s resolves to: %q", xdg, link, res.Messages)
	}
	body, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("reading the bunfig Bun reads under XDG_CONFIG_HOME: %v", err)
	}
	if string(body) != bunfigBody {
		t.Errorf("bunfig content = %q, want %q", string(body), bunfigBody)
	}
	if _, err := os.Lstat(filepath.Join(link, ".bunfig.toml")); !os.IsNotExist(err) {
		t.Errorf("dot also wrote the bunfig Bun ignores: %v", err)
	}
}

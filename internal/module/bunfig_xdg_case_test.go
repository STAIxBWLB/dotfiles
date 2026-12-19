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

func TestBunfigXDGMissingHomePreview(t *testing.T) {
	rc, _ := bunfigRunContext(t)
	rc.DryRun, rc.Runner.DryRun = true, true
	parent := t.TempDir()
	// Establish how this volume treats case without creating the future home.
	if err := os.Mkdir(filepath.Join(parent, "Witness"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := os.Stat(filepath.Join(parent, "witness"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	folds := err == nil
	// An empty numbered directory has no name to probe for case aliases.
	if err := os.Mkdir(filepath.Join(parent, "001"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, home, xdg, suffix string
		outside                 bool
	}{
		{"alias", "Future", "future/.Config", ".Config", !folds},
		{"nested alias", "New/Future", "new/future/a/b", "a/b", !folds},
		{"empty parent", "001/Future", "001/future/.config", ".config", !folds},
		{"home itself", "Future", "future", "", !folds},
		{"sibling", "Future", "future-other/.config", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc.HomeDir = filepath.Join(parent, tc.home)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(parent, tc.xdg))
			res, err := (&NodeModule{}).Check(t.Context(), rc)
			if err != nil {
				t.Fatal(err)
			}
			want := filepath.Join(rc.HomeDir, ".bunfig.toml")
			if !tc.outside {
				want = filepath.Join(rc.HomeDir, tc.suffix, ".bunfig.toml")
			}
			if !hasChange(res.Changes, "write "+want) {
				t.Errorf("preview missing write to %s", want)
			}
			warned := slices.ContainsFunc(res.Notes, func(note string) bool {
				return strings.Contains(note, "outside the selected home")
			})
			if warned != tc.outside {
				t.Errorf("outside warning = %t, want %t", warned, tc.outside)
			}
			if _, err := os.Lstat(rc.HomeDir); !os.IsNotExist(err) {
				t.Errorf("preview must leave the home absent, got %v", err)
			}
		})
	}
}

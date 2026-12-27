package syncer

import (
	"fmt"
	"os"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

// includeLayer loads the configuration of f's workspace, calls change, and
// returns the lines the report shows for the include list.
func includeLayer(t *testing.T, f *intakeFixture, change func()) []string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	if err := os.WriteFile(f.cfg.LocalPaths.ConfigFile, []byte("filter_mode: include\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	state := &config.UserState{}
	state.Modules.Gsync.LocalPath = f.local
	cfg, err := ResolveConfigReadOnly(state)
	if err != nil {
		t.Fatal(err)
	}
	change()
	layers, err := FilterReport(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return layers[9].Detail
}

// The source of the include rules is the one they were loaded from, also when
// include.txt goes away or appears after that.
func TestFilterReport_NamesTheSourceTheRulesCameFrom(t *testing.T) {
	defaults, err := LoadDefaultIncludePatterns()
	if err != nil {
		t.Fatal(err)
	}
	f := newIntakeFixture(t)
	write := func() {
		if err := os.WriteFile(f.cfg.IncludeFile, []byte("*.pdf\n*.zip\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	remove := func() {
		if err := os.Remove(f.cfg.IncludeFile); err != nil {
			t.Fatal(err)
		}
	}

	write()
	if got, want := includeLayer(t, f, remove)[0], "2 patterns — "+f.cfg.IncludeFile; got != want {
		t.Errorf("include.txt removed after the load: %q, want %q", got, want)
	}
	want := fmt.Sprintf("%d patterns — built-in defaults, no %s", len(defaults), f.cfg.IncludeFile)
	if got := includeLayer(t, f, write)[0]; got != want {
		t.Errorf("include.txt written after the load: %q, want %q", got, want)
	}
}

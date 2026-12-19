package module

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

// With neither HOME nor DOTFILES_HOME set, the node module must stop before it
// builds a path and tell the caller what to set; a relative destination would
// otherwise land in the working directory.
func TestNodeModuleNeedsAHome(t *testing.T) {
	rc, _, _ := twoHomeRunContext(t, &config.Config{})
	rc.HomeDir = ""
	t.Setenv("PATH", t.TempDir())
	workdir := t.TempDir()
	t.Chdir(workdir)

	m := &NodeModule{}
	for name, run := range map[string]func() error{
		"Check": func() error { _, err := m.Check(t.Context(), rc); return err },
		"Apply": func() error { _, err := m.Apply(t.Context(), rc); return err },
	} {
		t.Run(name, func(t *testing.T) {
			err := run()
			if err == nil {
				t.Fatalf("%s accepted a run without a home", name)
			}
			for _, want := range []string{"set HOME", "--home"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%s error does not name %q: %v", name, want, err)
				}
			}
		})
	}

	if _, err := os.Lstat(filepath.Join(workdir, ".bunfig.toml")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the node module wrote a relative bunfig into the working directory: %v", err)
	}
}

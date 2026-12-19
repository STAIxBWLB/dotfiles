//go:build darwin || linux

package fileutil

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/exec"
)

// A replacement that fails after dot created its temporary file removes that
// file and nothing else: another process's .dot-write-* file in the same
// directory is not dot's to delete.
func TestHomeFileFailedReplacementRemovesOnlyItsTemp(t *testing.T) {
	home := t.TempDir()
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatalf("opening the home: %v", err)
	}
	t.Cleanup(func() { _ = root.Close() })

	path := filepath.Join(home, ".bunfig.toml")
	if err := os.WriteFile(path, []byte("# old\n"), 0o644); err != nil {
		t.Fatalf("writing the old bunfig: %v", err)
	}
	foreign := filepath.Join(home, ".dot-write-other-process")
	if err := os.WriteFile(foreign, []byte("theirs\n"), 0o600); err != nil {
		t.Fatalf("writing another process's temporary file: %v", err)
	}

	renames := 0
	previous := renameHomeFile
	renameHomeFile = func(*os.Root, string, string) error {
		renames++
		return errors.New("rename refused")
	}
	t.Cleanup(func() { renameHomeFile = previous })

	runner := exec.NewRunner(false, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := EnsureHomeFile(runner, root, path, []byte("# Managed by dotfiles-v2\n"), 0o644, nil); err == nil {
		t.Fatal("EnsureHomeFile reported success although the rename failed")
	}
	if renames != 1 {
		t.Fatalf("the write path reached the rename %d times, so a failing create left no temporary file to clean up", renames)
	}

	entries, err := filepath.Glob(filepath.Join(home, ".dot-write-*"))
	if err != nil {
		t.Fatalf("globbing the temporary files: %v", err)
	}
	if !slices.Contains(entries, foreign) {
		t.Errorf("the failed replacement removed another process's temporary file: %v", entries)
	}
	if len(entries) != 1 {
		t.Errorf("the failed replacement left temporary files behind: %v", entries)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the bunfig after the failed replacement: %v", err)
	}
	if string(body) != "# old\n" {
		t.Errorf("the failed replacement changed the bunfig to %q", string(body))
	}
}

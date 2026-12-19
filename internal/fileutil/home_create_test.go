//go:build darwin || linux

package fileutil

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/exec"
)

// A file dot creates must not replace a file another process puts there in the
// window between the absent-target check and the write. Publishing the new file
// with a rename would overwrite that file, so the create arm uses a step that
// fails when the target exists, as the base's O_CREATE|O_EXCL creation did.
func TestHomeFileCreationDoesNotReplaceAFileThatAppeared(t *testing.T) {
	home := t.TempDir()
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatalf("opening the home: %v", err)
	}
	t.Cleanup(func() { _ = root.Close() })
	path := filepath.Join(home, ".bunfig.toml")

	previous := linkHomeFile
	linkHomeFile = func(root *os.Root, oldName, newName string) error {
		// Another process creates the target after dot checked it was absent.
		if err := root.WriteFile(newName, []byte("theirs\n"), 0o644); err != nil {
			t.Fatalf("creating the racing file: %v", err)
		}
		return previous(root, oldName, newName)
	}
	t.Cleanup(func() { linkHomeFile = previous })

	runner := exec.NewRunner(false, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := EnsureHomeFile(runner, root, path, []byte("# Managed by dotfiles-v2\n"), 0o644, nil); err == nil {
		t.Fatalf("EnsureHomeFile reported success although %s was created by another process", path)
	} else if !strings.Contains(err.Error(), "appeared") {
		t.Errorf("EnsureHomeFile error = %q, want it to say the file appeared", err)
	}

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the file another process created: %v", err)
	}
	if string(body) != "theirs\n" {
		t.Errorf("the created file now holds %q, want the other process's content", string(body))
	}
	entries, err := filepath.Glob(filepath.Join(home, tempPrefix+"*"))
	if err != nil {
		t.Fatalf("globbing the temporary files: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("the refused creation left temporary files beside the target: %v", entries)
	}
}

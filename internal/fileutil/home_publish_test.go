//go:build darwin || linux

package fileutil

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/exec"
)

// The hard link publishes the target before the temporary name is dropped, so a
// removal that fails after that point leaves the requested file complete under
// its final name. Reporting that as an apply failure tells the user the write
// did not happen when it did; only the leftover temporary name is real.
func TestHomeFileCreationKeepsThePublishedFileWhenTempRemovalFails(t *testing.T) {
	home := t.TempDir()
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatalf("opening the home: %v", err)
	}
	t.Cleanup(func() { _ = root.Close() })
	path := filepath.Join(home, ".bunfig.toml")
	content := []byte("# Managed by dotfiles-v2\n")

	previous := linkHomeFile
	linkHomeFile = func(root *os.Root, oldName, newName string) error {
		if err := previous(root, oldName, newName); err != nil {
			return err
		}
		// The directory turns unwritable the instant the link lands, so dropping
		// the temporary name fails on a file already published.
		return os.Chmod(home, 0o555)
	}
	t.Cleanup(func() {
		linkHomeFile = previous
		_ = os.Chmod(home, 0o755)
	})

	runner := exec.NewRunner(false, slog.New(slog.NewTextHandler(io.Discard, nil)))
	res, err := EnsureHomeFile(runner, root, path, content, 0o644, nil)
	if err != nil {
		t.Fatalf("EnsureHomeFile reported a failure after publishing %s: %v", path, err)
	}
	if !res.Changed {
		t.Errorf("EnsureHomeFile reports Changed = false although it wrote %s", path)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the published file: %v", err)
	}
	if string(body) != string(content) {
		t.Errorf("published content = %q, want %q", string(body), string(content))
	}
}

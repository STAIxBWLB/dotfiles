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

// The link publishes the requested file before the temporary name is dropped, so
// a removal that fails leaves the file under two names. checkHomeFile refuses
// every regular file whose link count is not one, which makes that leftover a
// file later runs reject even though this run wrote it. The run therefore owes
// the user the leftover's name and the deletion that accepts the file again.
func TestHomeFileCreationNamesTheTempNameItCannotRemove(t *testing.T) {
	home := t.TempDir()
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatalf("opening the home: %v", err)
	}
	t.Cleanup(func() { _ = root.Close() })
	path := filepath.Join(home, ".bunfig.toml")
	content := []byte("# Managed by dotfiles-v2\n")
	runner := exec.NewRunner(false, slog.New(slog.NewTextHandler(io.Discard, nil)))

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

	_, err = EnsureHomeFile(runner, root, path, content, 0o644, nil)
	if err == nil {
		t.Fatalf("EnsureHomeFile reported success although it left a second name for %s", path)
	}
	leftovers, globErr := filepath.Glob(filepath.Join(home, tempPrefix+"*"))
	if globErr != nil {
		t.Fatalf("looking for the temporary name: %v", globErr)
	}
	if len(leftovers) != 1 {
		t.Fatalf("temporary names beside %s = %v, want one leftover", path, leftovers)
	}
	for _, want := range []string{leftovers[0], path, "Delete"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the reported failure does not name %q: %v", want, err)
		}
	}
	body, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("reading the published file: %v", readErr)
	}
	if string(body) != string(content) {
		t.Errorf("published content = %q, want %q", string(body), string(content))
	}

	// A later run meets the file this one wrote as a two-link file.
	if err := os.Chmod(home, 0o755); err != nil {
		t.Fatalf("restoring the home's mode: %v", err)
	}
	linkHomeFile = previous
	if _, err := EnsureHomeFile(runner, root, path, content, 0o644, nil); err == nil || !strings.Contains(err.Error(), "one link") {
		t.Fatalf("a run after the leftover name returned %v, want the one-link refusal", err)
	}
	// Deleting the name the failure reported is what accepts the file again.
	if err := os.Remove(leftovers[0]); err != nil {
		t.Fatalf("deleting the reported leftover %s: %v", leftovers[0], err)
	}
	res, err := EnsureHomeFile(runner, root, path, content, 0o644, nil)
	if err != nil {
		t.Fatalf("EnsureHomeFile after the reported cleanup: %v", err)
	}
	if res.Changed || res.Left {
		t.Errorf("EnsureHomeFile after the reported cleanup = %+v, want the file reported as unchanged", res)
	}
}

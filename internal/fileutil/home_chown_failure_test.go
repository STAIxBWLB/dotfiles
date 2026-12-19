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

// The owner dot carries onto a replacement is part of what the apply promises:
// a rename replaces the inode, so a file replaced under another user's home
// takes the running account's owner and a restrictive mode keeps its own user
// out. An owner dot cannot carry therefore has to stop the replacement before
// it lands, leaving the caller's file as it was, rather than report a success
// that lost it.
func TestHomeReplacementReportsAnOwnerItCannotCarry(t *testing.T) {
	home := t.TempDir()
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatalf("opening the home: %v", err)
	}
	t.Cleanup(func() { _ = root.Close() })
	path := filepath.Join(home, ".bunfig.toml")
	stale := "# stale\n"
	if err := os.WriteFile(path, []byte(stale), 0o600); err != nil {
		t.Fatalf("writing the stale bunfig: %v", err)
	}
	runner := exec.NewRunner(false, slog.New(slog.NewTextHandler(io.Discard, nil)))

	previous := chownHomeFile
	chownHomeFile = func(*os.Root, string, int, int) error {
		return os.ErrPermission
	}
	t.Cleanup(func() { chownHomeFile = previous })

	_, err = EnsureHomeFile(runner, root, path, []byte("# Managed by dotfiles-v2\n"), 0o644, nil)
	if err == nil {
		t.Fatalf("EnsureHomeFile reported success although it could not carry the owner of %s", path)
	}
	for _, want := range []string{path, "owner"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the reported failure does not name %q: %v", want, err)
		}
	}
	body, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("reading the file after the failure: %v", readErr)
	}
	if string(body) != stale {
		t.Errorf("content after the failure = %q, want the caller's %q untouched", string(body), stale)
	}
	leftovers, globErr := filepath.Glob(filepath.Join(home, tempPrefix+"*"))
	if globErr != nil {
		t.Fatalf("looking for the temporary name: %v", globErr)
	}
	if len(leftovers) != 0 {
		t.Errorf("temporary names beside %s = %v, want none after a refused replacement", path, leftovers)
	}
}

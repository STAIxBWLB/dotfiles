//go:build darwin || linux

package module

import (
	"os"
	"syscall"
	"testing"
)

// A restrictive umask belongs to the shell that runs the test, not to dot's
// request, so pin 022 here and assert the mode dot asks for.
func TestBunfigCreationMode(t *testing.T) {
	rc, dest := bunfigRunContext(t)
	previous := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(previous) })

	if _, err := (&NodeModule{}).Apply(t.Context(), rc); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	info, err := os.Stat(dest)
	if err != nil {
		t.Fatalf("stat the written bunfig: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Errorf("bunfig mode = %04o, want 0644", got)
	}
}

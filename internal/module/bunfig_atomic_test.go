package module

import (
	"os"
	"path/filepath"
	"testing"
)

// Replacing a file another process may read must go through a temporary file
// and a rename: a truncate-in-place keeps the inode, so the two stats below
// name the same file when dot writes in place.
func TestBunfigReplacementRenamesANewFile(t *testing.T) {
	rc, dest := bunfigRunContext(t)
	if err := os.WriteFile(dest, []byte(bunfigBody+"# stale\n"), 0o600); err != nil {
		t.Fatalf("writing the stale bunfig: %v", err)
	}
	before, err := os.Stat(dest)
	if err != nil {
		t.Fatalf("stat before the replacement: %v", err)
	}

	if _, err := (&NodeModule{}).Apply(t.Context(), rc); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	after, err := os.Stat(dest)
	if err != nil {
		t.Fatalf("stat after the replacement: %v", err)
	}
	if os.SameFile(before, after) {
		t.Error("the replacement kept the inode: dot wrote in place instead of renaming a new file over it")
	}
	if got := after.Mode().Perm(); got != 0o600 {
		t.Errorf("replacement mode = %04o, want the replaced file's 0600", got)
	}
	body, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("reading the replaced bunfig: %v", err)
	}
	if string(body) != bunfigBody {
		t.Errorf("bunfig content = %q, want %q", string(body), bunfigBody)
	}
	if temps, err := filepath.Glob(filepath.Join(filepath.Dir(dest), ".dot-write-*")); err != nil {
		t.Fatalf("globbing the temporary files: %v", err)
	} else if len(temps) != 0 {
		t.Errorf("Apply left temporary files behind: %v", temps)
	}
}

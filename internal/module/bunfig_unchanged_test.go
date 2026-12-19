package module

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// A bunfig already holding dot's content needs no write access: dot reports
// no change and does not fail, even when neither the file nor its directory
// allows writing.
func TestBunfigUnchangedNeedsNoWriteAccess(t *testing.T) {
	rc, dest := bunfigRunContext(t)
	if err := os.WriteFile(dest, []byte(bunfigBody), 0o644); err != nil {
		t.Fatalf("writing the current bunfig: %v", err)
	}
	// Pre-create the pnpm directories so Apply has nothing else to write in
	// the sealed home.
	for _, dir := range pnpmDirs(rc) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("creating %s: %v", dir, err)
		}
	}
	if err := os.Chmod(dest, 0o444); err != nil {
		t.Fatalf("making the bunfig read-only: %v", err)
	}
	if err := os.Chmod(rc.HomeDir, 0o555); err != nil {
		t.Fatalf("making the home read-only: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(rc.HomeDir, 0o755)
		_ = os.Chmod(dest, 0o644)
	})

	res, err := (&NodeModule{}).Apply(t.Context(), rc)
	if err != nil {
		t.Fatalf("Apply on an unchanged read-only bunfig: %v", err)
	}
	if slices.Contains(res.Messages, "wrote "+dest) {
		t.Errorf("Apply wrote an unchanged bunfig: %q", res.Messages)
	}
	body, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("reading the bunfig afterwards: %v", err)
	}
	if string(body) != bunfigBody {
		t.Errorf("bunfig content = %q, want %q", string(body), bunfigBody)
	}

	checked, err := (&NodeModule{}).Check(t.Context(), rc)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if hasChange(checked.Changes, "write "+dest) {
		t.Errorf("Check reports an unchanged bunfig as a change: %+v", checked.Changes)
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(dest), ".dot-write-probe")); err == nil {
		t.Error("the unchanged check left a probe file behind")
	}
}

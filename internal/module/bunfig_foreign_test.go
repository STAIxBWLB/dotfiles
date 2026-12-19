package module

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const handWrittenBunfig = "[install]\nregistry = \"https://registry.npmjs.example/\"\n"

// A bunfig the user wrote carries no dot header, so dot must not touch it —
// not even to take a backup — and must say so.
func TestBunfigForeignFileLeftAlone(t *testing.T) {
	rc, dest := bunfigRunContext(t)
	if err := os.WriteFile(dest, []byte(handWrittenBunfig), 0o644); err != nil {
		t.Fatalf("writing the hand-written bunfig: %v", err)
	}

	res, err := (&NodeModule{}).Apply(t.Context(), rc)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	body, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("reading the hand-written bunfig: %v", err)
	}
	if string(body) != handWrittenBunfig {
		t.Fatalf("dot replaced a file it does not own: %q", string(body))
	}
	if slices.Contains(res.Messages, "wrote "+dest) {
		t.Errorf("Apply reported writing the hand-written bunfig: %q", res.Messages)
	}
	if !slices.ContainsFunc(res.Messages, func(m string) bool {
		return strings.Contains(m, dest) && strings.Contains(m, "left")
	}) {
		t.Errorf("Apply does not report leaving %s alone: %q", dest, res.Messages)
	}
	if backups := backupCopies(t, rc.HomeDir, filepath.Base(dest)); len(backups) != 0 {
		t.Errorf("dot backed up a file it does not own: %v", backups)
	}

	checked, err := (&NodeModule{}).Check(t.Context(), rc)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if hasChange(checked.Changes, "write "+dest) {
		t.Errorf("Check plans to replace a file dot does not own: %+v", checked.Changes)
	}
}

// The same file becomes dot's once its first line is dot's header.
func TestBunfigOwnedFileReplaced(t *testing.T) {
	rc, dest := bunfigRunContext(t)
	stale := bunfigBody + "# stale\n"
	if err := os.WriteFile(dest, []byte(stale), 0o644); err != nil {
		t.Fatalf("writing the dot-owned bunfig: %v", err)
	}

	res, err := (&NodeModule{}).Apply(t.Context(), rc)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !slices.ContainsFunc(res.Messages, func(m string) bool { return strings.HasPrefix(m, "wrote "+dest) }) {
		t.Errorf("Apply did not replace the dot-owned bunfig: %q", res.Messages)
	}
	body, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("reading the replaced bunfig: %v", err)
	}
	if string(body) != bunfigBody {
		t.Errorf("bunfig content = %q, want %q", string(body), bunfigBody)
	}
	if backups := backupCopies(t, rc.HomeDir, filepath.Base(dest)); len(backups) != 1 {
		t.Errorf("backup copies of the replaced bunfig = %v, want exactly one", backups)
	}
}

// backupCopies lists the copies taken of base under the backup directory.
func backupCopies(t *testing.T, home, base string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(home, ".local", "share", "dotfiles", "backup"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("reading the backup directory: %v", err)
	}
	var copies []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), base+".") {
			copies = append(copies, entry.Name())
		}
	}
	return copies
}

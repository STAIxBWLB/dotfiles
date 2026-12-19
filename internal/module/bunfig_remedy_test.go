package module

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A replace dot cannot complete names the file with the owner and write
// permission to check, and a backup it cannot take names the backup directory
// with its remedy. Neither claims a copy was saved.
func TestBunfigReplaceRemedies(t *testing.T) {
	t.Run("unwritable file", func(t *testing.T) {
		rc, dest := bunfigRunContext(t)
		if err := os.WriteFile(dest, []byte(bunfigBody+"# stale\n"), 0o644); err != nil {
			t.Fatalf("writing the stale bunfig: %v", err)
		}
		if err := os.Chmod(dest, 0o444); err != nil {
			t.Fatalf("making the bunfig read-only: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(dest, 0o644) })

		_, err := (&NodeModule{}).Apply(t.Context(), rc)
		if err == nil {
			t.Fatal("Apply replaced a bunfig it cannot write")
		}
		message := err.Error()
		for _, want := range []string{dest, "owner", "write permission", "re-run the same dot apply command"} {
			if !strings.Contains(message, want) {
				t.Errorf("Apply error does not name %q: %s", want, message)
			}
		}
		if strings.Contains(message, "backup:") {
			t.Errorf("Apply claims a backup copy it never took: %s", message)
		}
	})

	t.Run("unavailable backup directory", func(t *testing.T) {
		rc, dest := bunfigRunContext(t)
		if err := os.WriteFile(dest, []byte(bunfigBody+"# stale\n"), 0o644); err != nil {
			t.Fatalf("writing the stale bunfig: %v", err)
		}
		backupDir := filepath.Join(rc.HomeDir, ".local", "share", "dotfiles", "backup")
		if err := os.MkdirAll(filepath.Dir(backupDir), 0o755); err != nil {
			t.Fatalf("creating the backup parent: %v", err)
		}
		if err := os.WriteFile(backupDir, []byte("not a directory"), 0o644); err != nil {
			t.Fatalf("blocking the backup directory: %v", err)
		}

		_, err := (&NodeModule{}).Apply(t.Context(), rc)
		if err == nil {
			t.Fatal("Apply replaced the bunfig without a backup")
		}
		message := err.Error()
		for _, want := range []string{backupDir, "real directory", "symbolic link", "re-run the same dot apply command"} {
			if !strings.Contains(message, want) {
				t.Errorf("Apply error does not name %q: %s", want, message)
			}
		}
		if strings.Contains(message, "backup:") {
			t.Errorf("Apply claims a backup copy it never took: %s", message)
		}
		body, err := os.ReadFile(dest)
		if err != nil {
			t.Fatalf("reading the untouched bunfig: %v", err)
		}
		if strings.TrimSuffix(string(body), "# stale\n") != bunfigBody {
			t.Errorf("Apply changed the bunfig without a backup: %q", string(body))
		}
	})

	t.Run("copy named after the backup", func(t *testing.T) {
		rc, dest := bunfigRunContext(t)
		if err := os.WriteFile(dest, []byte(bunfigBody+"# stale\n"), 0o644); err != nil {
			t.Fatalf("writing the stale bunfig: %v", err)
		}

		res, err := (&NodeModule{}).Apply(t.Context(), rc)
		if err != nil {
			t.Fatalf("Apply: %v", err)
		}
		var written string
		for _, message := range res.Messages {
			if strings.HasPrefix(message, "wrote "+dest) {
				written = message
			}
		}
		if written == "" {
			t.Fatalf("Apply does not report the replacement: %q", res.Messages)
		}
		index := strings.Index(written, "(backup: ")
		if index < 0 {
			t.Fatalf("Apply does not name the backup copy it took: %q", written)
		}
		copyPath := strings.TrimSuffix(written[index+len("(backup: "):], ")")
		if _, err := os.Stat(copyPath); err != nil {
			t.Errorf("the named backup copy does not exist: %v", err)
		}
	})
}

//go:build darwin || linux

package fileutil

import (
	"os"
	"path/filepath"
	"testing"
)

// A second directory taking the selected home's name must receive neither
// the file nor its backup. Both belong to the home we actually opened.
func TestConfineBackupToOpenedHome(t *testing.T) {
	parent := t.TempDir()
	home := filepath.Join(parent, "home")
	moved := filepath.Join(parent, "moved")
	create := func(body string) {
		t.Helper()
		if err := os.Mkdir(home, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "file"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	create("checked")
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.Rename(home, moved); err != nil {
		t.Fatal(err)
	}
	create("other")
	runner, _ := runnerWithLog()
	written, err := EnsureHomeFile(runner, root, filepath.Join(home, "file"), []byte("updated"), 0644, nil)
	if err != nil || !written.Changed {
		t.Fatalf("write to opened home = %+v, %v", written, err)
	}
	assertNoBackupDir(t, "replacement", home)
	for file, want := range map[string]string{
		filepath.Join(home, "file"):  "other",
		filepath.Join(moved, "file"): "updated",
		onlyBackup(t, moved):         "checked",
	} {
		if got, err := os.ReadFile(file); err != nil || string(got) != want {
			t.Errorf("read %s = %q, %v, want %q", file, got, err, want)
		}
	}
}

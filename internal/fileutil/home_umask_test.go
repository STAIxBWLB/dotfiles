//go:build darwin || linux

package fileutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestEnsureHomeFileUmask(t *testing.T) {
	// Set the mask before starting the child so other tests never inherit it.
	const child = "DOT_TEST_HOME_UMASK_CHILD"
	if os.Getenv(child) != "1" {
		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", `umask 077 && exec "$@"`,
			"sh", os.Args[0], "-test.run=^"+t.Name()+"$")
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("umask 077: %v\n%s", err, out)
		}
		return
	}

	home := t.TempDir()
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	runner, _ := runnerWithLog()
	path := filepath.Join(home, ".bunfig.toml")
	write := func(content string, want os.FileMode) {
		t.Helper()
		result, err := EnsureHomeFile(runner, root, path, []byte(content), 0o644, nil)
		if err != nil || !result.Changed {
			t.Fatalf("EnsureHomeFile: changed=%t, err=%v", result.Changed, err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("bunfig mode = %04o, want %04o", got, want)
		}
	}

	write("# created\n", 0o600)
	// The original group permission must survive a replacement under 077.
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	write("# replaced\n", 0o640)
}

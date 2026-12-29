//go:build unix

package aieval

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The umask belongs to the process, so the files are written in a child.
func TestOutputModeIgnoresUmask(t *testing.T) {
	if file := os.Getenv("DOT_TEST_EXPORT_FILE"); file != "" {
		old := syscall.Umask(0o477)
		err := errors.Join(WriteExport(file, []byte("{}\n")), NewStore(filepath.Dir(file)).WritePlan(file+".plan", Plan{}))
		syscall.Umask(old) // The test binary still writes its coverage data.
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	file := filepath.Join(t.TempDir(), "export.json")
	cmd := exec.Command(os.Args[0], "-test.run=^TestOutputModeIgnoresUmask$")
	cmd.Env = append(os.Environ(), "DOT_TEST_EXPORT_FILE="+file)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, name := range []string{file, file + ".plan"} {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s: want mode 0600, got %o", filepath.Base(name), info.Mode().Perm())
		}
	}
}

// The file size limit belongs to the process too.
func TestFailedPlanWriteLeavesNothing(t *testing.T) {
	if dir := os.Getenv("DOT_TEST_FULL_DIR"); dir != "" {
		var old syscall.Rlimit
		if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 16, Max: old.Max}); err != nil {
			t.Fatal(err)
		}
		err := NewStore(dir).WritePlan(filepath.Join(dir, "plan.json"), Plan{})
		if limitErr := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old); limitErr != nil {
			t.Fatal(limitErr)
		}
		if err == nil || !strings.Contains(err.Error(), "cannot write the plan file") {
			t.Fatalf("a failed write: %v", err)
		}
		t.Log(err)
		return
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestFailedPlanWriteLeavesNothing$")
	cmd.Env = append(os.Environ(), "DOT_TEST_FULL_DIR="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Errorf("files left behind: %v, %v", left, err)
	}
}

// stuckMode acts like a mount that accepts chmod and keeps its own mode.
type stuckMode struct{ *os.File }

func (stuckMode) Chmod(os.FileMode) error { return nil }

func TestSetPrivateReadsTheModeBack(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "f"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Chmod(0o644); err != nil {
		t.Fatal(err)
	}
	if setPrivate(stuckMode{f}) {
		t.Error("mode 0644 passed as private")
	}
	if !setPrivate(f) {
		t.Error("mode 0600 was refused")
	}
}

func TestExportPathChecksTheParent(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"missing parent": filepath.Join(dir, "absent", "out.json"),
		"file as parent": filepath.Join(file, "out.json"),
	} {
		check, write := CheckExportPath(path, "test export"), WriteExportAs(path, []byte("{}"), "test export")
		for _, err := range []error{check, write} {
			if err == nil || !strings.Contains(err.Error(), "test export") || !strings.Contains(err.Error(), "directory") {
				t.Errorf("%s: %v", name, err)
			}
		}
		if check != nil && write != nil && check.Error() != write.Error() {
			t.Errorf("%s: the preview says %q, the export %q", name, check, write)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "absent")); !os.IsNotExist(err) {
		t.Error("the check created the parent")
	}
}

// real/sub is reached through a link, so link/.. is real, not the directory
// that holds the link. That one is read-only here.
func TestExportThroughLinkAndDotDot(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "real", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	links := filepath.Join(root, "links")
	if err := os.Mkdir(links, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "real", "sub"), filepath.Join(links, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(links, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(links, 0o700) })
	path := links + "/link/../out.json"
	if err := CheckExportPath(path, "test export"); err != nil {
		t.Fatal(err)
	}
	if err := WriteExportAs(path, []byte("{}"), "test export"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "real", "out.json")); err != nil {
		t.Fatal(err)
	}
}

// Another process can put a named pipe under the temporary name. Nothing
// writes to it, so an open that waits for a writer never returns.
func TestReopenDoesNotWaitOnAPipe(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := os.Remove(f.Name()); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(f.Name(), 0o600); err != nil {
		t.Skip(err)
	}
	done := make(chan error, 1)
	go func() {
		read, err := reopen(f)
		if err == nil {
			_ = read.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a descriptor of the pipe that took the name")
		}
	case <-time.After(2 * time.Second):
		t.Error("reopen waits for a writer of the pipe that took the name")
		// Both ends at once: this open does not wait, and it ends the one above.
		if both, err := os.OpenFile(f.Name(), os.O_RDWR, 0); err == nil {
			_ = both.Close()
		}
	}
}

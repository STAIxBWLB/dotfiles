package aieval

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A directory can allow new files and deny their removal. The temporary name
// of the output then stays, and only the error can tell.
func TestExportNamesTheTemporaryFileItCannotRemove(t *testing.T) {
	dir := t.TempDir()
	if out, err := exec.Command("/bin/chmod", "+a", "everyone deny delete_child", dir).CombinedOutput(); err != nil {
		t.Skipf("no access control lists here: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("/bin/chmod", "-N", dir).Run() })
	leftover := func() string {
		t.Helper()
		left, err := filepath.Glob(filepath.Join(dir, ".dot-eval-*"))
		if err != nil || len(left) != 1 {
			t.Fatalf("want one temporary file, got %v, %v", left, err)
		}
		return filepath.Base(left[0])
	}

	// The failed write runs in a child, as in TestFailedPlanWriteLeavesNothing.
	cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestFailedPlanWriteLeavesNothing$")
	cmd.Env = append(os.Environ(), "DOT_TEST_FULL_DIR="+dir)
	out, err := cmd.CombinedOutput()
	name := leftover()
	if err != nil || !strings.Contains(string(out), "Delete "+name) {
		t.Errorf("a failed write does not name %s: %v\n%s", name, err, out)
	}

	if out, err := exec.Command("/bin/chmod", "-N", dir).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if err := os.Remove(filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/bin/chmod", "+a", "everyone deny delete_child", dir).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	path := filepath.Join(dir, "plan.json")
	err = WriteExportAs(path, []byte("{}\n"), "the plan file")
	name = leftover()
	if err == nil || !strings.Contains(err.Error(), "the plan file was written") || !strings.Contains(err.Error(), "Delete "+name) {
		t.Errorf("a finished write does not name %s: %v", name, err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "{}\n" {
		t.Errorf("the plan file: %q, %v", data, err)
	}
}

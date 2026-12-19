package module

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A dry run stops before Apply, which is where an unsatisfied run reports the
// bunfig it leaves alone and the XDG_CONFIG_HOME that keeps Bun from reading
// the file dot manages. Those diagnostics belong to the check, so the preview
// carries them beside the pending changes instead of dropping them.
func TestNodeModule_DryRunReportsTheDiagnostics(t *testing.T) {
	rc, dest := bunfigRunContext(t)
	t.Setenv("XDG_CONFIG_HOME", "")
	if _, err := (&NodeModule{}).Apply(t.Context(), rc); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if err := os.WriteFile(dest, []byte("[install]\nlinker = \"hoisted\"\n"), 0o644); err != nil {
		t.Fatalf("writing the user's own bunfig: %v", err)
	}
	// One pending directory keeps the module unsatisfied, so RunAll reaches the
	// dry-run return instead of the satisfied branch.
	if err := os.RemoveAll(filepath.Join(rc.HomeDir, ".cache", "pnpm")); err != nil {
		t.Fatalf("removing a pnpm directory: %v", err)
	}

	rc.DryRun, rc.Runner.DryRun = true, true
	var buf bytes.Buffer
	rc.Out = &buf
	if err := RunAll(t.Context(), []Module{&NodeModule{}}, rc); err != nil {
		t.Fatalf("RunAll: %v", err)
	}
	out := buf.String()
	if strings.Contains(out, "node: already satisfied") {
		t.Fatalf("the run was satisfied, so it never reached the dry-run path: %q", out)
	}
	if !strings.Contains(out, dest) || !strings.Contains(out, "left it alone") {
		t.Errorf("a dry run does not report leaving %s alone: %q", dest, out)
	}
}

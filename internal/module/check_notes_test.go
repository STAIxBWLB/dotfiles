package module

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// RunAll skips Apply for a module whose Check is satisfied, so a report or
// warning only Apply prints never reaches the user on a second run. A satisfied
// Node setup still has to name the bunfig dot leaves alone and the
// XDG_CONFIG_HOME that keeps Bun from reading the file dot manages.
func TestNodeModule_ReportsDiagnosticsOnASatisfiedRun(t *testing.T) {
	runNode := func(t *testing.T, rc *RunContext) string {
		t.Helper()
		var buf bytes.Buffer
		rc.Out = &buf
		if err := RunAll(t.Context(), []Module{&NodeModule{}}, rc); err != nil {
			t.Fatalf("RunAll: %v", err)
		}
		out := buf.String()
		if !strings.Contains(out, "node: already satisfied") {
			t.Fatalf("RunAll did not report node satisfied, so it applied instead: %q", out)
		}
		return out
	}

	t.Run("names the bunfig dot leaves alone", func(t *testing.T) {
		rc, dest := bunfigRunContext(t)
		t.Setenv("XDG_CONFIG_HOME", "")
		if _, err := (&NodeModule{}).Apply(t.Context(), rc); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		if err := os.WriteFile(dest, []byte("[install]\nlinker = \"hoisted\"\n"), 0o644); err != nil {
			t.Fatalf("writing the user's own bunfig: %v", err)
		}

		out := runNode(t, rc)
		if !strings.Contains(out, dest) || !strings.Contains(out, "left it alone") {
			t.Errorf("a satisfied run does not report leaving %s alone: %q", dest, out)
		}
	})

	t.Run("warns that Bun reads an outside XDG bunfig", func(t *testing.T) {
		rc, _ := bunfigRunContext(t)
		if _, err := (&NodeModule{}).Apply(t.Context(), rc); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		outside := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", outside)

		out := runNode(t, rc)
		if !strings.Contains(out, outside) || !strings.Contains(out, "outside the selected home") {
			t.Errorf("a satisfied run does not warn that Bun reads %s instead: %q", outside, out)
		}
	})
}

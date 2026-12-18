package cli

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/aisettings"
	"github.com/STAIxBWLB/dotfiles/internal/aitooling"
	execrun "github.com/STAIxBWLB/dotfiles/internal/exec"
)

func TestRegisteredInstructionToolsFiltersUnregisteredAgents(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := aisettings.NewAgentsManager(execrun.NewRunner(true, logger), t.TempDir(), false)
	got := registeredInstructionTools(mgr, []string{"gencode", "pi", "antigravity", "codex"})
	if !reflect.DeepEqual(got, []string{"pi", "antigravity", "codex"}) {
		t.Fatalf("got %v", got)
	}
	if got := registeredInstructionTools(mgr, []string{"gencode"}); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
}

func TestToolsApplyWarnsOnInvalidSource(t *testing.T) {
	home := offlineToolsApplyHome(t)
	t.Setenv("COLUMNS", "")
	for _, rel := range []string{".local/bin/claude", ".opencode/bin/opencode"} {
		bin := filepath.Join(home, rel)
		writeCLITestFile(t, bin, "#!/bin/sh\n[ \"$*\" = --version ] || exit 1\necho 1.0.0\n")
		if err := os.Chmod(bin, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := writeAgentsConfig(t, home, "claude", "opencode")
	ssot := ssotFor(t, home)
	writeCLITestFile(t, ssot, "# shared\n<!-- dotfiles:asuite:alean:start -->\n")
	claude := filepath.Join(home, ".claude", "CLAUDE.md")
	writeCLITestFile(t, claude, "original\n")
	args := []string{"--home", home, "--config", cfg, "ai", "tools", "apply"}
	for _, asJSON := range []bool{false, true} {
		if asJSON {
			args = append(args, "--json")
		}
		out, stderr, err := runDotForTest(args...)
		if err != nil {
			t.Fatalf("apply: %v\n%s", err, stderr)
		}
		if !strings.Contains(stderr, "claude left unchanged") || !strings.Contains(stderr, ssot) {
			t.Errorf("missing skip warning on stderr: %s", stderr)
		}
		row := lineWith(out, "instructions claude: source-invalid")
		if asJSON {
			var report aitooling.Report
			if err := json.Unmarshal([]byte(out), &report); err != nil {
				t.Fatal(err)
			}
			for _, item := range report.Items {
				if item.Kind == "instructions" && item.ID == "claude" && item.Status == "source-invalid" {
					row = item.Detail
				}
			}
		}
		if !strings.Contains(row, ssot) || !strings.Contains(row, "alean") || !strings.Contains(row, "edit") {
			t.Errorf("missing source repair step (json=%v): %s", asJSON, row)
		}
	}
	if readFile(t, claude) != "original\n" || !strings.Contains(readFile(t, filepath.Join(home, ".config/opencode/AGENTS.md")), "# shared") {
		t.Fatal("expected only OpenCode to receive the shared instructions")
	}
}

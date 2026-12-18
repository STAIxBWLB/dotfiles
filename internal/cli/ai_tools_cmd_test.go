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
	if got := registeredInstructionTools(mgr, []string{"gemini"}); !reflect.DeepEqual(got, []string{"gemini"}) {
		t.Fatalf("lost the registered alias: %v", got)
	}
	for _, ids := range [][]string{{"grok"}, {"claude", "grok"}} {
		if got := registeredInstructionTools(mgr, ids); !reflect.DeepEqual(got, []string{"claude", "grok"}) {
			t.Errorf("selection %v should include both instruction inputs once: %v", ids, got)
		}
	}
}

func TestAgentSharedFilePreviews(t *testing.T) {
	offlineToolingHost(t)
	home := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("COLUMNS", "")
	t.Setenv("DOTFILES_PROFILE", "")
	t.Setenv("DOTFILES_NAME", "Fixture")
	t.Setenv("DOTFILES_EMAIL", "fixture@example.invalid")
	cfg := writeAgentsConfig(t, home, "claude", "codex")
	// An apply that refreshes the source before checking the targets would
	// remove this block and leave a backup even though it must refuse.
	writeCLITestFile(t, ssotFor(t, home), "# shared\n\n"+cliLegacyBlock+"\n")
	codex := filepath.Join(home, ".codex", "AGENTS.md")
	claude := filepath.Join(home, ".claude", "CLAUDE.md")
	writeCLITestFile(t, codex, "original\n")
	if err := os.MkdirAll(filepath.Dir(claude), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(codex, claude); err != nil {
		t.Fatal(err)
	}
	base := []string{"--home", home, "--config", cfg}
	for _, args := range [][]string{
		{"ai", "agents", "status"},
		{"apply", "--module", "ai", "--dry-run", "--yes"},
		{"diff", "--module", "ai"},
		{"ai", "tools", "apply", "--dry-run"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			out, stderr, err := runDotForTest(append(base, args...)...)
			if err != nil {
				t.Fatalf("preview failed: %v\n%s\n%s", err, stderr, out)
			}
			for _, want := range []string{"shared-file", "same file", claude, codex, "regular file"} {
				if !strings.Contains(out, want) {
					t.Fatalf("missing %q in preview:\n%s", want, out)
				}
			}
		})
	}
	before := treeOf(t, home)
	for _, force := range []bool{false, true} {
		args := append(base, "ai", "agents", "apply", "--tool", "claude")
		if force {
			args = append(args, "--force")
		}
		if _, _, err := runDotForTest(args...); err == nil || !strings.Contains(err.Error(), "same file") {
			t.Errorf("force=%t: expected a shared-file refusal, got %v", force, err)
		}
		if !reflect.DeepEqual(before, treeOf(t, home)) {
			t.Errorf("force=%t: changed the home before refusing", force)
		}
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

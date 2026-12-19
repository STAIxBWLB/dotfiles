package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/admission"
	"github.com/STAIxBWLB/dotfiles/internal/aisettings"
	"github.com/STAIxBWLB/dotfiles/internal/config"
)

// The tests here run the real root command with --home, the way a person does, against a temp home.
// Nothing touches the invoking user's real files: --home isolates every path dot resolves.

func ssotFor(t *testing.T, home string) string {
	t.Helper()
	return filepath.Join(home, aisettings.AgentsSSOTRelPath, aisettings.AgentsSSOTName)
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

const cliLegacyBlock = "<!-- dotfiles:claude-mem:start -->\n## Persistent Memory\n\n- query the `claude-mem` MCP server\n<!-- dotfiles:claude-mem:end -->"

func stubSuiteBlocks(t *testing.T, payload string, exit int) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  --version) printf 'asuite 0.1.3\n' ;;
  "blocks --json")
    cat <<'SUITE_TEST_JSON'
%s
SUITE_TEST_JSON
    exit %d ;;
  *) exit 2 ;;
esac
`, payload, exit)
	if err := os.WriteFile(filepath.Join(dir, "asuite"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestAgentsApplyWritesSuiteBlocksWithoutChangingSurroundingBytes(t *testing.T) {
	stubSuiteBlocks(t, `[{"tool":"amem","text":"Use the memory tools from asuite.\n"},{"tool":"vmem","text":"<!-- dotfiles:vmem:start -->\nUse the vault tools from asuite.\n<!-- dotfiles:vmem:end -->\n"}]`, 0)
	home := t.TempDir()
	ssot := ssotFor(t, home)
	prefix := "# My rules\r\n\r\nkeep me  \r\n\r\n"
	middle := "\r\n\r\n## Custom\r\nkeep me too\r\n"
	suffix := "\r\n\r\n<!-- dotfiles:ares:start -->\r\nexisting research block\r\n<!-- dotfiles:ares:end -->\r\n\r\n"
	saved := prefix + "<!-- dotfiles:amem:start -->\r\nprevious\r\n<!-- dotfiles:amem:end -->" + middle +
		"<!-- dotfiles:vmem:start -->\r\nprevious\r\n<!-- dotfiles:vmem:end -->" + suffix
	writeCLITestFile(t, ssot, saved)
	want := prefix + "<!-- dotfiles:amem:start -->\r\nUse the memory tools from asuite.\n<!-- dotfiles:amem:end -->" + middle +
		"<!-- dotfiles:vmem:start -->\r\nUse the vault tools from asuite.\n<!-- dotfiles:vmem:end -->" + suffix
	for i := 0; i < 2; i++ {
		if _, errOut, err := runDotForTest("--home", home, "ai", "agents", "apply", "--tool", "codex"); err != nil {
			t.Fatalf("apply %d: %v\nstderr=%s", i, err, errOut)
		}
		if got := readFile(t, ssot); got != want {
			t.Fatalf("apply %d: SSOT changed outside the selected bodies or lost imported text:\n%q", i, got)
		}
	}
	backups, err := filepath.Glob(filepath.Join(home, ".local", "share", "dotfiles", "backup", "agents-ssot", "*", "AGENTS.md"))
	if err != nil || len(backups) != 1 || readFile(t, backups[0]) != saved {
		t.Fatalf("unexpected backups %v, %v", backups, err)
	}
	target := readFile(t, filepath.Join(home, ".codex", "AGENTS.md"))
	if !strings.Contains(target, "Use the memory tools from asuite.") || !strings.Contains(target, "Use the vault tools from asuite.") {
		t.Fatalf("rendered target missed imported blocks:\n%s", target)
	}
}

func TestAgentsApplyLeavesSuiteBlocksUnchangedWithoutValidInput(t *testing.T) {
	for _, tc := range []struct {
		name, payload string
		exit          int
	}{
		{"duplicate tool", `[{"tool":"amem","text":"one"},{"tool":"amem","text":"two"}]`, 0},
		{"foreign marker", `[{"tool":"amem","text":"<!-- dotfiles:vmem:end -->"}]`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubSuiteBlocks(t, tc.payload, tc.exit)
			home := t.TempDir()
			ssot := ssotFor(t, home)
			body := "# rules\n\n<!-- dotfiles:amem:start -->\ncurrent text\n<!-- dotfiles:amem:end -->\n" + cliLegacyBlock
			writeCLITestFile(t, ssot, body)
			out, stderr, err := runDotForTest("--home", home, "ai", "agents", "apply", "--tool", "codex")
			if err != nil || !strings.Contains(out+stderr, "family instruction blocks left unchanged") {
				t.Fatalf("apply = %q %q, %v", out, stderr, err)
			}
			if tc.name == "foreign marker" && (!strings.Contains(out+stderr, "dot admit --class maintenance -- /usr/bin/env -i HOME="+shellQuote(home)) ||
				!strings.Contains(out+stderr, "asuite update amem")) {
				t.Fatalf("missing scoped asuite update hint: %s", out+stderr)
			}
			if got := readFile(t, ssot); got != body {
				t.Fatalf("apply changed the SSOT: %q", got)
			}
		})
	}
}

func TestAgentsApplyRemovesRetiredClaudeMemBlockOnce(t *testing.T) {
	for _, tc := range []struct {
		name, payload string
		exit          int
	}{
		{"empty report", "[]", 0},
		{"missing suite", "", 0},
		{"partial failure", `[{"tool":"amem","text":"new text"}]`, 1},
		{"bad report", `{"blocks":[]}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.payload == "" {
				t.Setenv("PATH", t.TempDir())
			} else {
				stubSuiteBlocks(t, tc.payload, tc.exit)
			}
			testRetiredClaudeMemCleanup(t, tc.payload == "")
		})
	}
}

func testRetiredClaudeMemCleanup(t *testing.T, missingSuite bool) {
	t.Helper()
	home := t.TempDir()
	ssot := ssotFor(t, home)
	prefix := "# rules\n\n"
	suffix := "\n\n<!-- dotfiles:amem:start -->\ncurrent memory text\n<!-- dotfiles:amem:end -->\n"
	saved := prefix + cliLegacyBlock + suffix
	writeCLITestFile(t, ssot, saved)
	for i := 0; i < 2; i++ {
		out, stderr, err := runDotForTest("--home", home, "ai", "agents", "apply", "--tool", "codex")
		if err != nil || strings.Contains(out+stderr, "asuite is missing") != missingSuite {
			t.Fatalf("apply %d: %q %q, %v", i, out, stderr, err)
		}
		if missingSuite && !strings.Contains(out+stderr, "dot ai suite install") {
			t.Fatalf("missing suite warning has no next step: %q %q", out, stderr)
		}
		if got := readFile(t, ssot); got != prefix+strings.TrimPrefix(suffix, "\n\n") {
			t.Fatalf("apply %d changed more than the retired block: %q", i, got)
		}
		if changed := strings.Contains(out, "updated family instruction blocks"); changed != (i == 0) {
			t.Fatalf("apply %d unexpectedly changed status: %q", i, out)
		}
	}
	backups, err := filepath.Glob(filepath.Join(home, ".local", "share", "dotfiles", "backup", "agents-ssot", "*", "AGENTS.md"))
	if err != nil || len(backups) != 1 || readFile(t, backups[0]) != saved {
		t.Fatalf("unexpected backups %v, %v", backups, err)
	}
}

func TestCoauthorGuardApplyReportsSkippedClaude(t *testing.T) {
	for _, version := range []string{"2.53.0", "2.54.0"} {
		t.Run(version, func(t *testing.T) {
			home, bin := t.TempDir(), t.TempDir()
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\necho git version "+version+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			ssot := ssotFor(t, home)
			claude := filepath.Join(home, ".claude", "CLAUDE.md")
			args := []string{"--home", home, "ai", "coauthor-guard", "apply", "--apply-agents"}
			writeCLITestFile(t, ssot, "## Tool-Specific Notes\noriginal\n")
			if _, stderr, err := runDotForTest(args...); err != nil {
				t.Fatalf("initial apply: %v\n%s", err, stderr)
			}
			original := readFile(t, claude)
			writeCLITestFile(t, ssot, "## Tool-Specific Notes\nupdated\n\n<!-- dotfiles:asuite:alean:start -->\n## agent-lean rules\n")
			for attempt := 0; attempt < 2; attempt++ {
				out, stderr, err := runDotForTest(args...)
				if err != nil {
					t.Fatalf("apply: %v\n%s", err, stderr)
				}
				for _, want := range []string{"claude left unchanged", ssot, "alean", "one start and one end marker"} {
					if !strings.Contains(stderr, want) {
						t.Errorf("warning missing %q: %s", want, stderr)
					}
				}
				if strings.Contains(stderr, "upgrade git") != (version == "2.53.0") || strings.Count(stderr, "upgrade git") > 1 {
					t.Errorf("wrong Git warning: %s", stderr)
				}
				if strings.Contains(out, "agent targets reapplied") || !strings.Contains(out, "skipped agent targets: claude") ||
					strings.Contains(out, "other targets updated") != (attempt == 0) {
					t.Errorf("misleading partial apply result: %s", out)
				}
				if readFile(t, claude) != original || !strings.Contains(readFile(t, filepath.Join(home, ".codex", "AGENTS.md")), "updated") {
					t.Fatal("expected Claude preserved and Codex updated")
				}
			}
			// After repair, a clean apply reports the update without a stale skip.
			writeCLITestFile(t, ssot, readFile(t, ssot)+"<!-- dotfiles:asuite:alean:end -->\n")
			out, stderr, err := runDotForTest(args...)
			if err != nil || !strings.Contains(out, "agent targets reapplied") || strings.Contains(out+stderr, "skipped") ||
				strings.Contains(stderr, "claude left unchanged") || !strings.Contains(readFile(t, claude), "updated") {
				t.Fatalf("after repair: %q %q, %v", out, stderr, err)
			}
		})
	}
}

func TestAgentsDiffRepeatedClaudeReportsBrokenMarkers(t *testing.T) {
	home := t.TempDir()
	writeCLITestFile(t, ssotFor(t, home), "<!-- dotfiles:asuite:alean:start -->\n## agent-lean rules\n")
	for _, tools := range []string{"claude", "claude,CLAUDE"} {
		_, _, err := runDotForTest("--home", home, "ai", "agents", "diff", "--tool", tools)
		if err == nil || !strings.Contains(err.Error(), "alean") {
			t.Errorf("diff --tool %s should fail with the marker error, got %v", tools, err)
		}
	}
	out, stderr, err := runDotForTest("--home", home, "ai", "agents", "diff", "--tool", "claude,codex,claude")
	if err != nil || !strings.Contains(out, "rendered/codex") || strings.Count(out+stderr, "malformed, duplicate or nested alean") != 1 {
		t.Fatalf("expected one warning and a Codex diff: %q %q, %v", out, stderr, err)
	}
}

func TestAgentsDryRunNeverLaunchesSuite(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	writeCLITestFile(t, ssotFor(t, home), "# rules\n")
	lease := filepath.Join(home, ".agenthub", "suite", "leases", "calls")
	writeCLITestFile(t, lease, "")
	binary := filepath.Join(home, ".local/share/dotfiles/asuite/bin/asuite")
	writeCLITestFile(t, binary, "#!/bin/sh\n"+
		"echo \"$*\" >> \"$HOME/.agenthub/suite/leases/calls\" || exit 1\n"+
		"case \"$*\" in\n"+
		"  --version) echo 'asuite 0.1.3' ;;\n"+
		"  'blocks --json') echo '[]' ;;\n"+
		"  *) exit 2 ;;\nesac\n")
	if err := os.Chmod(binary, 0o755); err != nil {
		t.Fatal(err)
	}
	args := []string{"--home", home, "ai", "agents", "apply", "--tool", "codex"}
	before := snapshotTree(t, home)
	out, stderr, err := runDotForTest(append(args, "--dry-run")...)
	if err != nil || snapshotTree(t, home) != before {
		t.Fatalf("dry run changed the home or failed: %v, calls=%q, stderr=%s", err, readFile(t, lease), stderr)
	}
	if !strings.Contains(stderr, "skips the asuite refresh") || !strings.Contains(out, "+# rules") {
		t.Fatalf("expected a saved-source preview and a refresh warning: %s\n%s", out, stderr)
	}
	// Positive control: the same launcher must be found on a real apply.
	if _, stderr, err := runDotForTest(args...); err != nil || readFile(t, lease) != "--version\nblocks --json\n" {
		t.Fatalf("real apply: %v, calls=%q, stderr=%s", err, readFile(t, lease), stderr)
	}
}

func TestAgentsApplyPreviewsSavedSuiteBlocks(t *testing.T) {
	home := t.TempDir()
	ssot := ssotFor(t, home)
	claude := filepath.Join(home, ".claude", "CLAUDE.md")
	codex := filepath.Join(home, ".codex", "AGENTS.md")
	settings := filepath.Join(home, ".claude", "settings.json")
	const plugins = `{"enabledPlugins":{"alean@agent-lean":true}}`
	writeCLITestFile(t, settings, plugins)
	const original = "# rules\n\n" +
		"<!-- dotfiles:amem:start -->\nmemory\n<!-- dotfiles:amem:end -->\n\n" +
		"<!-- dotfiles:vmem:start -->\nvault\n<!-- dotfiles:vmem:end -->\n\n" +
		"<!-- dotfiles:ares:start -->\nresearch\n<!-- dotfiles:ares:end -->\n"
	writeCLITestFile(t, ssot, original)
	apply := func(dryRun bool) string {
		t.Helper()
		args := []string{"--home", home, "ai", "agents", "apply", "--tool", "claude,codex"}
		if dryRun {
			args = append(args, "--dry-run")
		}
		out, stderr, err := runDotForTest(args...)
		if err != nil {
			t.Fatalf("apply (dry-run %v): %v\n%s", dryRun, err, stderr)
		}
		return out
	}

	// Start with both targets in sync. Only the Suite report changes.
	stubSuiteBlocks(t, "[]", 0)
	apply(false)
	beforeClaude, beforeCodex := readFile(t, claude), readFile(t, codex)
	stubSuiteBlocks(t, `[{"tool":"alean","text":"## agent-lean rules\n"}]`, 0)
	before := snapshotTree(t, home)
	out := apply(true)
	if snapshotTree(t, home) != before {
		t.Fatal("preview changed the home")
	}
	if !strings.Contains(lineWith(out, codex), "in-sync") || !strings.Contains(lineWith(out, claude), "in-sync") ||
		strings.Contains(out, "agent-lean rules") {
		t.Fatalf("preview should only use saved blocks:\n%s", out)
	}

	apply(false)
	const added = "\n<!-- dotfiles:asuite:alean:start -->\n## agent-lean rules\n<!-- dotfiles:asuite:alean:end -->\n"
	for path, want := range map[string]string{ssot: original + added, codex: beforeCodex + added, claude: beforeClaude, settings: plugins} {
		if got := readFile(t, path); got != want {
			t.Fatalf("unexpected refresh for %s: got %q, want %q", path, got, want)
		}
	}
	after := snapshotTree(t, home)
	if out := apply(true); !strings.Contains(out, "all selected targets already match") ||
		strings.Contains(out, "would update") || snapshotTree(t, home) != after {
		t.Fatalf("unexpected follow-up preview:\n%s", out)
	}
	if out := apply(false); !strings.Contains(out, "all selected targets already match") || strings.Contains(out, "updated family") {
		t.Fatalf("second apply was not a no-op:\n%s", out)
	}
}

func TestAgentsApplyDryRunWritesNeitherTheSSOTNorTargets(t *testing.T) {
	stubSuiteBlocks(t, `[{"tool":"amem","text":"new memory instruction"}]`, 0)
	home := t.TempDir()
	ssot := ssotFor(t, home)
	body := "# rules\n\n" + cliLegacyBlock + "\n"
	writeCLITestFile(t, ssot, body)
	out, errOut, err := runDotForTest("--home", home, "--dry-run", "ai", "agents", "apply", "--tool", "codex")
	if err != nil || !strings.Contains(out, "would remove the retired claude-mem block") ||
		strings.Contains(out, "new memory instruction") || strings.Contains(out, "dotfiles:claude-mem:start") {
		t.Fatalf("apply = %q %q, %v", out, errOut, err)
	}
	if got := readFile(t, ssot); got != body {
		t.Fatalf("dry run rewrote the SSOT:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(home, ".codex", "AGENTS.md")); !os.IsNotExist(err) {
		t.Fatalf("dry run target stat = %v", err)
	}
}

// AC2: `dot ai mcp install amem` on a clean HOME registers amem for Copilot, writes no launchd
// agent, leaves the `amem setup` clients alone, and prints the `amem setup` lines.
func fakeAmem(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "amem")
	writeCLITestFile(t, path, "#!/bin/sh\necho 0.14.0\n")
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return path
}

func TestMemoryInstallOnCleanHomeRegistersCopilotWithNoLaunchAgent(t *testing.T) {
	home := t.TempDir()
	amem := fakeAmem(t)
	cfg := writeAgentsConfig(t, home, "kimi", "qwen", "antigravity", "kiro", "copilot")
	out, errOut, err := runDotForTest("--home", home, "--config", cfg, "ai", "mcp", "install", "amem")
	if err != nil {
		t.Fatalf("install: %v\nstderr=%s", err, errOut)
	}
	for _, path := range []string{filepath.Join(home, ".copilot", "mcp-config.json")} {
		var doc struct {
			Servers map[string]struct {
				Command string   `json:"command"`
				Args    []string `json:"args"`
			} `json:"mcpServers"`
		}
		if err := json.Unmarshal([]byte(readFile(t, path)), &doc); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		entry, ok := doc.Servers["amem"]
		if !ok || entry.Command != amem || len(entry.Args) != 1 || entry.Args[0] != "mcp" {
			t.Errorf("%s: amem entry %+v, want command %s args [mcp]", path, entry, amem)
		}
	}
	for _, want := range []string{"amem setup all --apply", "amem setup agy --apply", "amem ingest codex", "No LaunchAgent is written"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if _, err := os.Stat(filepath.Join(home, "Library")); err == nil {
		t.Fatal("install created ~/Library: no launchd agent may be written for amem")
	}
	for _, forbidden := range []string{".claude-mem", ".claude", ".codex", ".kimi-code", ".qwen", ".gemini"} {
		if _, err := os.Stat(filepath.Join(home, forbidden)); err == nil {
			t.Errorf("install wrote %s, a path it does not own", forbidden)
		}
	}
}

func TestMemoryInstallDryRunWritesNothingAndSaysWhatItWould(t *testing.T) {
	home := t.TempDir()
	fakeAmem(t)
	cfg := writeAgentsConfig(t, home, "kimi", "qwen", "antigravity", "kiro", "copilot")
	out, errOut, err := runDotForTest("--home", home, "--config", cfg, "--dry-run", "ai", "mcp", "install", "amem")
	if err != nil {
		t.Fatalf("%v\n%s", err, errOut)
	}
	if !strings.Contains(out, "would write") {
		t.Fatalf("dry run did not say what it would write:\n%s", out)
	}
	for _, p := range []string{filepath.Join(home, ".kimi-code"), filepath.Join(home, ".qwen"), filepath.Join(home, ".kiro"), filepath.Join(home, ".copilot")} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("dry run created %s", p)
		}
	}
	// AC: the dry run lists only the Copilot config paths.
	var listed []string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "would write ") {
			listed = append(listed, strings.TrimSpace(line[strings.Index(line, "would write ")+len("would write "):]))
		}
	}
	want := []string{filepath.Join(home, ".copilot", "mcp-config.json")}
	if strings.Join(listed, ",") != strings.Join(want, ",") {
		t.Fatalf("dry run listed %v, want %v:\n%s", listed, want, out)
	}
}

// A selection of only `amem setup` clients writes nothing and must not claim amem is already registered.
func TestMemoryInstallWithOnlyAmemSetupClientsSaysWhyNothingIsWritten(t *testing.T) {
	home := t.TempDir()
	fakeAmem(t)
	cfg := writeAgentsConfig(t, home, "kimi", "qwen")
	out, errOut, err := runDotForTest("--home", home, "--config", cfg, "ai", "mcp", "install", "amem")
	if err != nil {
		t.Fatalf("%v\n%s", err, errOut)
	}
	if !strings.Contains(out, "or is not selected") || strings.Contains(out, "wrote ") {
		t.Fatalf("unclear or wrong output:\n%s", out)
	}
	for _, p := range []string{".kimi-code", ".qwen", ".kiro", ".copilot"} {
		if _, err := os.Stat(filepath.Join(home, p)); err == nil {
			t.Errorf("install created %s", p)
		}
	}
}

func TestMemoryInstallWithoutAmemOnPathExplainsTheExactInstall(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	cfg := writeAgentsConfig(t, home, "kiro")
	_, errOut, err := runDotForTest("--home", home, "--config", cfg, "ai", "mcp", "install", "amem")
	if err == nil || !hasScopedSuiteInstall(err.Error()+errOut, home, "amem") {
		t.Fatalf("no actionable message: %v\n%s", err, errOut)
	}
	if _, statErr := os.Stat(filepath.Join(home, ".kiro")); statErr == nil {
		t.Fatal("wrote a config although amem is missing")
	}
}

func TestMemoryStatusSaysWhichAgentsAreReady(t *testing.T) {
	home := t.TempDir()
	fakeAmem(t)
	cfg := writeAgentsConfig(t, home, "kimi", "qwen", "antigravity", "kiro", "copilot")
	out, _, err := runDotForTest("--home", home, "--config", cfg, "ai", "mcp", "status", "amem")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "ready") {
		t.Fatalf("a clean home reported ready:\n%s", out)
	}
	if _, errOut, err := runDotForTest("--home", home, "--config", cfg, "ai", "mcp", "install", "amem"); err != nil {
		t.Fatalf("%v\n%s", err, errOut)
	}
	out, _, err = runDotForTest("--home", home, "--config", cfg, "ai", "mcp", "status", "amem")
	if err != nil {
		t.Fatal(err)
	}
	for _, agent := range []string{"copilot"} {
		line := lineWith(out, agent)
		if !strings.Contains(line, "ready") {
			t.Errorf("%s not ready after install:\n%s", agent, out)
		}
	}
	// AC: the `amem setup` clients read as managed by amem, never as missing.
	for _, agent := range []string{"kimi", "qwen", "agy"} {
		if line := lineWith(out, agent); !strings.Contains(line, "managed by `amem setup") || strings.Contains(line, "missing") {
			t.Errorf("%s: %q, want managed by amem setup", agent, line)
		}
	}
	if !strings.Contains(out, "supported "+aisettings.AmemSupportedRange) {
		t.Errorf("status does not name the supported range:\n%s", out)
	}
	// AC: amem 0.14.0 on PATH is inside the range, so no mismatch is reported.
	if strings.Contains(out, "outside the supported range") {
		t.Errorf("amem %s reported as a mismatch:\n%s", aisettings.AmemPinnedVersion, out)
	}
}

func lineWith(text, needle string) string {
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, needle) {
			return line
		}
	}
	return ""
}

func writeAgentsConfig(t *testing.T, home string, agents ...string) string {
	t.Helper()
	quoted := make([]string, len(agents))
	for i, a := range agents {
		quoted[i] = `"` + a + `"`
	}
	path := filepath.Join(t.TempDir(), "dot.yaml")
	writeCLITestFile(t, path, "modules:\n  ai:\n    enabled: true\n    tooling:\n      agents: ["+strings.Join(quoted, ", ")+"]\n")
	return path
}

// A saved selection that still lists a retired add-on keeps working, without it. `tools status`
// loads the selection and validates it against the catalog, which is what `dot apply` does.
func TestSavedSelectionNamingARetiredAddonKeepsWorking(t *testing.T) {
	offlineToolingHost(t)
	for _, id := range []string{"claude-mem", "ponytail", "ripwire", "ocr", "gsd"} {
		t.Run(id, func(t *testing.T) {
			home := t.TempDir()
			cfg := filepath.Join(t.TempDir(), "dot.yaml")
			writeCLITestFile(t, cfg, "modules:\n  ai:\n    enabled: true\n    tooling:\n      agents: [\"qwen\"]\n      tools: [\""+id+"\"]\n      pins:\n        "+id+": \"2.0.0\"\n")
			out, errOut, err := runDotForTest("--home", home, "--config", cfg, "ai", "tools", "status", "--json")
			if err != nil {
				t.Fatalf("a selection that names %s now fails: %v\n%s", id, err, errOut)
			}
			if strings.Contains(out, `"`+id) {
				t.Fatalf("%s is still reported:\n%s", id, out)
			}
		})
	}
}

// offlineToolingHost answers every release-metadata request with 1.0.0 and
// empties PATH, so a tooling test sees neither the network nor the agents
// installed on the machine running it. http.DefaultTransport is what the
// tooling engine's client falls back to; it is restored on cleanup.
func offlineToolingHost(t *testing.T) {
	t.Helper()
	prev := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prev })
	http.DefaultTransport = fixedMetadata{}
	t.Setenv("PATH", t.TempDir())
}

type fixedMetadata struct{}

func (fixedMetadata) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"version":"1.0.0","tag_name":"v1.0.0"}`))}, nil
}

// Keep the caller's maintenance slot and the target installation in separate
// scratch homes. Only ps and the test's agent stubs are available on PATH.
func offlineToolsApplyHome(t *testing.T) string {
	t.Helper()
	ps, err := exec.LookPath("ps")
	if err != nil {
		t.Skip("ps is required to take the maintenance slot")
	}
	offlineToolingHost(t)
	bin := t.TempDir()
	if err := os.Symlink(ps, filepath.Join(bin, "ps")); err != nil {
		t.Fatal(err)
	}
	caller := t.TempDir()
	t.Setenv("HOME", caller)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(caller, ".config"))
	t.Setenv(admission.IgnoreEnv, "pressure,uncovered")
	t.Setenv(admission.NestedEnv, "")
	home := t.TempDir()
	t.Setenv("PATH", strings.Join([]string{
		bin, filepath.Join(home, ".local", "bin"), filepath.Join(home, ".opencode", "bin"),
	}, string(os.PathListSeparator)))
	return home
}

// dotfiles#582, dotfiles#588: dot stops managing ponytail, ripwire, Open Code
// Review and GSD but leaves every installed copy alone. Claude and OpenCode are
// selected, so the agent paths that once installed them run. Every CLI an
// add-on path would call is a spy that logs its arguments outside the home.
// The dry run must leave the whole home as it was. The real apply may write
// agent instructions and receipts, but it must keep the add-on files, the
// staged skill link and the retired install records, and run no add-on command.
func TestToolsApplyLeavesInstalledAddonsAlone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		dry   bool
		saved bool
	}{
		{name: "dry-run=true", dry: true},
		{name: "dry-run=false"},
		{name: "saved-selection", saved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := offlineToolsApplyHome(t)
			spyLog := filepath.Join(t.TempDir(), "calls.log")
			t.Setenv("DOT_TEST_SPY_LOG", spyLog)
			// The agents sit at their native install paths and report the
			// fixed latest version, so they are current and nothing installs.
			stubs := map[string]string{"claude": ".local/bin/claude", "opencode": ".opencode/bin/opencode"}
			for _, name := range []string{"ripwire", "ocr", "gsd", "npm", "npx", "bun"} {
				stubs[name] = ".local/bin/" + name
			}
			// The ripwire installer ran via /bin/bash with this script's absolute path.
			stubs["install.sh"] = ".local/share/ripwire/skills/install.sh"
			for name, rel := range stubs {
				path := filepath.Join(home, rel)
				writeCLITestFile(t, path, "#!/bin/sh\necho \"${0##*/} $*\" >> \"$DOT_TEST_SPY_LOG\" || exit 97\necho 1.0.0\n")
				if err := os.Chmod(path, 0o755); err != nil {
					t.Fatal(err)
				}
				if name != "install.sh" {
					if got, err := exec.LookPath(name); err != nil || got != path {
						t.Fatalf("PATH lookup for %s = %q, %v, want spy %q", name, got, err, path)
					}
				}
			}
			executables := map[string]bool{}
			for name, rel := range stubs {
				if name != "claude" && name != "opencode" {
					executables[filepath.Join(home, rel)] = true
				}
			}
			addonFiles := map[string]string{
				filepath.Join(home, ".claude", "plugins", "installed_plugins.json"): `{"plugins":{"ponytail@ponytail":[{"scope":"user","version":"2.0.0","installPath":"/fixture"}],"open-code-review@open-code-review":[{"scope":"user","version":"1.0.0","installPath":"/fixture"}]}}`,
				// The live activation: plugins stay enabled and GSD hooks stay wired.
				filepath.Join(home, ".claude", "settings.json"):                                           `{"enabledPlugins":{"ponytail@ponytail":true,"open-code-review@open-code-review":true},"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"node \"$HOME/.claude/hooks/gsd-check-update.js\""}]}]}}`,
				filepath.Join(home, ".claude", "gsd-file-manifest.json"):                                  `{"version":"1.0.0","files":{}}`,
				filepath.Join(home, ".local", "share", "ripwire", "skills", "ripwire-router", "SKILL.md"): "fixture\n",
				filepath.Join(home, ".config", "opencode", "opencode.json"):                               `{"plugin":["@dietrichgebert/ponytail@2.0.0"]}`,
			}
			for path, body := range addonFiles {
				writeCLITestFile(t, path, body)
			}
			link := filepath.Join(home, ".claude", "skills", "ripwire-router")
			linkTarget := filepath.Join(home, ".local", "share", "ripwire", "skills", "ripwire-router")
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(linkTarget, link); err != nil {
				t.Fatal(err)
			}
			record := func(provider, path, version string) map[string]any {
				r := map[string]any{"provider": provider, "version": version, "status": "installed", "checkedAt": "2026-01-01T00:00:00Z"}
				if path != "" {
					r["path"] = path
				}
				return r
			}
			retiredReceipts := map[string]map[string]any{
				"ripwire":         record("installer", filepath.Join(home, ".local", "bin", "ripwire"), "1.0.0"),
				"ocr":             record("npm", "", "1.0.0"),
				"ocr/claude":      record("native-plugin", "", "1.0.0"),
				"gsd/core/claude": record("gsd-core", filepath.Join(home, ".claude"), "1.0.0"),
				"gsd":             record("installer", "", "1.0.0"),
				"gsd-pi":          record("npm", "", "1.0.0"),
				"ponytail/claude": record("native-plugin", "", "2.0.0"),
			}
			receiptsPath := filepath.Join(home, ".local", "share", "dotfiles", "ai", "tooling-state.json")
			seed, err := json.Marshal(retiredReceipts)
			if err != nil {
				t.Fatal(err)
			}
			writeCLITestFile(t, receiptsPath, string(seed))
			// Omit --config to exercise migration of a saved selection on real apply.
			cfg := config.StatePathForHome(home)
			args := []string{"--home", home, "ai", "tools", "apply", "--json"}
			if !tc.saved {
				cfg = filepath.Join(t.TempDir(), "dot.yaml")
				args = append(args, "--config", cfg)
			}
			writeCLITestFile(t, cfg, "modules:\n  ai:\n    enabled: true\n    tooling:\n      agents: [\"claude\", \"opencode\"]\n      tools: [\"ponytail\", \"ripwire\", \"ocr\", \"gsd\"]\n      pins:\n        gsd-pi: \"1.0.0\"\n")
			before := treeOf(t, home)
			if tc.dry {
				args = append([]string{"--dry-run"}, args...)
			}
			out, errOut, err := runDotForTest(args...)
			if err != nil {
				t.Fatalf("%v\n%s", err, errOut)
			}
			var report struct {
				Items []struct{ ID, Kind string }
			}
			if err := json.Unmarshal([]byte(out), &report); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			agents := map[string]bool{}
			for _, item := range report.Items {
				if item.Kind == "resource" {
					t.Fatalf("admission deferred the apply, so nothing was tested:\n%s", out)
				}
				if item.Kind == "agent" {
					agents[item.ID] = true
				}
				// Item IDs, not the whole output: detail fields carry home paths.
				switch owner, _, _ := strings.Cut(item.ID, "/"); owner {
				case "ponytail", "ripwire", "ocr", "gsd", "gsd-pi":
					t.Fatalf("apply still manages %s:\n%s", item.ID, out)
				}
			}
			if !agents["claude"] || !agents["opencode"] {
				t.Fatalf("the agent paths did not run:\n%s", out)
			}
			// Fail closed: both selected agents are probed, and nothing else runs.
			calls, err := os.ReadFile(spyLog)
			if err != nil {
				t.Fatalf("the spy log is unreadable, so no call was seen: %v", err)
			}
			probed := map[string]bool{}
			for _, call := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
				if call != "claude --version" && call != "opencode --version" {
					t.Fatalf("apply ran an add-on command: %q\nall calls:\n%s", call, calls)
				}
				probed[call] = true
			}
			if len(probed) != 2 {
				t.Fatalf("the agents were not probed through the spies:\n%s", calls)
			}
			if tc.dry && !reflect.DeepEqual(before, treeOf(t, home)) {
				t.Fatal("the dry run changed the home holding installed add-ons")
			}
			if tc.saved && mustReadFile(t, cfg) != before[cfg] {
				t.Fatal("apply changed the saved selection in the state file")
			}
			for path, body := range addonFiles {
				if got, err := os.ReadFile(path); err != nil || string(got) != body {
					t.Fatalf("apply changed %s: %q %v", path, got, err)
				}
			}
			for path := range executables {
				info, err := os.Stat(path)
				if err != nil || info.Mode().Perm() != 0o755 || mustReadFile(t, path) != before[path] {
					t.Fatalf("apply changed the installed %s: %v", filepath.Base(path), err)
				}
			}
			if got, err := os.Readlink(link); err != nil || got != linkTarget {
				t.Fatalf("apply changed the staged ripwire skill link: %q %v", got, err)
			}
			var after map[string]json.RawMessage
			raw, err := os.ReadFile(receiptsPath)
			if err != nil || json.Unmarshal(raw, &after) != nil {
				t.Fatalf("receipts unreadable after apply: %v\n%s", err, raw)
			}
			for id, want := range retiredReceipts {
				var got map[string]any
				if err := json.Unmarshal(after[id], &got); err != nil || !reflect.DeepEqual(want, got) {
					t.Fatalf("apply changed the %s install record: %s", id, after[id])
				}
			}
		})
	}
}

// A retired ID named on the command line is refused with its reason as a
// usage error (exit 2), before any saved selection or prompt is consulted.
func TestRetiredAddonIsRefusedWithTheReason(t *testing.T) {
	configured := filepath.Join(t.TempDir(), "dot.yaml")
	writeCLITestFile(t, configured, "modules:\n  ai:\n    enabled: true\n    tooling:\n      agents: []\n")
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"setup, saved selection", []string{"--config", configured, "ai", "setup", "--non-interactive", "--agents=", "--tools", "ponytail", "--dry-run"}, "dot no longer manages it"},
		{"update, saved selection", []string{"--config", configured, "ai", "update", "--dry-run", "--tool", "ponytail"}, "dot no longer manages it"},
		{"setup, fresh home, no --agents", []string{"ai", "setup", "--non-interactive", "--tools", "ponytail", "--dry-run"}, "dot no longer manages it"},
		{"update, fresh home", []string{"ai", "update", "--dry-run", "--tool", "ponytail"}, "dot no longer manages it"},
		{"update, claude-mem", []string{"ai", "update", "--dry-run", "--tool", "claude-mem"}, "dot admit --class maintenance -- asuite install amem"},
		{"setup, ripwire", []string{"ai", "setup", "--non-interactive", "--agents=", "--tools", "ripwire", "--dry-run"}, "alean engine install"},
		{"setup, ocr", []string{"ai", "setup", "--non-interactive", "--agents=", "--tools", "ocr", "--dry-run"}, "dot no longer manages Open Code Review"},
		{"update, gsd", []string{"ai", "update", "--dry-run", "--tool", "gsd"}, "dot no longer manages GSD"},
		{"update, gsd-pi", []string{"ai", "update", "--dry-run", "--tool", "gsd-pi"}, "GSD pi companion"},
		{"update, unknown", []string{"--config", configured, "ai", "update", "--dry-run", "--tool", "nope"}, "unknown tool"},
		{"update, empty --tool", []string{"--config", configured, "ai", "update", "--dry-run", "--tool="}, "resolved to no tools"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, errOut, err := runDotForTest(append([]string{"--home", t.TempDir()}, tc.args...)...)
			if err == nil || !strings.Contains(err.Error()+errOut, tc.want) {
				t.Fatalf("want %q: err=%v\n%s", tc.want, err, errOut)
			}
			if got := ErrorExitCode(err); got != 2 {
				t.Fatalf("exit code %d, want 2 (usage): %v", got, err)
			}
		})
	}
}

func TestToolsListNamesNoAddon(t *testing.T) {
	out, errOut, err := runDotForTest("--home", t.TempDir(), "ai", "tools", "list")
	if err != nil {
		t.Fatalf("%v\n%s", err, errOut)
	}
	for _, gone := range []string{"claude-mem", "amem", "ponytail", "ripwire", "Open Code Review", "gsd"} {
		if strings.Contains(out, gone) {
			t.Fatalf("%s is still in the catalog:\n%s", gone, out)
		}
	}
	if !strings.Contains(out, "claude") {
		t.Errorf("catalog lost the agents:\n%s", out)
	}
}

// An agent outside the saved selection is "not selected", never "missing": dot was told not to manage it.
func TestMemoryStatusDoesNotCallAnUnselectedAgentMissing(t *testing.T) {
	home := t.TempDir()
	fakeAmem(t)
	cfg := writeAgentsConfig(t, home, "kiro")
	out, _, err := runDotForTest("--home", home, "--config", cfg, "ai", "mcp", "status", "amem")
	if err != nil {
		t.Fatal(err)
	}
	if line := lineWith(out, "kiro"); line != "" {
		t.Errorf("Kiro should have no MCP status row:\n%s", out)
	}
	for _, agent := range []string{"copilot"} {
		if line := lineWith(out, agent); !strings.Contains(line, "not selected") || strings.Contains(line, "missing") {
			t.Errorf("%s: %q, want not selected", agent, line)
		}
	}
}

func fakeAmemScript(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "amem")
	writeCLITestFile(t, path, "#!/bin/sh\n"+body)
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// #319 AC1: a release newer than the compiled floor is inside the range and needs no dot release; the
// manifest's range replaces the compiled one; a release outside it, or a prerelease, still warns.
func TestMemoryStatusWarnsOnlyOutsideTheSupportedRange(t *testing.T) {
	for _, c := range []struct {
		name, script, want string
		warn               bool
	}{
		{"newer release, no manifest", "echo 0.17.0\n", "0.17.0 (supported " + aisettings.AmemSupportedRange + ", compiled fallback)", false},
		{"older than the floor", "echo 0.13.0\n", "0.13.0 (supported", true},
		{"prerelease", "echo 0.18.0-rc1\n", "0.18.0-rc1 (supported", true},
		{"manifest range", `[ "$1" = manifest ] && { echo '{"name":"@staix/agent-mem","version":"0.20.0","supported":">=0.16.0 <2.0.0"}'; exit 0; }; echo 0.20.0` + "\n", "0.20.0 (supported >=0.16.0 <2.0.0, from its manifest)", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			fakeAmemScript(t, c.script)
			cfg := writeAgentsConfig(t, home, "kiro")
			out, errOut, err := runDotForTest("--home", home, "--config", cfg, "ai", "mcp", "status", "amem")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out, c.want) {
				t.Errorf("want %q in:\n%s", c.want, out)
			}
			if got := strings.Contains(out+errOut, "outside the supported range"); got != c.warn {
				t.Errorf("warned=%v, want %v:\n%s%s", got, c.warn, out, errOut)
			}
		})
	}
}

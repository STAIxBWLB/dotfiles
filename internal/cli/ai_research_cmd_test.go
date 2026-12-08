package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/aisettings"
)

// fakeAres puts an `ares` on PATH that reports version (and publishes no manifest).
func fakeAres(t *testing.T, version string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "ares")
	writeCLITestFile(t, path, "#!/bin/sh\n[ \"$1\" = \"--version\" ] || exit 2\necho "+version+"\n")
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return path
}

func researchFixture(t *testing.T) (home string, files map[string]string) {
	t.Helper()
	home = t.TempDir()
	files = map[string]string{
		"kiro":    filepath.Join(home, ".kiro", "settings", "mcp.json"),
		"copilot": filepath.Join(home, ".copilot", "mcp-config.json"),
		"claude":  filepath.Join(home, ".claude.json"),
		"codex":   filepath.Join(home, ".codex", "config.toml"),
	}
	writeCLITestFile(t, files["kiro"], `{"mcpServers":{"other":{"command":"x"}},"keep":true}`)
	writeCLITestFile(t, files["copilot"], `{"mcpServers":{}}`)
	writeCLITestFile(t, files["claude"], `{"theme":"dark"}`)
	writeCLITestFile(t, files["codex"], "model = \"gpt\"\n")
	writeCLITestFile(t, ssotFor(t, home), "# Rules\n\nkeep me\n")
	return home, files
}

// AC2: the dry run lists every file it would touch and writes none of them.
func TestResearchInstallDryRunListsEveryFileAndWritesNothing(t *testing.T) {
	fakeAres(t, "0.1.0")
	home, files := researchFixture(t)
	before := snapshotFiles(t, files)
	ssotBefore := readFile(t, ssotFor(t, home))
	out, errOut, err := runDotForTest("--home", home, "--dry-run", "ai", "mcp", "install", "ares")
	if err != nil {
		t.Fatalf("%v %s", err, errOut)
	}
	for _, want := range []string{"would write " + files["copilot"], "ares setup all --apply", "ares setup agy --apply"} {
		if !strings.Contains(out, want) {
			t.Fatalf("dry run output misses %q:\n%s", want, out)
		}
	}
	if !equalMaps(snapshotFiles(t, files), before) || readFile(t, ssotFor(t, home)) != ssotBefore {
		t.Fatal("dry run changed files")
	}
}

// AC1/AC2: install registers `ares mcp` for Copilot, and a second run changes nothing.
func TestResearchInstallRegistersCopilotIdempotently(t *testing.T) {
	ares := fakeAres(t, "0.1.0")
	home, files := researchFixture(t)
	ssotBefore := readFile(t, ssotFor(t, home))
	existingBlock := "\n<!-- dotfiles:ares:start -->\ntext from asuite\n<!-- dotfiles:ares:end -->\n"
	writeCLITestFile(t, ssotFor(t, home), ssotBefore+existingBlock)
	before := snapshotFiles(t, files)
	cfg := writeAgentsConfig(t, home, "kiro", "copilot")
	for i := 0; i < 2; i++ {
		if _, errOut, err := runDotForTest("--home", home, "--config", cfg, "ai", "mcp", "install", "ares"); err != nil {
			t.Fatalf("%v %s", err, errOut)
		}
	}
	var copilot struct {
		Servers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
			Type    string   `json:"type"`
			Tools   []string `json:"tools"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(readFile(t, files["copilot"])), &copilot); err != nil {
		t.Fatal(err)
	}
	entry := copilot.Servers["ares"]
	if entry.Command != ares || strings.Join(entry.Args, ",") != "mcp" || entry.Type != "local" || strings.Join(entry.Tools, ",") != "*" {
		t.Fatalf("Copilot entry: %+v", entry)
	}
	if got := readFile(t, ssotFor(t, home)); got != ssotBefore+existingBlock {
		t.Fatalf("MCP registration changed family instructions:\n%s", got)
	}
	for _, host := range []string{"kiro", "claude", "codex"} {
		if readFile(t, files[host]) != before[host] {
			t.Errorf("install changed %s", host)
		}
	}
	out, _, err := runDotForTest("--home", home, "--config", cfg, "--dry-run", "ai", "mcp", "install", "ares")
	if err != nil || !strings.Contains(out, "Nothing to change") {
		t.Fatalf("not idempotent: %v\n%s", err, out)
	}
	out, errOut, err := runDotForTest("--home", home, "--config", cfg, "ai", "mcp", "status", "ares")
	if err != nil || strings.Count(out, "ready") != 2 || !strings.Contains(out, "0.1.0 (supported "+aisettings.AresSupportedRange+", compiled fallback)") || strings.Contains(out+errOut, "outside the supported range") {
		t.Fatalf("status after install: %v\n%s%s", err, out, errOut)
	}
}

// AC1: without ares on PATH, install refuses and writes nothing; status says so.
func TestResearchWithoutAres(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	home, files := researchFixture(t)
	before := snapshotFiles(t, files)
	if _, _, err := runDotForTest("--home", home, "ai", "mcp", "install", "ares"); err == nil || !strings.Contains(err.Error(), "dot ai family install ares --home "+shellQuote(home)) {
		t.Fatalf("expected refusal, got %v", err)
	}
	if !equalMaps(snapshotFiles(t, files), before) {
		t.Fatal("refused install changed files")
	}
	out, errOut, err := runDotForTest("--home", home, "ai", "mcp", "status", "ares")
	if err != nil || !strings.Contains(out, "ares is not installed for "+home) || !strings.Contains(out, "missing") {
		t.Fatalf("status without ares: %v\n%s%s", err, out, errOut)
	}
}

// AC1: status warns when the installed ares is outside the supported range.
func TestResearchStatusWarnsOnVersionMismatch(t *testing.T) {
	fakeAres(t, "1.2.0")
	home, _ := researchFixture(t)
	out, errOut, err := runDotForTest("--home", home, "ai", "mcp", "status", "ares")
	if err != nil {
		t.Fatalf("%v %s", err, errOut)
	}
	if !strings.Contains(out+errOut, "installed ares 1.2.0 is outside the supported range "+aisettings.AresSupportedRange) {
		t.Fatalf("no version warning:\n%s%s", out, errOut)
	}
}

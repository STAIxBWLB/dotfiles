package aisettings

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/aitooling"
	"github.com/STAIxBWLB/dotfiles/internal/toolversion"
)

// AmemPinnedVersion is the oldest @staix/agent-mem release dot supports: 0.14.0, the version agent-hub
// pins since agent-hub#998. Every amem sharing a memory home must run 0.14.0 or later. dot never installs
// it. The `setup`, `ingest` and `mcp` forms printed here were checked against the published 0.14.0
// tarball on 2026-10-31. It is only the fallback floor: the range and the tool list come from the
// installed release's manifest (see AmemStatus.Range), so a new amem release needs no dot release.
const AmemPinnedVersion = "0.14.0"

// AmemSupportedRange is the compiled fallback range, used when the installed amem publishes none.
const AmemSupportedRange = ">=" + AmemPinnedVersion + " <1.0.0"

// AmemPackage is the npm package amem is published as.
const AmemPackage = "@staix/agent-mem"

// AmemServerName is the MCP server name amem is registered under. Tool names
// reach agents as mcp__amem__amem_search and so on.
const AmemServerName = "amem"

const (
	memoryBlockStart = "<!-- dotfiles:amem:start -->"
	memoryBlockEnd   = "<!-- dotfiles:amem:end -->"
	// legacyMemoryBlockStart and End delimit the block `dot ai mcp install amem`
	// wrote for claude-mem. Agents apply removes the retired block.
	legacyMemoryBlockStart = "<!-- dotfiles:claude-mem:start -->"
	legacyMemoryBlockEnd   = "<!-- dotfiles:claude-mem:end -->"
)

// AmemInstallResult reports what Install wrote or would write.
type AmemInstallResult struct {
	// ConfigPaths are the MCP config files that changed (or would change).
	ConfigPaths []string
	// Manual holds the exact lines for the clients `amem setup` registers
	// (Claude Code, Codex, Kimi, Qwen, pi, Antigravity); dot writes none of
	// their files.
	Manual []string
}

// AmemStatus is the read-only health of the amem integration.
type AmemStatus struct {
	CopilotMCP bool
	// PiAgents reports pi's instructions target. `amem setup pi` registers its
	// MCP server and capture extension.
	PiAgents            bool
	InstructionsEnabled bool
	// Selected says which MCP agents the saved selection covers. An agent outside it is not
	// "missing": dot was told not to manage it.
	Selected map[string]bool
	// AmemPath is the amem executable found on PATH, empty when missing.
	AmemPath string
	// Version is `amem --version` output, empty when it could not be read.
	Version string
	// Manifest is what the installed amem publishes about itself; zero when it publishes nothing.
	Manifest toolversion.Manifest
}

// Installed is the installed amem version: the manifest's, else the one in `amem --version`.
func (s AmemStatus) Installed() string { return installedVersion(s.Manifest, s.Version) }

// Range is the supported range: the manifest's when it publishes one, else AmemSupportedRange.
func (s AmemStatus) Range() string { return supportedRange(s.Manifest, AmemSupportedRange) }

func installedVersion(m toolversion.Manifest, versionOutput string) string {
	if m.Version != "" {
		return m.Version
	}
	return toolversion.Find(versionOutput)
}

func supportedRange(m toolversion.Manifest, fallback string) string {
	if m.Supported != "" {
		return m.Supported
	}
	return fallback
}

// AmemManager registers amem's MCP stdio server for Copilot, which
// `amem setup` does not configure. It writes no launchd agent and starts no process.
type AmemManager struct {
	HomeDir string
	// AmemPath is the absolute path of the amem executable. Required to install.
	AmemPath string
	// SelectedAgents nil registers every supported agent. A non-nil selection
	// limits writes to those agents.
	SelectedAgents []string
	// KimiHome is an explicitly adopted native Kimi Code home, never ~/.kimi.
	KimiHome string
	// ExplicitHome forbids integrating a different live user/profile domain.
	ExplicitHome bool
	// Version reads the installed amem version; nil runs `amem --version`.
	Version func(ctx context.Context, amemPath string) (string, error)
	// Manifest reads what the installed amem publishes; nil runs toolversion.Read.
	Manifest func(ctx context.Context, amemPath string) toolversion.Manifest
}

func NewAmemManager(homeDir, amemPath string) *AmemManager {
	return &AmemManager{HomeDir: homeDir, AmemPath: amemPath}
}

func (m *AmemManager) KimiMCPPath() string {
	if filepath.IsAbs(m.KimiHome) {
		return filepath.Join(m.KimiHome, "mcp.json")
	}
	return filepath.Join(m.HomeDir, ".kimi-code", "mcp.json")
}

func (m *AmemManager) QwenMCPPath() string {
	return filepath.Join(m.HomeDir, ".qwen", "settings.json")
}

// AntigravityMCPPath is the Antigravity CLI's shared MCP config.
func (m *AmemManager) AntigravityMCPPath() string {
	return filepath.Join(m.HomeDir, ".gemini", "config", "mcp_config.json")
}

// PiAgentsPath is pi's global instructions target. pi takes no MCP entry.
func (m *AmemManager) PiAgentsPath() string {
	return filepath.Join(m.HomeDir, ".pi", "agent", "AGENTS.md")
}

func (m *AmemManager) CopilotMCPPath() string {
	return filepath.Join(m.HomeDir, ".copilot", "mcp-config.json")
}

func kiroMCPSyncSteps(home string, explicit bool) string {
	engine := aitooling.New(aitooling.Options{HomeDir: home, ExplicitHome: explicit})
	command := engine.SuiteCommandPrefix() + "asuite sync --hosts kiro"
	return command + " (preview), then " + command + " --apply"
}

func kiroMCPSetup(home string, explicit bool) string {
	return "Kiro (agent-suite v0.1.15+, in the intended Kiro profile): " + kiroMCPSyncSteps(home, explicit)
}

func (m *AmemManager) selected(agent string) bool {
	if m.SelectedAgents == nil {
		return true
	}
	for _, id := range m.SelectedAgents {
		if id == agent {
			return true
		}
	}
	return false
}

// manualLines are the person's own steps. `amem setup` registers the MCP server
// as "amem" (the name the grant in internal/aipolicy is keyed on) and the capture
// hooks, and refuses --apply outside a person's terminal, so dot only prints it.
func (m *AmemManager) manualLines() []string {
	return []string{
		"Claude Code, Codex, Kimi, Qwen, pi (MCP and capture): amem setup all --apply   # in your terminal; one client: amem setup claude --apply",
		"Claude Code: use either `amem setup claude` or the agent-mem plugin, not both; each registers the MCP server and the hooks",
		"Antigravity (MCP, per repository): run `amem setup agy --apply` inside each repository; amem never writes the global config",
		"Without the setup hooks: run `amem ingest codex` (or kimi, pi, qwen) from the project after a session",
	}
}

// Plan returns what Install would change, writing nothing.
func (m *AmemManager) Plan() (AmemInstallResult, error) { return m.install(true) }

// Install registers amem as an MCP server for Copilot when selected,
// and returns the `amem setup` lines for the rest. It never starts
// a process and writes no launchd agent.
func (m *AmemManager) Install() (AmemInstallResult, error) { return m.install(false) }

func (m *AmemManager) install(dryRun bool) (AmemInstallResult, error) {
	if m.AmemPath == "" || !filepath.IsAbs(m.AmemPath) {
		return AmemInstallResult{}, errors.New("amem executable path must be absolute: install the exact @staix/agent-mem version first, then re-run")
	}
	// An explicit --home may be another user's live profile: a real write needs the person to have
	// said which agents. A plan writes nothing, so it can show what a selection would do.
	if m.ExplicitHome && m.SelectedAgents == nil && !dryRun {
		return AmemInstallResult{}, errors.New("--home or DOTFILES_HOME requires an explicit agent selection; select agents with dot ai setup --agents <ids> for that home, or pass --config with modules.ai.tooling.agents")
	}
	result := AmemInstallResult{Manual: m.manualLines()}
	if m.selected("kiro") {
		result.Manual = append(result.Manual, kiroMCPSetup(m.HomeDir, m.ExplicitHome))
	}
	var err error
	result.ConfigPaths, err = registerCopilotMCP(m.selected("copilot"), m.CopilotMCPPath(), AmemServerName, m.AmemPath, dryRun)
	return result, err
}

// sameExecutable accepts an exact match, or two absolute paths that exist and
// name the same file.
func sameExecutable(configured, want string) bool {
	if configured == "" || want == "" {
		return false
	}
	if configured == want {
		return true
	}
	if !filepath.IsAbs(configured) || !filepath.IsAbs(want) {
		return false
	}
	a, errA := os.Stat(configured)
	b, errB := os.Stat(want)
	return errA == nil && errB == nil && !a.IsDir() && !b.IsDir() && os.SameFile(a, b)
}

// Status reads the integration without writing or starting anything.
func (m *AmemManager) Status(ctx context.Context, ssotPath string) AmemStatus {
	status := AmemStatus{
		CopilotMCP: hasMCPServer(m.CopilotMCPPath(), AmemServerName, m.AmemPath),
		AmemPath:   m.AmemPath,
		Selected: map[string]bool{
			"copilot": m.selected("copilot"), "pi": m.selected("pi"),
		},
	}
	if info, err := os.Stat(m.PiAgentsPath()); err == nil && !info.IsDir() {
		status.PiAgents = true
	}
	status.InstructionsEnabled = HasMemoryInstructions(ssotPath)
	if m.AmemPath != "" {
		read := m.Version
		if read == nil {
			read = amemVersion
		}
		if version, err := read(ctx, m.AmemPath); err == nil {
			status.Version = version
		}
		manifest := m.Manifest
		if manifest == nil {
			manifest = func(ctx context.Context, path string) toolversion.Manifest {
				return toolversion.Read(ctx, path, AmemPackage)
			}
		}
		status.Manifest = manifest(ctx, m.AmemPath)
	}
	return status
}

func HasMemoryInstructions(path string) bool {
	raw, err := os.ReadFile(path)
	return err == nil && bytes.Contains(raw, []byte(memoryBlockStart)) && bytes.Contains(raw, []byte(memoryBlockEnd)) &&
		!bytes.Contains(raw, []byte(legacyMemoryBlockStart))
}

func fileModeOrDefault(path string, fallback fs.FileMode) fs.FileMode {
	if info, err := os.Stat(path); err == nil {
		return info.Mode().Perm()
	}
	return fallback
}

func atomicWriteFile(path string, content []byte, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if err := temp.Chmod(mode); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(content); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempPath, path)
}

// amemVersion runs `amem --version` with a short deadline. A failure leaves the
// version unknown; status reports that rather than guessing.
func amemVersion(ctx context.Context, amemPath string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, amemPath, "--version").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

package aisettings

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	osexec "os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/aitooling"
	"github.com/STAIxBWLB/dotfiles/internal/config"
	"github.com/STAIxBWLB/dotfiles/internal/ui"

	dotexec "github.com/STAIxBWLB/dotfiles/internal/exec"
	dottemplate "github.com/STAIxBWLB/dotfiles/internal/template"
)

const (
	AgentsSSOTRelPath = ".config/dotfiles/agents"
	AgentsSSOTName    = "AGENTS.md"

	agentsManagedHeader  = "<!-- managed by dot ai agents - edit ~/.config/dotfiles/agents/AGENTS.md -->"
	agentsOverlayPattern = "<!-- overlay:%s -->"

	// Claude's plugin delivers these rules per profile. All profiles share one render.
	claudeRulesPlugin = "alean"
)

// Grok reads the Claude render plus exactly the family blocks omitted here.
var claudeOmittedBlocks = []string{claudeRulesPlugin}

var defaultAgentSections = []string{
	"Identity",
	"How I Work",
	"Writing Style",
	"Text Encoding",
	"Operating Principles",
	"Project Conventions",
	"System Resource Safety",
	"Tool-Specific Notes",
	"Custom",
}

// AgentsManager manages the shared AI agents instruction SSOT and deployed
// per-tool copies.
type AgentsManager struct {
	Runner         *dotexec.Runner
	HomeDir        string
	SSOTDir        string
	Tools          []AgentTool
	SelectedTools  []string
	SelectionError error
	ExplicitHome   bool
	profilePass    bool
	// Out receives progress and prompt output; nil means os.Stdout.
	Out io.Writer
}

// out returns the writer progress and prompt output goes to: m.Out when set,
// os.Stdout when m or m.Out is nil.
func (m *AgentsManager) out() io.Writer {
	if m == nil || m.Out == nil {
		return os.Stdout
	}
	return m.Out
}

// AgentStatus describes one rendered target's sync state.
type AgentStatus struct {
	Tool          AgentTool
	TargetPath    string
	TargetExists  bool
	SSOTExists    bool
	SSOTHash      string
	RenderedHash  string
	TargetHash    string
	Drift         string
	OverlayExists bool
	// Detail explains how to repair a source-invalid or shared-file drift.
	Detail string
}

// SourceMarkerError reports managed block markers in the shared source that a
// target's render cannot resolve. Only that target is affected.
type SourceMarkerError struct {
	Path string
	Err  error
}

func (e *SourceMarkerError) Error() string {
	return fmt.Sprintf("%s: %v", e.Path, e.Err)
}

func (e *SourceMarkerError) Unwrap() error { return e.Err }

// ApplyOptions controls AgentsManager.Apply.
type ApplyOptions struct {
	Tools  []string
	DryRun bool
	Force  bool
	// PreviewSSOT replaces the on-disk source only for a dry run. Nil reads the file.
	PreviewSSOT []byte
}

// ApplyResult summarizes an agents apply operation.
type ApplyResult struct {
	Items    []AgentApplyItem
	Warnings []string
	// Skipped lists targets left unchanged because their render failed.
	Skipped []string
	DryRun  bool
}

// AgentApplyItem captures one planned or applied target change.
type AgentApplyItem struct {
	ToolID       string
	TargetPath   string
	Changed      bool
	Remove       bool
	BackedUp     bool
	BackupPath   string
	Conflict     bool
	ExpectedHash string
	ActualHash   string
	Diff         string
}

// ProtectedWriteConflictError reports a live target changed outside the last
// dot-managed apply state, so overwriting it requires explicit force.
type ProtectedWriteConflictError struct {
	ToolID       string
	TargetPath   string
	ExpectedHash string
	ActualHash   string
}

func (e *ProtectedWriteConflictError) Error() string {
	return fmt.Sprintf("protected write conflict for %s target %s (expected last-applied hash %s, got %s); rerun `dot ai agents apply --tool %s --force` after reviewing the diff",
		e.ToolID, e.TargetPath, shortHashForMessage(e.ExpectedHash), shortHashForMessage(e.ActualHash), e.ToolID)
}

// PullOptions controls copying a live tool target back into the SSOT.
type PullOptions struct {
	FromTool string
	Yes      bool
	Force    bool
}

// PullResult summarizes a pull operation.
type PullResult struct {
	FromTool   string
	SourcePath string
	SSOTPath   string
	BackupPath string
	Changed    bool
}

// InitOptions controls SSOT initialization.
type InitOptions struct {
	FromCurrent string
	Yes         bool
	Force       bool
}

// InitResult summarizes SSOT initialization.
type InitResult struct {
	Path       string
	Created    bool
	FromTool   string
	BackupPath string
}

// AuthorOptions controls assisted SSOT authoring.
type AuthorOptions struct {
	FromCurrent    string
	NonInteractive bool
	Section        string
	Value          string
	Yes            bool
}

// AuthorResult summarizes assisted authoring.
type AuthorResult struct {
	Path     string
	Changed  bool
	Sections []string
}

// ShowOptions controls SSOT display.
type ShowOptions struct {
	RenderedTool    string
	WithLineNumbers bool
}

type agentsState struct {
	LastApplied map[string]string `json:"lastApplied"`
}

type agentApplyPlan struct {
	id           string
	target       string
	rendered     string
	renderedHash string
	changed      bool
	item         AgentApplyItem
	conflict     bool
}

// NewAgentsManager returns an agents manager rooted at homeDir.
func NewAgentsManager(runner *dotexec.Runner, homeDir string, explicitHome ...bool) *AgentsManager {
	m := &AgentsManager{
		Runner:  runner,
		HomeDir: homeDir,
		Tools:   RegisteredAgentTools(),
	}
	m.ExplicitHome = len(explicitHome) > 0 && explicitHome[0]
	var state *config.UserState
	var err error
	actual, _ := os.UserHomeDir()
	if !m.ExplicitHome && filepath.Clean(homeDir) == filepath.Clean(actual) {
		state, err = config.LoadState()
	} else {
		state, err = config.LoadStateForHome(homeDir)
	}
	if err != nil {
		m.SelectionError = err
	} else if state.Modules.AI.Tooling != nil {
		m.SelectedTools = append([]string{}, state.Modules.AI.Tooling.Agents...)
	}
	return m
}

// SSOTPath returns the absolute path to the shared AGENTS.md file.
func (m *AgentsManager) SSOTPath() string {
	return filepath.Join(m.ssotDir(), AgentsSSOTName)
}

// SSOTDirPath returns the absolute path to the agents SSOT directory.
func (m *AgentsManager) SSOTDirPath() string {
	return m.ssotDir()
}

// StatePath returns the absolute path to the apply-state file. The state
// records this machine's rendered targets, so it lives in the machine-local
// data tree next to the agents backups, never in the SSOT dir that is synced
// between machines.
func (m *AgentsManager) StatePath() string {
	return filepath.Join(m.homeDir(), ".local", "share", "dotfiles", "agents", "state.json")
}

// Without a selection, optional tools need an existing target. Grok's own
// home also opts it in so a first apply can create the rules file.
func (m *AgentsManager) DefaultApplyTools() []string {
	if m.SelectedTools != nil {
		ids := []string{}
		for _, tool := range m.registry() {
			if m.toolSelected(tool.ID) && !containsAgentID(ids, tool.ID) {
				ids = append(ids, tool.ID)
			}
		}
		return ids
	}
	var ids []string
	seen := map[string]bool{}
	for _, tool := range m.registry() {
		target, err := m.TargetPath(tool.ID)
		if err != nil {
			continue
		}
		if !seen[tool.ID] && (!tool.Optional || agentTargetPresent(tool.ID, target)) {
			ids = append(ids, tool.ID)
			seen[tool.ID] = true
		}
	}
	return ids
}

func agentTargetPresent(id, target string) bool {
	if _, err := os.Lstat(target); err == nil {
		return true
	}
	if id == "grok" {
		home, err := os.Stat(filepath.Dir(filepath.Dir(target)))
		return err == nil && home.IsDir()
	}
	return false
}

// toolSelected reports whether a registered target belongs to the saved
// selection. Grok also reads ~/.claude/CLAUDE.md through Claude compatibility.
func (m *AgentsManager) toolSelected(id string) bool {
	return containsAgentID(m.SelectedTools, id) || (id == "claude" && containsAgentID(m.SelectedTools, "grok"))
}

// Tool returns a registered tool by id.
func (m *AgentsManager) Tool(id string) (AgentTool, bool) {
	id = strings.ToLower(strings.TrimSpace(id))
	for _, tool := range m.registry() {
		if tool.ID == id {
			return tool, true
		}
		for _, alias := range tool.Aliases {
			if strings.ToLower(strings.TrimSpace(alias)) == id {
				return tool, true
			}
		}
	}
	return AgentTool{}, false
}

// TargetPath returns a registered tool target path as an absolute path.
func (m *AgentsManager) TargetPath(toolID string) (string, error) {
	tool, ok := m.Tool(toolID)
	if !ok {
		return "", fmt.Errorf("unknown agents tool %q", toolID)
	}
	if err := validateInstructionOverride(m.homeDir(), tool.ID, m.ExplicitHome); err != nil {
		return "", err
	}
	return InstructionPath(m.homeDir(), tool.ID, m.ExplicitHome, m.expandHome(tool.TargetPath)), nil
}

// Status reports SSOT drift for every registered tool.
func (m *AgentsManager) Status() ([]AgentStatus, error) {
	ssotPath := m.SSOTPath()
	ssotBytes, ssotErr := os.ReadFile(ssotPath)
	ssotExists := ssotErr == nil
	if ssotErr != nil && !os.IsNotExist(ssotErr) {
		return nil, fmt.Errorf("read SSOT: %w", ssotErr)
	}

	var out []AgentStatus
	for _, tool := range m.registry() {
		if m.SelectedTools != nil && !m.toolSelected(tool.ID) {
			continue
		}
		target, err := m.TargetPath(tool.ID)
		if err != nil {
			return nil, err
		}
		st := AgentStatus{
			Tool:       tool,
			TargetPath: target,
			SSOTExists: ssotExists,
		}
		if ssotExists {
			st.SSOTHash = normalizedHash(ssotBytes)
			rendered, overlayExists, err := m.renderTool(tool, ssotBytes)
			var markerErr *SourceMarkerError
			switch {
			case errors.As(err, &markerErr):
				st.Detail = err.Error()
			case err != nil:
				return nil, err
			default:
				if rendered != "" {
					st.RenderedHash = agentTargetHash(tool.ID, []byte(rendered))
				}
				st.OverlayExists = overlayExists
			}
		}
		targetBytes, err := os.ReadFile(target)
		if err == nil {
			st.TargetExists = true
			st.TargetHash = agentTargetHash(tool.ID, targetBytes)
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("read target %s: %w. Check the target's links and permissions and make sure it is a readable file", target, err)
		}

		switch {
		case !ssotExists:
			st.Drift = "ssot-missing"
		case st.Detail != "":
			st.Drift = "source-invalid"
		case st.RenderedHash == "" && st.TargetExists:
			st.Drift = "removal-pending"
		case st.RenderedHash == "":
			st.Drift = "in-sync"
		case !st.TargetExists:
			st.Drift = "target-missing"
		case st.TargetHash == st.RenderedHash:
			st.Drift = "in-sync"
		default:
			st.Drift = "out-of-sync"
		}
		out = append(out, st)
	}
	if !m.profilePass && (m.SelectedTools == nil || containsAgentID(m.SelectedTools, "codex")) {
		if extra, _ := m.codexProfilePlan(); extra != nil {
			extra.Tools = []AgentTool{{ID: "codex", DisplayName: "Codex standard profile", TargetPath: "~/.codex/AGENTS.md", OverlayFile: "codex.md"}}
			statuses, err := extra.Status()
			if err != nil {
				return nil, err
			}
			out = append(out, statuses...)
		}
	}
	conflicts, err := m.sharedAgentTargets()
	if err != nil {
		return nil, err
	}
	for i := range out {
		for _, conflict := range conflicts {
			if out[i].TargetPath == conflict.first.path || out[i].TargetPath == conflict.second.path {
				out[i].Drift = "shared-file"
				out[i].Detail = conflict.Error()
				break
			}
		}
		if out[i].Tool.ID == "qwen" && out[i].Drift == "in-sync" {
			ready, err := m.qwenContextReady()
			if err != nil {
				return nil, err
			}
			if !ready {
				out[i].Drift = "context-missing"
			}
		}
	}
	return out, nil
}

// Render returns the SSOT rendered for one tool, including its optional overlay.
func (m *AgentsManager) Render(toolID string) (string, error) {
	return m.render(toolID, nil)
}

func (m *AgentsManager) render(toolID string, ssotBytes []byte) (string, error) {
	tool, ok := m.Tool(toolID)
	if !ok {
		return "", fmt.Errorf("unknown agents tool %q", toolID)
	}
	if ssotBytes == nil {
		var err error
		ssotBytes, err = os.ReadFile(m.SSOTPath())
		if err != nil {
			return "", fmt.Errorf("read SSOT: %w", err)
		}
	}
	rendered, _, err := m.renderTool(tool, ssotBytes)
	return rendered, err
}

// SuiteInstructionBlock is one active tool's text from asuite blocks --json.
type SuiteInstructionBlock struct {
	Tool string `json:"tool"`
	Text string `json:"text"`
}

type SuiteBlockResult struct {
	Changed     bool
	Warning     string
	Backup      string
	PreviewSSOT []byte // proposed source when a dry run would change it
}

var errUnexpectedSuiteMarker = errors.New("unexpected managed marker in asuite block")
var dotBlockMarker = regexp.MustCompile(`<!-- dotfiles:[^\r\n]*?:(?:start|end) -->`)

// Match each end to its own start. An unrelated end cannot close an
// enclosing block or make its headings editable.
type openInstructionBlocks map[string]int

func (open openInstructionBlocks) scan(text string) {
	for _, marker := range dotBlockMarker.FindAllString(text, -1) {
		if name, start := strings.CutSuffix(marker, ":start -->"); start {
			open[name]++
		} else {
			name := strings.TrimSuffix(marker, ":end -->")
			if open[name] > 1 {
				open[name]--
			} else {
				delete(open, name)
			}
		}
	}
}

func nestedInstructionBlock(before, body string) bool {
	open := openInstructionBlocks{}
	open.scan(before)
	return len(open) != 0 || dotBlockMarker.MatchString(body)
}

// ApplySuiteBlocks updates the returned blocks and removes the retired
// claude-mem block. It backs up the source once before replacing it. A malformed
// record or marker leaves the source intact.
func (m *AgentsManager) ApplySuiteBlocks(blocks []SuiteInstructionBlock, dryRun bool) (SuiteBlockResult, error) {
	if m.SelectionError != nil {
		return SuiteBlockResult{}, fmt.Errorf("read tooling selection: %w", m.SelectionError)
	}
	path := m.SSOTPath()
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return SuiteBlockResult{}, nil
	}
	if err != nil {
		return SuiteBlockResult{}, fmt.Errorf("read agents SSOT: %w", err)
	}
	seen := make(map[string]bool, len(blocks))
	next := string(raw)
	for _, block := range blocks {
		if !aitooling.ValidSuiteToolID(block.Tool) || seen[block.Tool] || strings.TrimSpace(block.Text) == "" {
			return SuiteBlockResult{Warning: "family instruction blocks left unchanged: invalid or duplicate asuite block; check asuite blocks --json"}, nil
		}
		seen[block.Tool] = true
		next, err = patchSuiteInstructionBlock(next, block)
		if errors.Is(err, errUnexpectedSuiteMarker) {
			suite := aitooling.New(aitooling.Options{HomeDir: m.homeDir(), ExplicitHome: m.ExplicitHome})
			err = fmt.Errorf("%w for %s. Inspect %sasuite blocks --json and run %s",
				err, block.Tool, suite.SuiteCommandPrefix(), suite.SuiteMutationHint("update "+block.Tool))
		}
		if err != nil {
			return SuiteBlockResult{Warning: fmt.Sprintf("family instruction blocks left unchanged in %s: %v", path, err)}, nil
		}
	}
	next, err = removeInstructionBlock(next, "claude-mem", legacyMemoryBlockStart, legacyMemoryBlockEnd)
	if err != nil {
		return SuiteBlockResult{Warning: fmt.Sprintf("family instruction blocks left unchanged in %s: %v", path, err)}, nil
	}
	if next == string(raw) {
		return SuiteBlockResult{}, nil
	}
	if dryRun || m.runner().DryRun {
		return SuiteBlockResult{Changed: true, PreviewSSOT: []byte(next)}, nil
	}
	backup, err := m.backupSSOT()
	if err != nil {
		return SuiteBlockResult{}, fmt.Errorf("back up agents SSOT before updating family blocks: %w", err)
	}
	if err := atomicWriteFile(path, []byte(next), fileModeOrDefault(path, 0o644)); err != nil {
		return SuiteBlockResult{}, err
	}
	return SuiteBlockResult{Changed: true, Backup: backup}, nil
}

func removeInstructionBlock(content, name, startMarker, endMarker string) (string, error) {
	rest, _, err := splitInstructionBlock(content, name, startMarker, endMarker)
	return rest, err
}

// Keep the original marker lines and their line endings. Surrounding blank
// lines belong to the source layout, not to the extracted rules.
func splitInstructionBlock(content, name, startMarker, endMarker string) (string, string, error) {
	starts, ends := strings.Count(content, startMarker), strings.Count(content, endMarker)
	if starts == 0 && ends == 0 {
		return content, "", nil
	}
	start, end := strings.Index(content, startMarker), strings.Index(content, endMarker)
	if starts != 1 || ends != 1 || end < start+len(startMarker) ||
		nestedInstructionBlock(content[:start], content[start+len(startMarker):end]) {
		return "", "", fmt.Errorf("malformed, duplicate or nested %s markers; edit the file so the block has one start and one end marker, then apply again", name)
	}
	head, tail := content[:start], content[end+len(endMarker):]
	newline := "\n"
	if strings.HasPrefix(tail, "\r\n") {
		newline = "\r\n"
	}
	tail = strings.TrimPrefix(tail, newline)
	block := content[start : len(content)-len(tail)]
	if head == "" || strings.HasSuffix(head, newline+newline) {
		tail = strings.TrimPrefix(tail, newline)
	}
	// patchSuiteInstructionBlock appends the Claude rules block after exactly
	// one separator; dropping it restores the source's own ending.
	if name == claudeRulesPlugin && tail == "" && strings.HasSuffix(head, newline) {
		head = strings.TrimSuffix(head, newline)
	}
	return head + tail, block, nil
}

func suiteBlockMarkers(tool string) (string, string) {
	markerID := "asuite:" + tool
	switch tool {
	case "amem", "vmem", "ares":
		// Reuse the existing dot markers for the three legacy compiled blocks.
		markerID = tool
	}
	return "<!-- dotfiles:" + markerID + ":start -->", "<!-- dotfiles:" + markerID + ":end -->"
}

func patchSuiteInstructionBlock(content string, block SuiteInstructionBlock) (string, error) {
	start, end := suiteBlockMarkers(block.Tool)
	text := block.Text
	trimmed := strings.TrimRight(text, "\r\n")
	if strings.HasPrefix(trimmed, start) && strings.HasSuffix(trimmed, end) {
		text = trimmed[len(start) : len(trimmed)-len(end)]
		text = strings.TrimPrefix(text, "\r\n")
		text = strings.TrimPrefix(text, "\n")
	}
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("empty asuite block for %s; check asuite blocks --json", block.Tool)
	}
	if dotBlockMarker.MatchString(text) {
		return "", errUnexpectedSuiteMarker
	}
	newline := "\n"
	if strings.Contains(content, "\r\n") {
		newline = "\r\n"
	}
	replacement := start + newline + text
	if !strings.HasSuffix(text, "\n") {
		replacement += newline
	}
	replacement += end
	if !strings.Contains(content, start) && !strings.Contains(content, end) {
		if nestedInstructionBlock(content, "") {
			return "", fmt.Errorf("cannot append %s inside an unclosed managed block; restore its end marker before applying", block.Tool)
		}
		separator := ""
		if content != "" && block.Tool == claudeRulesPlugin {
			// One separator, whatever the ending, so the Claude render can
			// remove the block and get back the exact source.
			separator = newline
		} else if content != "" {
			if !strings.HasSuffix(content, newline) {
				separator = newline + newline
			} else if !strings.HasSuffix(content, newline+newline) {
				separator = newline
			}
		}
		return content + separator + replacement + newline, nil
	}
	i, j := strings.Index(content, start), strings.Index(content, end)
	if i >= 0 && j >= i+len(start) && nestedInstructionBlock(content[:i], content[i+len(start):j]) {
		return "", fmt.Errorf("nested managed markers for %s; reconcile them before applying", block.Tool)
	}
	return patchBlock(content, start, end, replacement)
}

// agentTargetLocation identifies an existing file by inode. Before the first
// apply, compare the nearest existing directory and the suffix to be created.
func agentTargetLocation(path string) (os.FileInfo, string, error) {
	var suffix string
	for {
		info, err := os.Stat(path)
		if !os.IsNotExist(err) {
			return info, suffix, err
		}
		dir, name := filepath.Split(path)
		// WriteFile follows a dangling link and creates its destination.
		// Keep ".." intact until Stat has followed any directory links.
		link, err := os.Readlink(path)
		if err == nil {
			if !filepath.IsAbs(link) {
				link = dir + link
			}
			path = link
			continue
		}
		if !os.IsNotExist(err) {
			return nil, "", err
		}
		suffix = filepath.Join(name, suffix)
		path = strings.TrimSuffix(dir, string(filepath.Separator))
		if path == "" {
			path = filepath.Dir(dir)
		}
	}
}

// codexProfilePlan extends codexStandardProfile to dangling links. Require
// the same existing parent and the exact same missing suffix.
// An empty suffix identifies an existing inode, which can have two hard links.
func (m *AgentsManager) codexProfilePlan() (extra *AgentsManager, createDir string) {
	extra = m.codexStandardProfile()
	if extra == nil {
		return nil, ""
	}
	active, err := m.TargetPath("codex")
	if err != nil {
		return extra, "" // The managed target check reports resolution errors.
	}
	parent, suffix, err := agentTargetLocation(active)
	if err != nil || suffix == "" {
		return extra, ""
	}
	standard := filepath.Join(m.homeDir(), ".codex", "AGENTS.md")
	base, rest, err := agentTargetLocation(standard)
	if err != nil || suffix != rest || !os.SameFile(parent, base) {
		return extra, ""
	}
	// A link in the active directory can predate the standard directory.
	// Only create that managed directory, never arbitrary link destinations.
	dir := filepath.Dir(standard)
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		return nil, dir
	}
	return nil, ""
}

type agentTarget struct {
	id, path, suffix string
	info             os.FileInfo
}

type agentTargetConflict struct {
	first, second agentTarget
	repair        string
}

func (c agentTargetConflict) Error() string {
	return fmt.Sprintf("%s target %s and %s target %s resolve to the same file. %s, then apply again",
		c.first.id, c.first.path, c.second.id, c.second.path, c.repair)
}

// Replacing a file link cannot separate two names for the same directory
// entry. Compare the directories without following either final file link.
func sameAgentEntry(a, b string) bool {
	if a == b {
		return true
	}
	if filepath.Base(a) != filepath.Base(b) {
		return false
	}
	left, leftSuffix, err := agentTargetLocation(filepath.Dir(a))
	if err != nil {
		return false
	}
	right, rightSuffix, err := agentTargetLocation(filepath.Dir(b))
	return err == nil && strings.EqualFold(leftSuffix, rightSuffix) && os.SameFile(left, right)
}

func (m *AgentsManager) agentTargetRepair(a, b agentTarget) string {
	// The standard Codex directory stays managed even if the user moves
	// CODEX_HOME or removes an active profile link to the standard file.
	standard := filepath.Join(m.homeDir(), ".codex", "AGENTS.md")
	if b.id == "codex" {
		a, b = b, a
	}
	if a.id == "codex" && b.id != "codex" && a.path != standard && sameAgentEntry(standard, b.path) {
		a.path = standard
	}
	if !sameAgentEntry(a.path, b.path) {
		return "Replace the link with a separate regular file"
	}
	if a.id == "codex" && b.id == "codex" {
		return "Set CODEX_HOME to the standard directory or choose a directory that differs by more than letter case"
	}
	step := "Give the agents separate directories"
	if a.suffix != b.suffix {
		step += " with names that differ by more than letter case"
	}
	actual, _ := os.UserHomeDir()
	if !m.ExplicitHome && filepath.Clean(m.homeDir()) == filepath.Clean(actual) {
		var settings []string
		if a.id == "codex" && (a.path != standard || os.Getenv("CODEX_HOME") == filepath.Dir(standard)) {
			settings = append(settings, "CODEX_HOME")
		}
		if a.id == "kimi" || b.id == "kimi" {
			settings = append(settings, "KIMI_CODE_HOME")
		}
		if a.id == "opencode" || b.id == "opencode" {
			key := "OPENCODE_CONFIG_DIR"
			if os.Getenv(key) == "" {
				key = "XDG_CONFIG_HOME"
			}
			settings = append(settings, key)
		}
		if len(settings) > 0 {
			step += " (check " + strings.Join(settings, " and ") + ")"
		}
	}
	return step + " or change the selection with dot ai setup --agents"
}

// Inspect the full managed selection even for a single-tool apply. A write
// through another name can change a file the command promised to leave alone.
func (m *AgentsManager) sharedAgentTargets() ([]agentTargetConflict, error) {
	if m.profilePass {
		return nil, nil // The outer manager includes the standard Codex profile.
	}
	ids, err := m.resolveToolIDs(nil)
	if err != nil {
		return nil, err
	}
	var seen []agentTarget
	var conflicts []agentTargetConflict
	check := func(manager *AgentsManager, id string) error {
		path, err := manager.TargetPath(id)
		if err != nil {
			return err
		}
		info, suffix, err := agentTargetLocation(path)
		if err != nil {
			return fmt.Errorf("cannot resolve %s target %s: %w. Check the target's links and permissions and make sure its parent is a directory before applying", id, path, err)
		}
		current := agentTarget{id, path, suffix, info}
		for _, prev := range seen {
			// ponytail: this also refuses distinct missing names on case-sensitive
			// volumes. Probe the parent volume as in #612 if that becomes a problem.
			if strings.EqualFold(suffix, prev.suffix) && os.SameFile(info, prev.info) {
				conflicts = append(conflicts, agentTargetConflict{prev, current, m.agentTargetRepair(prev, current)})
			}
		}
		seen = append(seen, current)
		return nil
	}
	for _, id := range ids {
		if err := check(m, id); err != nil {
			return nil, err
		}
	}
	if containsAgentID(ids, "codex") {
		if extra, _ := m.codexProfilePlan(); extra != nil {
			if err := check(extra, "codex"); err != nil {
				return nil, err
			}
		}
	}
	return conflicts, nil
}

func (m *AgentsManager) checkAgentTargets(ids []string) error {
	conflicts, err := m.sharedAgentTargets()
	if err != nil {
		return err
	}
	for _, c := range conflicts {
		if containsAgentID(ids, c.first.id) || containsAgentID(ids, c.second.id) {
			return c
		}
	}
	return nil
}

// CheckApplyTargets lets a caller refuse shared files before refreshing the
// source. Apply checks again at the write boundary for every caller.
func (m *AgentsManager) CheckApplyTargets(tools []string) error {
	ids, err := m.applyToolIDs(tools)
	if err != nil {
		return err
	}
	return m.checkAgentTargets(ids)
}

// Apply renders the SSOT to the selected tool targets. A caller requesting
// all registered tools still needs an existing Grok home for implicit writes.
func (m *AgentsManager) Apply(opts ApplyOptions) (*ApplyResult, error) {
	ids, err := m.applyToolIDs(opts.Tools)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return &ApplyResult{DryRun: opts.DryRun || m.runner().DryRun}, nil
	}
	if err := m.checkAgentTargets(ids); err != nil {
		return nil, err
	}
	state, err := m.readState()
	if err != nil {
		return nil, err
	}
	effectiveDryRun := opts.DryRun || m.runner().DryRun
	var pendingGrok bool
	if containsAgentID(ids, "grok") {
		pendingGrok, err = m.loadGrokRecovery(state)
		if err != nil {
			return nil, err
		}
	}
	if !effectiveDryRun {
		opts.PreviewSSOT = nil
	}
	result := &ApplyResult{DryRun: effectiveDryRun}
	plans := make([]agentApplyPlan, 0, len(ids))
	var firstConflict *ProtectedWriteConflictError
	for _, id := range ids {
		target, err := m.TargetPath(id)
		if err != nil {
			return nil, err
		}
		rendered, err := m.render(id, opts.PreviewSSOT)
		var markerErr *SourceMarkerError
		if errors.As(err, &markerErr) && len(ids) > 1 {
			// One target's unresolvable block must not stop the others.
			result.Warnings = append(result.Warnings, fmt.Sprintf("%s left unchanged: %v", id, err))
			result.Skipped = append(result.Skipped, id)
			continue
		}
		if err != nil {
			return nil, err
		}
		// A missing file has no hash. An existing zero-byte file has a
		// real hash and still needs conflict protection before removal.
		var renderedHash, targetHash string
		if rendered != "" {
			renderedHash = agentTargetHash(id, []byte(rendered))
		}
		targetBytes, targetErr := os.ReadFile(target)
		if targetErr == nil {
			targetHash = agentTargetHash(id, targetBytes)
		} else if !os.IsNotExist(targetErr) {
			return nil, fmt.Errorf("read target %s: %w. Check the target's links and permissions and make sure it is a readable file", target, targetErr)
		}
		changed := targetHash != renderedHash

		item := AgentApplyItem{
			ToolID:     id,
			TargetPath: target,
			Changed:    changed,
			Remove:     changed && renderedHash == "",
		}
		if changed {
			item.Diff = unifiedTextDiff("target/"+id, "rendered/"+id, string(targetBytes), rendered)
		}

		plan := agentApplyPlan{
			id:           id,
			target:       target,
			rendered:     rendered,
			renderedHash: renderedHash,
			changed:      changed,
			item:         item,
		}
		expectedHash := m.lastAppliedHash(state, id)
		if changed && targetHash != "" && targetHash != expectedHash {
			item.Conflict = true
			item.ExpectedHash = expectedHash
			item.ActualHash = targetHash
			plan.item = item
			plan.conflict = true
			if result.DryRun {
				result.Warnings = append(result.Warnings, fmt.Sprintf("%s target changed outside agents SSOT; apply would stop unless --force is used", id))
			} else if !opts.Force {
				if firstConflict == nil {
					firstConflict = &ProtectedWriteConflictError{
						ToolID:       id,
						TargetPath:   target,
						ExpectedHash: expectedHash,
						ActualHash:   targetHash,
					}
				}
			}
		}

		plans = append(plans, plan)
		result.Items = append(result.Items, plan.item)
	}
	if firstConflict != nil {
		return result, firstConflict
	}
	var extra *AgentsManager
	var codexDir string
	if !m.profilePass && containsAgentID(ids, "codex") {
		extra, codexDir = m.codexProfilePlan()
		if extra != nil {
			preflight, err := extra.Apply(ApplyOptions{Tools: []string{"codex"}, DryRun: true, Force: opts.Force, PreviewSSOT: opts.PreviewSSOT})
			if err != nil {
				return result, err
			}
			if !opts.Force && !result.DryRun {
				for _, item := range preflight.Items {
					if item.Conflict {
						return result, &ProtectedWriteConflictError{ToolID: item.ToolID, TargetPath: item.TargetPath, ExpectedHash: item.ExpectedHash, ActualHash: item.ActualHash}
					}
				}
			}
		}
	}

	if pendingGrok && !result.DryRun {
		// Retire the recovery record after conflict checks but before
		// another Grok write can supersede it.
		if err := m.writeState(state); err != nil {
			return nil, fmt.Errorf("recover Grok ownership: %w. Restore write access to %s and retry", err, m.StatePath())
		}
		if err := m.runner().Remove(m.grokRecoveryPath()); err != nil {
			return nil, fmt.Errorf("clear recovered Grok ownership: %w. Check write access to the state directory and retry", err)
		}
	}

	if containsAgentID(ids, "qwen") {
		if err := m.ensureQwenContext(result.DryRun); err != nil {
			return result, err
		}
	}

	if opts.Force && !result.DryRun {
		for i := range plans {
			plan := plans[i]
			if !plan.conflict {
				continue
			}
			backupPath, err := m.backupTarget(plan.id, plan.target)
			if err != nil {
				return nil, err
			}
			result.Items[i].BackedUp = true
			result.Items[i].BackupPath = backupPath
			result.Warnings = append(result.Warnings, fmt.Sprintf("%s target was changed outside agents SSOT; backed up to %s", plan.id, backupPath))
		}
	}

	saveState := false
	for _, plan := range plans {
		if result.DryRun {
			continue
		}
		key := m.stateKey(plan.id)
		var staged string
		if plan.id == "grok" && plan.changed {
			staged, err = m.stageGrokRecovery(plan.renderedHash)
			if err != nil {
				return nil, fmt.Errorf("prepare Grok apply state: %w. Check space and write access in %s before applying", err, filepath.Dir(m.StatePath()))
			}
			defer os.Remove(staged)
		}
		if plan.renderedHash == "" {
			if plan.item.Remove {
				// Remove only the registered entry, never a link's destination.
				if err := m.runner().Remove(plan.target); err != nil {
					return result, fmt.Errorf("remove obsolete %s rules %s: %w. Check write access to the rules directory, then apply again", plan.id, plan.target, err)
				}
			}
			if _, tracked := state.LastApplied[key]; !tracked {
				continue
			}
			delete(state.LastApplied, key)
		} else if plan.id == "grok" && !plan.changed {
			// Matching an existing file does not grant permission to delete
			// it later. Keep only the baseline from an actual Grok write.
			continue
		} else if plan.changed {
			dir := filepath.Dir(plan.target)
			if plan.id == "codex" && codexDir != "" {
				dir = codexDir
			}
			if err := m.runner().MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("create target dir %s: %w. Check directory links and make sure the path points to a writable directory, then apply again", dir, err)
			}
			if err := m.runner().WriteFile(plan.target, []byte(plan.rendered), 0o644); err != nil {
				return nil, fmt.Errorf("write target %s: %w. Check the target's links and permissions and make sure its destination directory exists, then apply again", plan.target, err)
			}
		}
		if plan.renderedHash != "" {
			state.LastApplied[key] = plan.renderedHash
		}
		for _, alias := range m.toolAliases(plan.id) {
			delete(state.LastApplied, alias)
		}
		// Matching bytes cannot re-establish Grok ownership on retry. Commit
		// this change before a later target can fail, including on removal.
		saveState = plan.id != "grok"
		if plan.id == "grok" {
			if err := m.commitGrokState(state, staged); err != nil {
				return nil, err
			}
		}
	}
	if saveState {
		if err := m.writeState(state); err != nil {
			return nil, err
		}
	}
	if extra != nil {
		opts.Tools = []string{"codex"}
		other, err := extra.Apply(opts)
		if other != nil {
			result.Items = append(result.Items, other.Items...)
			result.Warnings = append(result.Warnings, other.Warnings...)
		}
		if err != nil {
			return result, err
		}
	}
	return result, nil
}

// Pull copies one live tool target back into the shared SSOT.
func (m *AgentsManager) Pull(opts PullOptions) (*PullResult, error) {
	if opts.FromTool == "" {
		return nil, fmt.Errorf("--from is required")
	}
	if tool, ok := m.Tool(opts.FromTool); ok && tool.ID == "grok" {
		return nil, fmt.Errorf("cannot import Grok rules because they contain only the blocks omitted from Claude. Use dot ai agents edit to update the complete shared source")
	}
	source, err := m.TargetPath(opts.FromTool)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", source, err)
	}
	data = stripManagedHeader(data)
	ssot := m.SSOTPath()
	result := &PullResult{
		FromTool:   opts.FromTool,
		SourcePath: source,
		SSOTPath:   ssot,
	}
	if old, err := os.ReadFile(ssot); err == nil {
		if normalizedHash(old) == normalizedHash(data) {
			return result, nil
		}
		if !opts.Yes && !opts.Force {
			return nil, fmt.Errorf("%s already exists; rerun with --yes to overwrite after backing it up", ssot)
		}
		backup, err := m.backupSSOT()
		if err != nil {
			return nil, err
		}
		result.BackupPath = backup
	} else if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("read SSOT: %w", err)
	}
	if err := m.runner().MkdirAll(filepath.Dir(ssot), 0o755); err != nil {
		return nil, err
	}
	if err := m.runner().WriteFile(ssot, data, 0o644); err != nil {
		return nil, err
	}
	result.Changed = true
	return result, nil
}

// Init creates the shared SSOT from a live target or the embedded template.
func (m *AgentsManager) Init(opts InitOptions) (*InitResult, error) {
	if opts.FromCurrent != "" {
		pulled, err := m.Pull(PullOptions{FromTool: opts.FromCurrent, Yes: opts.Yes, Force: opts.Force})
		if err != nil {
			return nil, err
		}
		return &InitResult{
			Path:       pulled.SSOTPath,
			Created:    pulled.Changed,
			FromTool:   pulled.FromTool,
			BackupPath: pulled.BackupPath,
		}, nil
	}
	path := m.SSOTPath()
	if _, err := os.Stat(path); err == nil && !opts.Force {
		return &InitResult{Path: path}, nil
	}
	result := &InitResult{Path: path, Created: true}
	if _, err := os.Stat(path); err == nil && opts.Force {
		backup, err := m.backupSSOT()
		if err != nil {
			return nil, err
		}
		result.BackupPath = backup
	} else if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	tmpl := dottemplate.NewEngine()
	data, err := tmpl.ReadStatic("agents/AGENTS.md.tmpl")
	if err != nil {
		return nil, err
	}
	if err := m.runner().MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if err := m.runner().WriteFile(path, data, 0o644); err != nil {
		return nil, err
	}
	return result, nil
}

// Author updates the SSOT through either a non-interactive section set or a
// simple terminal prompt.
func (m *AgentsManager) Author(opts AuthorOptions) (*AuthorResult, error) {
	if opts.FromCurrent != "" {
		if _, err := m.Pull(PullOptions{FromTool: opts.FromCurrent, Yes: opts.Yes, Force: opts.Yes}); err != nil {
			return nil, err
		}
	}
	if opts.NonInteractive {
		if strings.TrimSpace(opts.Section) == "" {
			return nil, fmt.Errorf("--section is required with --non-interactive")
		}
		return m.authorSection(opts.Section, opts.Value)
	}
	if !stdinIsTerminal() {
		return nil, fmt.Errorf("agents author requires a TTY; use `dot ai agents init` plus `dot ai agents edit`, or pass --non-interactive --section --value")
	}
	if _, err := os.Stat(m.SSOTPath()); os.IsNotExist(err) {
		if _, err := m.Init(InitOptions{}); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	return m.authorInteractive()
}

// Show returns raw or rendered SSOT text.
func (m *AgentsManager) Show(opts ShowOptions) (string, error) {
	var data string
	var err error
	if opts.RenderedTool != "" {
		data, err = m.Render(opts.RenderedTool)
	} else {
		b, readErr := os.ReadFile(m.SSOTPath())
		err = readErr
		data = string(b)
	}
	if err != nil {
		return "", err
	}
	if opts.WithLineNumbers {
		return numberLines(data), nil
	}
	return data, nil
}

// Edit opens the shared SSOT in the configured editor.
func (m *AgentsManager) Edit(ctx context.Context, editor string) error {
	if _, err := os.Stat(m.SSOTPath()); os.IsNotExist(err) {
		if _, err := m.Init(InitOptions{}); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if editor == "" {
		editor = "vi"
	}
	return runEditor(ctx, editor, m.SSOTPath())
}

// Diff returns a unified text diff between rendered desired content and the
// current live target.
func (m *AgentsManager) Diff(toolID string) (string, error) {
	rendered, err := m.Render(toolID)
	if err != nil {
		return "", err
	}
	target, err := m.TargetPath(toolID)
	if err != nil {
		return "", err
	}
	live, err := os.ReadFile(target)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if err == nil && rendered == "" && len(live) == 0 {
		return fmt.Sprintf("would remove empty file %s\n", target), nil
	}
	return unifiedTextDiff("target/"+toolID, "rendered/"+toolID, string(live), rendered), nil
}

func (m *AgentsManager) authorSection(section, value string) (*AuthorResult, error) {
	path := m.SSOTPath()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		if _, err := m.Init(InitOptions{}); err != nil {
			return nil, err
		}
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, err
	}
	next, err := setMarkdownSection(string(data), section, value)
	if err != nil {
		return nil, err
	}
	changed := normalizedHash(data) != normalizedHash([]byte(next))
	if changed {
		if err := m.runner().WriteFile(path, []byte(next), 0o644); err != nil {
			return nil, err
		}
	}
	return &AuthorResult{Path: path, Changed: changed, Sections: []string{section}}, nil
}

func (m *AgentsManager) authorInteractive() (*AuthorResult, error) {
	path := m.SSOTPath()
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	doc := string(data)
	reader := bufio.NewReader(os.Stdin)
	var changed []string
	for _, section := range defaultAgentSections {
		current := strings.TrimSpace(markdownSection(doc, section))
		ui.WriteSection(m.out(), section)
		if current == "" {
			ui.WriteReportLine(m.out(), ui.StyleHint.Render("(empty)"))
		} else {
			ui.WriteReportLine(m.out(), current)
		}
		fmt.Fprint(m.out(), "[k]eep, [r]eplace line, [e]dit in $EDITOR, [d]elete: ")
		answer, _ := reader.ReadString('\n')
		switch strings.ToLower(strings.TrimSpace(answer)) {
		case "", "k", "keep":
			continue
		case "r", "replace":
			fmt.Fprint(m.out(), "New value: ")
			value, _ := reader.ReadString('\n')
			doc, err = setMarkdownSection(doc, section, value)
			if err != nil {
				return nil, err
			}
			changed = append(changed, section)
		case "e", "edit":
			value, err := editTextInEditor(current)
			if err != nil {
				return nil, err
			}
			doc, err = setMarkdownSection(doc, section, value)
			if err != nil {
				return nil, err
			}
			changed = append(changed, section)
		case "d", "delete":
			doc = deleteMarkdownSection(doc, section)
			changed = append(changed, section)
		default:
			ui.WriteNote(m.out(), "unrecognized action; keeping section")
		}
	}
	didChange := normalizedHash(data) != normalizedHash([]byte(doc))
	if didChange {
		if err := m.runner().WriteFile(path, []byte(doc), 0o644); err != nil {
			return nil, err
		}
	}
	return &AuthorResult{Path: path, Changed: didChange, Sections: changed}, nil
}

func (m *AgentsManager) renderTool(tool AgentTool, ssotBytes []byte) (string, bool, error) {
	body := string(stripManagedHeader(ssotBytes))
	if tool.ID == "claude" || tool.ID == "grok" {
		var omitted []string
		for _, name := range claudeOmittedBlocks {
			start, end := suiteBlockMarkers(name)
			rest, block, err := splitInstructionBlock(body, name, start, end)
			if err != nil {
				return "", false, &SourceMarkerError{Path: m.SSOTPath(), Err: err}
			}
			body = rest
			if block != "" {
				omitted = append(omitted, block)
			}
		}
		if tool.ID == "grok" {
			if len(omitted) == 0 {
				return "", false, nil // The rules file should be absent.
			}
			return agentsManagedHeader + "\n\n" + strings.Join(omitted, "\n"), false, nil
		}
	}
	overlay, overlayName, err := m.readOverlay(tool)
	overlayExists := false
	if err != nil {
		if !os.IsNotExist(err) {
			return "", false, err
		}
	} else {
		overlayExists = true
		body = strings.TrimRight(body, "\n") + "\n\n" + fmt.Sprintf(agentsOverlayPattern, overlayName) + "\n" + string(overlay)
	}
	return agentsManagedHeader + "\n\n" + strings.TrimLeft(body, "\n"), overlayExists, nil
}

func (m *AgentsManager) applyToolIDs(ids []string) ([]string, error) {
	if m.SelectionError != nil {
		return nil, fmt.Errorf("read tooling selection: %w. Check the selected configuration file and its modules.ai.tooling.agents list before applying", m.SelectionError)
	}
	tools, err := m.resolveToolIDs(ids)
	if err != nil || len(ids) != 0 || m.SelectedTools != nil || !containsAgentID(tools, "grok") {
		return tools, err
	}
	// Keep the full registry in Status and sharedAgentTargets. Only
	// narrow the implicit write set, never an explicit --tool grok.
	target, err := m.TargetPath("grok")
	if err != nil {
		return nil, err
	}
	if !agentTargetPresent("grok", target) {
		tools = slices.DeleteFunc(tools, func(id string) bool { return id == "grok" })
	}
	return tools, nil
}

func (m *AgentsManager) resolveToolIDs(ids []string) ([]string, error) {
	if len(ids) == 0 && m.SelectedTools != nil {
		return m.DefaultApplyTools(), nil
	}
	if len(ids) == 0 {
		seen := map[string]bool{}
		for _, tool := range m.registry() {
			if seen[tool.ID] {
				continue
			}
			ids = append(ids, tool.ID)
			seen[tool.ID] = true
		}
		return ids, nil
	}
	seen := make(map[string]bool, len(ids))
	var out []string
	for _, id := range ids {
		id = strings.ToLower(strings.TrimSpace(id))
		if id == "" {
			continue
		}
		if m.SelectedTools != nil && !m.toolSelected(id) {
			return nil, fmt.Errorf("agent %q is not selected; run dot ai setup --agents to change the selection", id)
		}
		tool, ok := m.Tool(id)
		if !ok {
			return nil, fmt.Errorf("unknown agents tool %q. Run dot ai agents list and choose a listed ID for --tool", id)
		}
		if seen[tool.ID] {
			continue
		}
		seen[tool.ID] = true
		out = append(out, tool.ID)
	}
	return out, nil
}

func (m *AgentsManager) readOverlay(tool AgentTool) ([]byte, string, error) {
	for _, candidate := range m.overlayCandidates(tool) {
		overlayPath := filepath.Join(m.ssotDir(), "overlays", candidate.file)
		overlay, err := os.ReadFile(overlayPath)
		if err == nil {
			return overlay, candidate.id, nil
		}
		if !os.IsNotExist(err) {
			return nil, "", fmt.Errorf("read overlay %s: %w", overlayPath, err)
		}
	}
	return nil, "", os.ErrNotExist
}

func (m *AgentsManager) overlayCandidates(tool AgentTool) []struct {
	id   string
	file string
} {
	out := []struct {
		id   string
		file string
	}{{id: tool.ID, file: tool.OverlayFile}}
	for _, alias := range tool.Aliases {
		out = append(out, struct {
			id   string
			file string
		}{id: alias, file: alias + ".md"})
	}
	return out
}

func (m *AgentsManager) lastAppliedHash(st *agentsState, toolID string) string {
	if st == nil {
		return ""
	}
	if hash := st.LastApplied[m.stateKey(toolID)]; hash != "" {
		return hash
	}
	for _, alias := range m.toolAliases(toolID) {
		if hash := st.LastApplied[alias]; hash != "" {
			return hash
		}
	}
	return ""
}

func (m *AgentsManager) toolAliases(toolID string) []string {
	tool, ok := m.Tool(toolID)
	if !ok {
		return nil
	}
	return append([]string(nil), tool.Aliases...)
}

func (m *AgentsManager) readState() (*agentsState, error) {
	st := &agentsState{LastApplied: map[string]string{}}
	data, err := os.ReadFile(m.StatePath())
	if err != nil {
		if os.IsNotExist(err) {
			return st, nil
		}
		return nil, err
	}
	if err := json.Unmarshal(data, st); err != nil {
		return nil, err
	}
	if st.LastApplied == nil {
		st.LastApplied = map[string]string{}
	}
	return st, nil
}

func (m *AgentsManager) grokRecoveryPath() string {
	return m.StatePath() + ".grok-pending"
}

// Reserve space before changing the rules. Only the fixed recovery path is
// read on retry, so a failed target write cannot grant ownership.
func (m *AgentsManager) stageGrokRecovery(hash string) (string, error) {
	dir := filepath.Dir(m.StatePath())
	if err := m.runner().MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".grok-*")
	if err != nil {
		return "", err
	}
	if hash == "" {
		hash = "removed"
	}
	_, err = tmp.WriteString(hash)
	if err = errors.Join(err, tmp.Close()); err != nil {
		_ = os.Remove(tmp.Name())
		return "", err
	}
	return tmp.Name(), nil
}

// Publish the staged hash only when the rules changed but state.json could
// not be replaced. A later target's failure cannot discard either record.
func (m *AgentsManager) commitGrokState(st *agentsState, staged string) error {
	err := m.writeState(st)
	if err == nil {
		return nil
	}
	if staged == "" {
		return fmt.Errorf("clear obsolete Grok ownership: %w. Restore write access to %s and retry", err, m.StatePath())
	}
	if saveErr := os.Rename(staged, m.grokRecoveryPath()); saveErr != nil {
		return fmt.Errorf("save Grok ownership and recovery record: %w. Repair the state directory and review dot ai agents diff --tool grok before retrying", errors.Join(err, saveErr))
	}
	return fmt.Errorf("save Grok ownership: %w. Restore write access to the regular state file %s and apply again to recover the saved result", err, m.StatePath())
}

func (m *AgentsManager) loadGrokRecovery(st *agentsState) (bool, error) {
	pending := m.grokRecoveryPath()
	data, err := os.ReadFile(pending)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read Grok recovery record: %w. Check access to %s and retry", err, pending)
	}
	if string(data) == "removed" {
		delete(st.LastApplied, "grok")
	} else {
		if _, err := hex.DecodeString(string(data)); err != nil || len(data) != sha256.Size*2 {
			return false, fmt.Errorf("invalid Grok ownership record %s. Review the rules and move the damaged record aside before retrying", pending)
		}
		st.LastApplied["grok"] = string(data)
	}
	return true, nil
}

func (m *AgentsManager) writeState(st *agentsState) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	path := m.StatePath()
	if err := m.runner().MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return m.runner().WriteFileAtomic(path, data, 0o644)
}

func (m *AgentsManager) backupTarget(toolID, path string) (string, error) {
	dst := m.backupTargetPath(toolID + "-" + normalizedHash([]byte(path))[:12])
	// WriteFile follows a target link. Save the bytes it will replace.
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("cannot back up %s target %s: %w. Check the target's links and permissions, then apply again", toolID, path, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("cannot back up %s target %s: expected a regular file. Replace the link or other entry at this path with a separate regular file, then apply again", toolID, path)
	}
	if _, err := copyFile(m.runner(), path, dst, info.Mode()); err != nil {
		return "", fmt.Errorf("cannot back up %s target %s to %s: %w. Make sure the source is readable and the backup parent is a writable directory with enough free space, then apply again", toolID, path, dst, err)
	}
	return dst, nil
}

func (m *AgentsManager) backupTargetPath(toolID string) string {
	ts := time.Now().UTC().Format("20060102T150405Z")
	return filepath.Join(m.homeDir(), ".local", "share", "dotfiles", "backup", "agents", ts, toolID)
}

func (m *AgentsManager) backupSSOT() (string, error) {
	path := m.SSOTPath()
	ts := time.Now().UTC().Format("20060102T150405Z")
	dst := filepath.Join(m.homeDir(), ".local", "share", "dotfiles", "backup", "agents-ssot", ts, AgentsSSOTName)
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	eng := &Engine{Runner: m.runner(), HomeDir: m.homeDir()}
	_, _, err = eng.copyTree(path, dst, info, filepath.Join("agents-ssot", AgentsSSOTName))
	if err != nil {
		return "", err
	}
	return dst, nil
}

func (m *AgentsManager) registry() []AgentTool {
	if len(m.Tools) > 0 {
		return m.Tools
	}
	return RegisteredAgentTools()
}

func (m *AgentsManager) runner() *dotexec.Runner {
	if m.Runner != nil {
		return m.Runner
	}
	return dotexec.NewRunner(false, slog.Default())
}

func (m *AgentsManager) homeDir() string {
	if m.HomeDir != "" {
		return m.HomeDir
	}
	home, _ := os.UserHomeDir()
	return home
}

func (m *AgentsManager) ssotDir() string {
	if m.SSOTDir != "" {
		return m.SSOTDir
	}
	return filepath.Join(m.homeDir(), AgentsSSOTRelPath)
}

func (m *AgentsManager) expandHome(path string) string {
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(m.homeDir(), path[2:])
	}
	if path == "~" {
		return m.homeDir()
	}
	return path
}

func agentTargetHash(id string, data []byte) string {
	// Grok rules can be removed. Even a header-only edit must protect them.
	if id == "grok" {
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:])
	}
	return normalizedHash(data)
}

func normalizedHash(data []byte) string {
	sum := sha256.Sum256(stripManagedHeader(data))
	return hex.EncodeToString(sum[:])
}

func shortHashForMessage(hash string) string {
	if hash == "" {
		return "<none>"
	}
	if len(hash) <= 12 {
		return hash
	}
	return hash[:12]
}

// IsManagedAgentsFile reports whether the file at path starts with the managed
// agents header, i.e. it was rendered by dot and is safe to remove or replace.
// Missing or unreadable files report false.
func IsManagedAgentsFile(path string) bool {
	// The header is the first line; a small prefix read is plenty.
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, len(agentsManagedHeader))
	n, _ := io.ReadFull(f, buf)
	return strings.HasPrefix(string(buf[:n]), agentsManagedHeader)
}

func stripManagedHeader(data []byte) []byte {
	s := string(data)
	if strings.HasPrefix(s, agentsManagedHeader) {
		s = strings.TrimPrefix(s, agentsManagedHeader)
		s = strings.TrimLeft(s, "\r\n")
	}
	return []byte(s)
}

func setMarkdownSection(doc, section, value string) (string, error) {
	section = strings.TrimSpace(section)
	value = strings.TrimRight(value, "\r\n")
	lines := splitMarkdownLines(strings.TrimRight(doc, "\r\n"))
	start, end, err := editableMarkdownSection(lines, section)
	if err != nil {
		return doc, err
	}
	replacement := []string{"## " + section}
	if value != "" {
		replacement = append(replacement, strings.Split(value, "\n")...)
	}
	if start >= 0 {
		next := append([]string{}, lines[:start]...)
		next = append(next, replacement...)
		next = append(next, lines[end:]...)
		return strings.TrimRight(strings.Join(next, "\n"), "\n") + "\n", nil
	}
	if len(lines) == 1 && lines[0] == "" {
		return strings.Join(replacement, "\n") + "\n", nil
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n") + "\n\n" + strings.Join(replacement, "\n") + "\n", nil
}

func deleteMarkdownSection(doc, section string) string {
	lines := splitMarkdownLines(strings.TrimRight(doc, "\r\n"))
	start, end := findMarkdownSection(lines, section)
	if start < 0 {
		return strings.TrimRight(strings.Join(lines, "\n"), "\n") + "\n"
	}
	next := append([]string{}, lines[:start]...)
	next = append(next, lines[end:]...)
	return strings.TrimRight(strings.Join(next, "\n"), "\n") + "\n"
}

func markdownSection(doc, section string) string {
	lines := splitMarkdownLines(strings.TrimRight(doc, "\r\n"))
	start, end := findMarkdownSection(lines, section)
	if start < 0 || start+1 >= end {
		return ""
	}
	return strings.Join(lines[start+1:end], "\n")
}

func findMarkdownSection(lines []string, section string) (int, int) {
	// For reads and deletes a managed heading is not a user section.
	start, end, _ := editableMarkdownSection(lines, section)
	return start, end
}

func editableMarkdownSection(lines []string, section string) (int, int, error) {
	needle := strings.ToLower(strings.TrimSpace(section))
	start := -1
	open := openInstructionBlocks{}
	managed := false
	for i, line := range lines {
		open.scan(line)
		heading, ok := h2HeadingName(line)
		if !ok || strings.ToLower(heading) != needle {
			continue
		}
		if len(open) != 0 {
			managed = true
			continue
		}
		start = i
		break
	}
	if start < 0 {
		if managed {
			return -1, -1, fmt.Errorf("section %q belongs to a managed block; choose a different --section for your instructions", section)
		}
		return -1, -1, nil
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		if _, ok := h2HeadingName(lines[i]); ok {
			end = i
			break
		}
		// A managed block after the section is not part of it: keep its
		// start marker and the blank lines before it.
		if dotBlockMarker.MatchString(lines[i]) {
			end = i
			for end > start+1 && strings.TrimSpace(lines[end-1]) == "" {
				end--
			}
			break
		}
	}
	return start, end, nil
}

func h2HeadingName(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "## ") || strings.HasPrefix(trimmed, "### ") {
		return "", false
	}
	return strings.TrimSpace(strings.TrimPrefix(trimmed, "## ")), true
}

func splitMarkdownLines(s string) []string {
	if s == "" {
		return []string{""}
	}
	return strings.Split(s, "\n")
}

func numberLines(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	var b strings.Builder
	for i, line := range lines {
		fmt.Fprintf(&b, "%6d\t%s\n", i+1, line)
	}
	return b.String()
}

func stdinIsTerminal() bool {
	info, err := os.Stdin.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func editTextInEditor(initial string) (string, error) {
	editor := os.Getenv("EDITOR")
	if editor == "" {
		return "", fmt.Errorf("$EDITOR is not set")
	}
	tmp, err := os.CreateTemp("", "dotfiles-agents-section-*.md")
	if err != nil {
		return "", err
	}
	path := tmp.Name()
	defer os.Remove(path)
	if _, err := tmp.WriteString(initial); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := runEditor(context.Background(), editor, path); err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(data), "\r\n"), nil
}

func runEditor(ctx context.Context, editor, path string) error {
	name, args, err := resolveEditorInvocation(editor)
	if err != nil {
		return err
	}
	args = append(args, path)
	// The editor is intentionally user-controlled via $EDITOR, but it is
	// resolved to an executable path and run without shell expansion.
	// #nosec G204
	cmd := osexec.CommandContext(ctx, name, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func resolveEditorInvocation(editor string) (string, []string, error) {
	parts := strings.Fields(editor)
	if len(parts) == 0 {
		return "", nil, fmt.Errorf("$EDITOR is not set")
	}
	for _, part := range parts {
		if strings.ContainsAny(part, "\x00\r\n") {
			return "", nil, fmt.Errorf("editor command contains an invalid control character")
		}
	}
	name := parts[0]
	if strings.ContainsRune(name, os.PathSeparator) {
		if !filepath.IsAbs(name) {
			return "", nil, fmt.Errorf("editor path %q must be absolute", name)
		}
		return filepath.Clean(name), parts[1:], nil
	}
	resolved, err := osexec.LookPath(name)
	if err != nil {
		return "", nil, fmt.Errorf("editor %q not found in PATH", name)
	}
	return resolved, parts[1:], nil
}

func unifiedTextDiff(from, to, a, b string) string {
	if a == b {
		return ""
	}
	aLines := diffSplitLines(a)
	bLines := diffSplitLines(b)
	ops := diffOps(aLines, bLines)
	var out strings.Builder
	fmt.Fprintf(&out, "--- %s\n+++ %s\n@@\n", from, to)
	for _, op := range ops {
		switch op.kind {
		case ' ':
			fmt.Fprintf(&out, " %s\n", op.text)
		case '-':
			fmt.Fprintf(&out, "-%s\n", op.text)
		case '+':
			fmt.Fprintf(&out, "+%s\n", op.text)
		}
	}
	return out.String()
}

type diffOp struct {
	kind byte
	text string
}

func diffOps(a, b []string) []diffOp {
	n, m := len(a), len(b)
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else if lcs[i+1][j] >= lcs[i][j+1] {
				lcs[i][j] = lcs[i+1][j]
			} else {
				lcs[i][j] = lcs[i][j+1]
			}
		}
	}
	var ops []diffOp
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			ops = append(ops, diffOp{kind: ' ', text: a[i]})
			i++
			j++
		case lcs[i+1][j] >= lcs[i][j+1]:
			ops = append(ops, diffOp{kind: '-', text: a[i]})
			i++
		default:
			ops = append(ops, diffOp{kind: '+', text: b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, diffOp{kind: '-', text: a[i]})
	}
	for ; j < m; j++ {
		ops = append(ops, diffOp{kind: '+', text: b[j]})
	}
	return ops
}

func diffSplitLines(s string) []string {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

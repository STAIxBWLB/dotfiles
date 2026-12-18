package aisettings

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/exec"
)

func testAgentsManager(t *testing.T) (*AgentsManager, string) {
	t.Helper()
	home := t.TempDir()
	return NewAgentsManager(exec.NewRunner(false, slog.Default()), home), home
}

const literalNonASCIIInstruction = "Emit non-ASCII text as the literal characters themselves, in every tool-call parameter,\n" +
	"file write, and shell command. Never hand-encode a codepoint (`\\uXXXX`, `\\xNN`, octal,\n" +
	"HTML entity, percent-encoding), and never repair a non-ASCII typo by codepoint\n" +
	"arithmetic; edit the literal characters instead."

func TestAgentsInitDefaultIncludesLiteralNonASCIIInstruction(t *testing.T) {
	mgr, _ := testAgentsManager(t)
	foundAuthoringSection := false
	for _, section := range defaultAgentSections {
		if section == "Text Encoding" {
			foundAuthoringSection = true
			break
		}
	}
	if !foundAuthoringSection {
		t.Fatal("Text Encoding missing from interactive authoring sections")
	}

	if _, err := mgr.Init(InitOptions{}); err != nil {
		t.Fatalf("Init: %v", err)
	}

	ssot, err := os.ReadFile(mgr.SSOTPath())
	if err != nil {
		t.Fatalf("read initialized SSOT: %v", err)
	}
	textEncoding := sectionBody(t, string(ssot), "Text Encoding", "Operating Principles")
	if textEncoding != literalNonASCIIInstruction {
		t.Fatalf("Text Encoding body = %q, want exact instruction %q", textEncoding, literalNonASCIIInstruction)
	}
	if strings.Contains(textEncoding, "Exception:") || strings.Contains(textEncoding, "Why:") || strings.Contains(textEncoding, "Keep in sync") {
		t.Fatalf("Text Encoding contains removed qualification: %q", textEncoding)
	}

	for _, toolID := range []string{"claude", "codex"} {
		rendered, err := mgr.Render(toolID)
		if err != nil {
			t.Fatalf("Render(%s): %v", toolID, err)
		}
		got := sectionBody(t, rendered, "Text Encoding", "Operating Principles")
		if got != literalNonASCIIInstruction {
			t.Fatalf("%s rendered Text Encoding = %q, want exact instruction %q", toolID, got, literalNonASCIIInstruction)
		}
	}
}

func sectionBody(t *testing.T, text, heading, nextHeading string) string {
	t.Helper()
	start := "## " + heading + "\n\n"
	end := "\n\n## " + nextHeading
	startIndex := strings.Index(text, start)
	if startIndex < 0 {
		t.Fatalf("missing %q heading", heading)
	}
	afterStart := text[startIndex+len(start):]
	body, _, found := strings.Cut(afterStart, end)
	if !found {
		t.Fatalf("missing next %q heading", nextHeading)
	}
	return body
}

func TestAgentsApplyCopiesSSOTToTargets(t *testing.T) {
	mgr, home := testAgentsManager(t)
	if err := os.Mkdir(filepath.Join(home, ".grok"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, mgr.SSOTPath(), []byte("shared instructions\n"))

	res, err := mgr.Apply(ApplyOptions{})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(res.Items) != len(RegisteredAgentTools()) {
		t.Fatalf("applied items = %d, want %d", len(res.Items), len(RegisteredAgentTools()))
	}
	for _, tool := range RegisteredAgentTools() {
		target, err := mgr.TargetPath(tool.ID)
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(target)
		if tool.ID == "grok" {
			if !os.IsNotExist(err) {
				t.Fatalf("Grok should receive no file for ordinary instructions: %q, %v", got, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("read %s: %v", target, err)
		}
		if !strings.HasPrefix(string(got), agentsManagedHeader+"\n\n") {
			t.Fatalf("%s target missing managed header: %q", tool.ID, got)
		}
		if !strings.Contains(string(got), "shared instructions\n") {
			t.Fatalf("%s target = %q", tool.ID, got)
		}
	}
}

func TestAgentsApplyAppliesOverlay(t *testing.T) {
	mgr, _ := testAgentsManager(t)
	mustWrite(t, mgr.SSOTPath(), []byte("shared\n"))
	mustWrite(t, filepath.Join(mgr.SSOTDirPath(), "overlays", "claude.md"), []byte("claude only\n"))

	if _, err := mgr.Apply(ApplyOptions{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	claudeTarget, _ := mgr.TargetPath("claude")
	claude, err := os.ReadFile(claudeTarget)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(claude), "<!-- overlay:claude -->\nclaude only\n") {
		t.Fatalf("claude overlay missing: %q", claude)
	}
	codexTarget, _ := mgr.TargetPath("codex")
	codex, err := os.ReadFile(codexTarget)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(codex), "claude only") {
		t.Fatalf("codex unexpectedly received claude overlay: %q", codex)
	}
}

func TestAgentsApplyBlocksHandEditedTargetByDefault(t *testing.T) {
	mgr, home := testAgentsManager(t)
	mustWrite(t, mgr.SSOTPath(), []byte("ssot\n"))
	target, _ := mgr.TargetPath("codex")
	mustWrite(t, target, []byte("hand edit\n"))

	res, err := mgr.Apply(ApplyOptions{Tools: []string{"codex"}})
	if err == nil {
		t.Fatal("apply should fail on protected write conflict")
	}
	var conflict *ProtectedWriteConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("err = %T %v, want ProtectedWriteConflictError", err, err)
	}
	if conflict.ToolID != "codex" {
		t.Fatalf("conflict tool = %q, want codex", conflict.ToolID)
	}
	if len(res.Items) != 1 || !res.Items[0].Conflict {
		t.Fatalf("result should include conflict item, got %+v", res)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hand edit\n" {
		t.Fatalf("target was overwritten despite conflict: %q", got)
	}
	if _, err := os.Stat(filepath.Join(home, ".local", "share", "dotfiles", "backup", "agents")); !os.IsNotExist(err) {
		t.Fatalf("conflict should not create agents backup dir, stat err=%v", err)
	}
}

func TestAgentsApplyForceBacksUpHandEditedTarget(t *testing.T) {
	mgr, home := testAgentsManager(t)
	mustWrite(t, mgr.SSOTPath(), []byte("ssot\n"))
	target, _ := mgr.TargetPath("codex")
	mustWrite(t, target, []byte("hand edit\n"))

	res, err := mgr.Apply(ApplyOptions{Tools: []string{"codex"}, Force: true})
	if err != nil {
		t.Fatalf("apply force: %v", err)
	}
	if len(res.Warnings) != 1 {
		t.Fatalf("warnings = %d, want 1", len(res.Warnings))
	}
	if !res.Items[0].BackedUp {
		t.Fatal("expected hand-edited target to be backed up")
	}
	backup, err := os.ReadFile(res.Items[0].BackupPath)
	if err != nil {
		t.Fatalf("read backup: %v", err)
	}
	if string(backup) != "hand edit\n" {
		t.Fatalf("backup = %q", backup)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(got), agentsManagedHeader+"\n\n") || !strings.Contains(string(got), "ssot\n") {
		t.Fatalf("target = %q", got)
	}
	if !strings.HasPrefix(res.Items[0].BackupPath, filepath.Join(home, ".local", "share", "dotfiles", "backup", "agents")) {
		t.Fatalf("backup path outside agents backup root: %s", res.Items[0].BackupPath)
	}
}

func TestAgentsApplyConflictPreflightPreventsPartialWrites(t *testing.T) {
	mgr, _ := testAgentsManager(t)
	mustWrite(t, mgr.SSOTPath(), []byte("first\n"))
	if _, err := mgr.Apply(ApplyOptions{Tools: []string{"claude", "codex"}}); err != nil {
		t.Fatalf("initial apply: %v", err)
	}
	claudeTarget, _ := mgr.TargetPath("claude")
	codexTarget, _ := mgr.TargetPath("codex")
	initialClaude, err := os.ReadFile(claudeTarget)
	if err != nil {
		t.Fatal(err)
	}

	mustWrite(t, mgr.SSOTPath(), []byte("second\n"))
	mustWrite(t, codexTarget, []byte("hand edit\n"))

	res, err := mgr.Apply(ApplyOptions{Tools: []string{"claude", "codex"}})
	if err == nil {
		t.Fatal("apply should fail on protected write conflict")
	}
	var conflict *ProtectedWriteConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("err = %T %v, want ProtectedWriteConflictError", err, err)
	}
	if conflict.ToolID != "codex" {
		t.Fatalf("conflict tool = %q, want codex", conflict.ToolID)
	}
	if len(res.Items) != 2 {
		t.Fatalf("items = %d, want 2 planned items", len(res.Items))
	}
	if !res.Items[0].Changed || res.Items[0].Conflict {
		t.Fatalf("claude item = %+v, want changed non-conflict", res.Items[0])
	}
	if !res.Items[1].Conflict {
		t.Fatalf("codex item = %+v, want conflict", res.Items[1])
	}
	gotClaude, err := os.ReadFile(claudeTarget)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotClaude) != string(initialClaude) {
		t.Fatalf("pre-conflict target was partially written:\n%s", gotClaude)
	}
	state, err := mgr.readState()
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := mgr.Render("claude")
	if err != nil {
		t.Fatal(err)
	}
	if state.LastApplied["claude"] == normalizedHash([]byte(rendered)) {
		t.Fatal("last-applied state advanced despite conflict")
	}
}

func TestAgentsApplyDryRunDoesNotWriteAndSetsFlags(t *testing.T) {
	mgr, _ := testAgentsManager(t)
	mustWrite(t, mgr.SSOTPath(), []byte("shared instructions\n"))

	targetPath, err := mgr.TargetPath("codex")
	if err != nil {
		t.Fatalf("TargetPath: %v", err)
	}
	if _, err := os.Stat(targetPath); err == nil {
		t.Fatalf("target %s unexpectedly exists before dry-run apply", targetPath)
	}

	res, err := mgr.Apply(ApplyOptions{
		DryRun: true,
		Tools:  []string{"codex"},
	})
	if err != nil {
		t.Fatalf("Apply dry-run: %v", err)
	}
	if !res.DryRun {
		t.Fatalf("res.DryRun = %v, want true", res.DryRun)
	}
	if len(res.Items) != 1 {
		t.Fatalf("len(res.Items) = %d, want 1", len(res.Items))
	}
	item := res.Items[0]
	if !item.Changed {
		t.Fatalf("item.Changed = %v, want true for pending write in dry-run", item.Changed)
	}
	if item.BackedUp {
		t.Fatalf("item.BackedUp = %v, want false in dry-run", item.BackedUp)
	}
	if _, err := os.Stat(targetPath); err == nil {
		t.Fatalf("target %s exists after dry-run apply, expected no write", targetPath)
	}
}

func TestAgentsApplyDryRunRunnerSetsDryRunAndDoesNotWrite(t *testing.T) {
	home := t.TempDir()
	mgr := NewAgentsManager(exec.NewRunner(true, slog.Default()), home)
	mustWrite(t, mgr.SSOTPath(), []byte("shared instructions\n"))

	targetPath, err := mgr.TargetPath("codex")
	if err != nil {
		t.Fatalf("TargetPath: %v", err)
	}
	if _, err := os.Stat(targetPath); err == nil {
		t.Fatalf("target %s unexpectedly exists before dry-run apply with dry-run runner", targetPath)
	}

	res, err := mgr.Apply(ApplyOptions{Tools: []string{"codex"}})
	if err != nil {
		t.Fatalf("Apply dry-run with dry-run runner: %v", err)
	}
	if !res.DryRun {
		t.Fatalf("res.DryRun = %v, want true", res.DryRun)
	}
	if len(res.Items) != 1 {
		t.Fatalf("len(res.Items) = %d, want 1", len(res.Items))
	}
	item := res.Items[0]
	if !item.Changed {
		t.Fatalf("item.Changed = %v, want true for pending write in dry-run", item.Changed)
	}
	if item.BackedUp {
		t.Fatalf("item.BackedUp = %v, want false in dry-run", item.BackedUp)
	}
	if _, err := os.Stat(targetPath); err == nil {
		t.Fatalf("target %s exists after dry-run apply with dry-run runner, expected no write", targetPath)
	}
}

func TestAgentsApplyDryRunDoesNotCreateBackup(t *testing.T) {
	mgr, home := testAgentsManager(t)
	mustWrite(t, mgr.SSOTPath(), []byte("ssot\n"))
	targetPath, err := mgr.TargetPath("codex")
	if err != nil {
		t.Fatalf("TargetPath: %v", err)
	}
	mustWrite(t, targetPath, []byte("hand edit\n"))

	res, err := mgr.Apply(ApplyOptions{DryRun: true, Tools: []string{"codex"}})
	if err != nil {
		t.Fatalf("Apply dry-run: %v", err)
	}
	if !res.DryRun {
		t.Fatalf("res.DryRun = %v, want true", res.DryRun)
	}
	if len(res.Items) != 1 {
		t.Fatalf("len(res.Items) = %d, want 1", len(res.Items))
	}
	if !res.Items[0].Changed {
		t.Fatal("expected dry-run to report pending change")
	}
	if res.Items[0].BackedUp {
		t.Fatal("dry-run must not mark the target as backed up")
	}
	if _, err := os.Stat(filepath.Join(home, ".local", "share", "dotfiles", "backup", "agents")); !os.IsNotExist(err) {
		t.Fatalf("dry-run should not create agents backup dir, stat err=%v", err)
	}
	got, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hand edit\n" {
		t.Fatalf("dry-run modified target = %q", got)
	}
}

func TestAgentsPullSeedsSSOT(t *testing.T) {
	mgr, _ := testAgentsManager(t)
	target, _ := mgr.TargetPath("claude")
	mustWrite(t, target, []byte("# Identity\nTest User\n"))

	res, err := mgr.Pull(PullOptions{FromTool: "claude"})
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if !res.Changed {
		t.Fatal("expected pull to write SSOT")
	}
	got, err := os.ReadFile(mgr.SSOTPath())
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "# Identity\nTest User\n" {
		t.Fatalf("SSOT = %q", got)
	}
}

func TestAgentsAuthorNonInteractiveSection(t *testing.T) {
	mgr, _ := testAgentsManager(t)
	mustWrite(t, mgr.SSOTPath(), []byte("preface\n\n## Identity\nKeep me\n\n## How I Work\nold\n\n## Custom\nTail\n"))

	res, err := mgr.Author(AuthorOptions{
		NonInteractive: true,
		Section:        "How I Work",
		Value:          "- terse",
	})
	if err != nil {
		t.Fatalf("author: %v", err)
	}
	if !res.Changed {
		t.Fatal("expected author to change the section")
	}
	gotBytes, err := os.ReadFile(mgr.SSOTPath())
	if err != nil {
		t.Fatal(err)
	}
	got := string(gotBytes)
	if !strings.Contains(got, "## Identity\nKeep me") {
		t.Fatalf("identity section was not preserved: %q", got)
	}
	if !strings.Contains(got, "## How I Work\n- terse") {
		t.Fatalf("section was not updated: %q", got)
	}
	if !strings.Contains(got, "## Custom\nTail") {
		t.Fatalf("custom tail was not preserved: %q", got)
	}
}

func TestAgentsAuthorProtectsManagedHeadings(t *testing.T) {
	mgr, _ := testAgentsManager(t)
	const block = "<!-- dotfiles:asuite:alean:start -->\n## agent-lean rules\nrules\n## Custom\nmanaged\n<!-- dotfiles:asuite:alean:end -->\n"
	const doc = "## style\nfirst\n\n" + block
	mustWriteFile(t, mgr.SSOTPath(), doc)
	edit := func(section string) error {
		_, err := mgr.Author(AuthorOptions{NonInteractive: true, Section: section, Value: "second"})
		return err
	}
	for _, section := range []string{"agent-lean rules", "CUSTOM"} {
		if err := edit(section); err == nil || !strings.Contains(err.Error(), "managed") {
			t.Fatalf("editing %q: expected a managed section error, got %v", section, err)
		}
		if got, err := os.ReadFile(mgr.SSOTPath()); err != nil || string(got) != doc {
			t.Fatalf("refused edit changed the source: %q, %v", got, err)
		}
	}
	if got := deleteMarkdownSection(doc, "Custom"); got != doc {
		t.Fatalf("delete changed a managed section: %q", got)
	}
	// A user heading with the same name after the block is still editable.
	mustWriteFile(t, mgr.SSOTPath(), doc+"\n## Custom\nold\n")
	if err := edit("Custom"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(mgr.SSOTPath()); err != nil || string(got) != doc+"\n## Custom\nsecond\n" {
		t.Fatalf("wrong section changed: %q, %v", got, err)
	}
}

func TestDeleteMarkdownSectionRemovesHeadingAndBody(t *testing.T) {
	doc := "preface\n\n## Identity\nKeep me\n\n## How I Work\nold\n\n## Custom\nTail\n"
	got := deleteMarkdownSection(doc, "How I Work")
	if strings.Contains(got, "## How I Work") || strings.Contains(got, "old") {
		t.Fatalf("section was not removed: %q", got)
	}
	if !strings.Contains(got, "## Identity\nKeep me") {
		t.Fatalf("identity section was not preserved: %q", got)
	}
	if !strings.Contains(got, "## Custom\nTail") {
		t.Fatalf("custom section was not preserved: %q", got)
	}
}

func TestAgentsRenderIncludesOverlayMarker(t *testing.T) {
	mgr, _ := testAgentsManager(t)
	mustWrite(t, mgr.SSOTPath(), []byte("shared\n"))
	mustWrite(t, filepath.Join(mgr.SSOTDirPath(), "overlays", "claude.md"), []byte("claude only\n"))

	rendered, err := mgr.Render("claude")
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(rendered, "<!-- overlay:claude -->") {
		t.Fatalf("overlay marker missing: %q", rendered)
	}
}

func TestAgentsRenderClaudeOmitsAlean(t *testing.T) {
	mgr, _ := testAgentsManager(t)
	const shared = "# shared\r\n\r\n"
	const block = "<!-- dotfiles:asuite:alean:start -->\r\n## agent-lean rules\r\n<!-- dotfiles:asuite:alean:end -->\r\n\r\n"
	const rest = "<!-- dotfiles:asuite:other:start -->\r\nkeep\r\n<!-- dotfiles:asuite:other:end -->\r\n"
	mustWriteFile(t, mgr.SSOTPath(), shared+block+rest)
	mustWriteFile(t, filepath.Join(mgr.SSOTDirPath(), "overlays", "claude.md"), "claude only\n")
	mustWriteFile(t, filepath.Join(mgr.SSOTDirPath(), "overlays", "grok.md"), "ignored\n")
	for _, tool := range RegisteredAgentTools() {
		want := agentsManagedHeader + "\n\n" + shared + block + rest
		switch tool.ID {
		case "claude":
			want = agentsManagedHeader + "\n\n" + shared + rest + "\n<!-- overlay:claude -->\nclaude only\n"
		case "grok":
			want = agentsManagedHeader + "\n\n" + strings.TrimSuffix(block, "\r\n")
		}
		got, err := mgr.Render(tool.ID)
		if err != nil || got != want {
			t.Errorf("Render(%s) = %q, %v, want %q", tool.ID, got, err, want)
		}
	}

	// Ambiguous markers must not swallow another block or leak the rules.
	for _, broken := range []string{
		block + block,
		strings.Replace(block, "## agent-lean rules", rest, 1),
		strings.Replace(rest, "keep", block, 1),
	} {
		mustWriteFile(t, mgr.SSOTPath(), shared+broken)
		for _, id := range []string{"claude", "grok"} {
			if _, err := mgr.Render(id); err == nil || !strings.Contains(err.Error(), "alean") ||
				!strings.Contains(err.Error(), mgr.SSOTPath()) {
				t.Fatalf("%s: expected a marker error naming the source, got %v", id, err)
			}
		}
	}
}

func TestAgentsRejectAleanInsideAnotherBlock(t *testing.T) {
	mgr, _ := testAgentsManager(t)
	const doc = "<!-- dotfiles:amem:start -->\nkeep\n" +
		"<!-- dotfiles:asuite:alean:start -->\n## agent-lean rules\n<!-- dotfiles:asuite:alean:end -->\n" +
		"<!-- dotfiles:amem:end -->\n"
	mustWriteFile(t, mgr.SSOTPath(), doc)
	blocks := []SuiteInstructionBlock{{Tool: claudeRulesPlugin, Text: "new rules"}}
	if result, err := mgr.ApplySuiteBlocks(blocks, false); err != nil || result.Changed || !strings.Contains(result.Warning, "nested") {
		t.Fatalf("refresh should warn without changing the source: %+v, %v", result, err)
	}
	if got, err := os.ReadFile(mgr.SSOTPath()); err != nil || string(got) != doc {
		t.Fatalf("nested source changed: %q, %v", got, err)
	}
	statuses, err := mgr.Status()
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range statuses {
		if (st.Drift == "source-invalid") != (st.Tool.ID == "claude" || st.Tool.ID == "grok") {
			t.Errorf("%s drift = %q", st.Tool.ID, st.Drift)
		}
	}
	if _, err := mgr.Apply(ApplyOptions{Tools: []string{"claude"}}); err == nil {
		t.Fatal("Claude-only apply accepted nested markers")
	}
	target, _ := mgr.TargetPath("claude")
	if snapshotFile(t, target).exists {
		t.Fatal("wrote a partial Claude render")
	}
	// Appending a missing block must not create the same nesting.
	mustWriteFile(t, mgr.SSOTPath(), "<!-- dotfiles:amem:start -->\nunfinished\n")
	if result, err := mgr.ApplySuiteBlocks(blocks, false); err != nil || result.Changed || result.Warning == "" {
		t.Fatalf("appended inside an unclosed block: %+v, %v", result, err)
	}
}

func TestAgentsBrokenAleanMarkersAffectClaudeAndGrok(t *testing.T) {
	mgr, _ := testAgentsManager(t)
	mgr.SelectedTools = []string{"claude", "grok", "codex"}
	const block = "<!-- dotfiles:asuite:alean:start -->\n## agent-lean rules\n<!-- dotfiles:asuite:alean:end -->\n"
	mustWriteFile(t, mgr.SSOTPath(), "# shared\n\n"+block+block)

	statuses, err := mgr.Status()
	if err != nil {
		t.Fatalf("status must not fail for every tool: %v", err)
	}
	for _, st := range statuses {
		invalid := st.Drift == "source-invalid"
		if invalid != (st.Tool.ID == "claude" || st.Tool.ID == "grok") {
			t.Errorf("%s drift = %q", st.Tool.ID, st.Drift)
		}
		if invalid && !strings.Contains(st.Detail, mgr.SSOTPath()) {
			t.Errorf("detail does not name the source: %q", st.Detail)
		}
	}

	ids := mgr.DefaultApplyTools()
	if !containsAgentID(ids, "claude") || len(ids) < 2 {
		t.Skipf("default apply set %v does not cover claude and another target", ids)
	}
	result, err := mgr.Apply(ApplyOptions{Tools: ids})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(result.Warnings) == 0 || !strings.Contains(strings.Join(result.Warnings, "\n"), "claude left unchanged") {
		t.Fatalf("warnings = %v", result.Warnings)
	}
	if len(result.Skipped) != 2 || !containsAgentID(result.Skipped, "claude") || !containsAgentID(result.Skipped, "grok") {
		t.Fatalf("skipped = %v", result.Skipped)
	}
	for _, item := range result.Items {
		if item.ToolID == "claude" || item.ToolID == "grok" {
			t.Fatalf("invalid source was applied: %+v", item)
		}
		if !snapshotFile(t, item.TargetPath).exists {
			t.Fatalf("%s not written", item.ToolID)
		}
	}
	claude, _ := mgr.TargetPath("claude")
	if snapshotFile(t, claude).exists {
		t.Fatal("claude target written from a broken source")
	}
	// Asking for Claude alone still fails, so a scripted apply notices.
	if _, err := mgr.Apply(ApplyOptions{Tools: []string{"claude"}}); err == nil {
		t.Fatal("claude-only apply succeeded on a broken source")
	}
}

const grokRulesBlock = "<!-- dotfiles:asuite:alean:start -->\n  keep spacing  \n<!-- dotfiles:asuite:alean:end -->\n"

func TestAgentsGrokDefaultRequiresHome(t *testing.T) {
	for _, mode := range []string{"absent", "present", "selected", "explicit"} {
		t.Run(mode, func(t *testing.T) {
			m, home := testAgentsManager(t)
			root := filepath.Join(home, ".grok")
			rules := filepath.Join(root, "rules", "dotfiles.md")
			mustWriteFile(t, m.SSOTPath(), grokRulesBlock)
			var opts ApplyOptions
			switch mode {
			case "present":
				if err := os.Mkdir(root, 0o755); err != nil {
					t.Fatal(err)
				}
			case "selected":
				m.SelectedTools = []string{"grok"}
			case "explicit":
				opts.Tools = []string{"grok"}
			}
			wantDefault := mode == "present" || mode == "selected"
			if got := m.DefaultApplyTools(); containsAgentID(got, "grok") != wantDefault {
				t.Errorf("default tools = %v, want Grok = %t", got, wantDefault)
			}
			if _, err := m.Apply(opts); err != nil {
				t.Fatal(err)
			}
			if mode == "absent" {
				if _, err := os.Lstat(root); !os.IsNotExist(err) {
					t.Fatalf("implicit apply created a Grok home: %v", err)
				}
				return
			}
			if !snapshotFile(t, rules).exists {
				t.Fatal("expected a Grok file")
			}
			m.SelectedTools = nil
			mustWriteFile(t, m.SSOTPath(), "shared\n")
			if _, err := m.Apply(ApplyOptions{Tools: m.DefaultApplyTools()}); err != nil || snapshotFile(t, rules).exists {
				t.Fatalf("default apply did not remove existing rules: %v", err)
			}
		})
	}
}

func TestAgentsGrokPartialApply(t *testing.T) {
	for _, failure := range []string{"later target", "state write", "state write then edit"} {
		t.Run(failure, func(t *testing.T) {
			m, home := testAgentsManager(t)
			m.SelectedTools = []string{"grok", "codex"}
			rules, _ := m.TargetPath("grok")
			mustWriteFile(t, m.SSOTPath(), grokRulesBlock)
			// Both links pass the read preflight. The Codex link points into
			// a missing directory. Atomic state writes reject a symlink.
			blocked := m.StatePath()
			dest := filepath.Join(home, "missing", "AGENTS.md")
			if failure == "later target" {
				blocked, _ = m.TargetPath("codex")
			} else {
				dest = filepath.Join(home, "old-state.json")
				mustWriteFile(t, dest, "{}\n")
			}
			if err := os.MkdirAll(filepath.Dir(blocked), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(dest, blocked); err != nil {
				t.Fatal(err)
			}
			_, err := m.Apply(ApplyOptions{Tools: []string{"grok", "codex"}})
			if err == nil || !strings.Contains(err.Error(), blocked) || !snapshotFile(t, rules).exists {
				t.Fatalf("expected failure at %s after the Grok write, got %v", blocked, err)
			}
			if err := os.Remove(blocked); err != nil {
				t.Fatal(err)
			}
			if failure == "state write then edit" {
				mustWriteFile(t, rules, "edited\n")
			}
			mustWriteFile(t, m.SSOTPath(), "common only\n")
			// Start a new manager so only persisted ownership can help.
			m = NewAgentsManager(nil, home)
			opts := ApplyOptions{Tools: []string{"grok"}, DryRun: true}
			before := snapshotTree(t, home)
			if _, err := m.Apply(opts); err != nil || !sameTree(before, snapshotTree(t, home)) {
				t.Fatalf("preview of recovery wrote files or failed: %v", err)
			}
			opts.DryRun = false
			_, err = m.Apply(opts)
			if failure == "state write then edit" {
				var conflict *ProtectedWriteConflictError
				if !errors.As(err, &conflict) || !sameTree(before, snapshotTree(t, home)) {
					t.Fatalf("recovery must protect subsequent edits: %v", err)
				}
				return
			}
			if err != nil || snapshotFile(t, rules).exists {
				t.Fatalf("lost Grok ownership after %s: %v", failure, err)
			}
			mustWriteFile(t, rules, agentsManagedHeader+"\n\n"+grokRulesBlock)
			if _, err := m.Apply(opts); err == nil || !snapshotFile(t, rules).exists {
				t.Fatal("reused stale ownership after successful cleanup")
			}
		})
	}
}

func TestAgentsGrokFailedWriteDoesNotGrantOwnership(t *testing.T) {
	m, home := testAgentsManager(t)
	rules, _ := m.TargetPath("grok")
	mustWriteFile(t, m.SSOTPath(), grokRulesBlock)
	if err := os.MkdirAll(filepath.Dir(rules), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "missing", "file"), rules); err != nil {
		t.Fatal(err)
	}
	opts := ApplyOptions{Tools: []string{"grok"}}
	before := snapshotTree(t, home)
	if _, err := m.Apply(opts); err == nil || !strings.Contains(err.Error(), rules) || !sameTree(before, snapshotTree(t, home)) {
		t.Fatalf("failed write left an ownership record or temporary file: %v", err)
	}
	if err := os.Remove(rules); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, rules, agentsManagedHeader+"\n\n"+grokRulesBlock)
	mustWriteFile(t, m.SSOTPath(), "common only\n")
	var conflict *ProtectedWriteConflictError
	if _, err := m.Apply(opts); !errors.As(err, &conflict) || !snapshotFile(t, rules).exists {
		t.Fatalf("failed write granted permission to remove matching bytes: %v", err)
	}
}

func TestAgentsGrokRemovalAfterStateWriteFailure(t *testing.T) {
	m, home := testAgentsManager(t)
	rules, _ := m.TargetPath("grok")
	mustWriteFile(t, m.SSOTPath(), grokRulesBlock)
	opts := ApplyOptions{Tools: []string{"grok"}}
	if _, err := m.Apply(opts); err != nil {
		t.Fatal(err)
	}
	previous := snapshotFile(t, rules).body
	old := filepath.Join(home, "old-state.json")
	if err := os.Rename(m.StatePath(), old); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(old, m.StatePath()); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, m.SSOTPath(), "common only\n")
	if _, err := m.Apply(opts); err == nil || !strings.Contains(err.Error(), m.StatePath()) || snapshotFile(t, rules).exists {
		t.Fatalf("expected state failure after cleanup: %v", err)
	}
	if err := os.Rename(old, m.StatePath()); err != nil {
		t.Fatal(err)
	}
	// The main record still has the old hash, but the file was removed.
	// A user restoring the same bytes must not lose them on the next apply.
	mustWriteFile(t, rules, previous)
	var conflict *ProtectedWriteConflictError
	if _, err := m.Apply(opts); !errors.As(err, &conflict) || snapshotFile(t, rules).body != previous {
		t.Fatalf("recovered stale removal permission: %v", err)
	}
}

func TestAgentsGrokRules(t *testing.T) {
	m, home := testAgentsManager(t)
	m.SelectedTools = []string{"grok"}
	t.Setenv("HOME", home)
	t.Setenv("GROK_HOME", t.TempDir())
	skills, err := NewSkillsManager(home).TargetRoot("grok")
	if err != nil {
		t.Fatal(err)
	}
	rules, err := m.TargetPath("grok")
	if err != nil || rules != filepath.Join(filepath.Dir(skills), "rules", "dotfiles.md") {
		t.Fatalf("Grok rules = %q, skills = %q, err = %v", rules, skills, err)
	}
	claude, _ := m.TargetPath("claude")
	const common = "# shared\n"
	const want = agentsManagedHeader + "\n\n" + grokRulesBlock
	mustWriteFile(t, m.SSOTPath(), common+"\n"+grokRulesBlock)
	mustWriteFile(t, filepath.Join(m.SSOTDirPath(), "overlays", "grok.md"), "ignored\n")
	opts := ApplyOptions{Tools: []string{"grok"}}
	res, err := m.Apply(opts)
	if err != nil || len(res.Items) != 1 || res.Items[0].TargetPath != rules || snapshotFile(t, claude).exists {
		t.Fatalf("explicit apply should write only Grok: %+v, %v", res, err)
	}
	if got := snapshotFile(t, rules).body; got != want {
		t.Fatalf("Grok file = %q, want %q", got, want)
	}
	if _, err := m.Apply(ApplyOptions{}); err != nil || snapshotFile(t, claude).body != agentsManagedHeader+"\n\n"+common {
		t.Fatalf("Claude compat render = %q, %v", snapshotFile(t, claude).body, err)
	}
	if got, err := m.Render("grok"); err != nil || got != want {
		t.Fatalf("Grok render = %q, %v", got, err)
	}
	source := snapshotFile(t, m.SSOTPath()).body
	if _, err := m.Pull(PullOptions{FromTool: "grok", Yes: true}); err == nil || !strings.Contains(err.Error(), "dot ai agents edit") ||
		snapshotFile(t, m.SSOTPath()).body != source {
		t.Fatalf("partial rules must not replace the shared source: %v", err)
	}
	mustWriteFile(t, m.SSOTPath(), strings.TrimSuffix(source, "<!-- dotfiles:asuite:alean:end -->\n"))
	before := snapshotTree(t, home)
	rows, err := m.Status()
	if err != nil || len(rows) != 2 || rows[1].Drift != "source-invalid" || !strings.Contains(rows[1].Detail, m.SSOTPath()) {
		t.Fatalf("invalid marker status: %+v, %v", rows, err)
	}
	var marker *SourceMarkerError
	if _, err := m.Apply(ApplyOptions{Tools: opts.Tools, Force: true}); !errors.As(err, &marker) || !sameTree(before, snapshotTree(t, home)) {
		t.Fatalf("broken marker changed the rules or failed to report the source: %v", err)
	}
}

func TestAgentsGrokRemoval(t *testing.T) {
	m, home := testAgentsManager(t)
	m.SelectedTools = []string{"grok"}
	rules := filepath.Join(home, ".grok", "rules", "dotfiles.md")
	opts := ApplyOptions{Tools: []string{"grok"}}
	mustWriteFile(t, m.SSOTPath(), "common\n")
	checkStatus := func(drift string) {
		t.Helper()
		rows, err := m.Status()
		if err != nil || len(rows) != 2 || rows[1].TargetPath != rules || rows[1].Drift != drift {
			t.Fatalf("want Grok %s, got %+v, %v", drift, rows, err)
		}
	}
	checkStatus("in-sync")
	if res, err := m.Apply(opts); err != nil || len(res.Items) != 1 || res.Items[0].Changed || snapshotFile(t, rules).exists {
		t.Fatalf("absent rules should be a no-op: %+v, %v", res, err)
	}
	if snapshotFile(t, m.StatePath()).exists {
		t.Fatal("absent rules created an ownership record")
	}
	mustWriteFile(t, m.SSOTPath(), grokRulesBlock)
	checkStatus("target-missing")
	if _, err := m.Apply(opts); err != nil {
		t.Fatal(err)
	}
	checkStatus("in-sync")
	mustWriteFile(t, m.SSOTPath(), "common\n")
	checkStatus("removal-pending")
	before := snapshotTree(t, home)
	if res, err := m.Apply(ApplyOptions{Tools: opts.Tools, DryRun: true}); err != nil || len(res.Items) != 1 ||
		!res.Items[0].Changed || !strings.Contains(res.Items[0].Diff, "-<!-- dotfiles:asuite:alean:start") || !sameTree(before, snapshotTree(t, home)) {
		t.Fatalf("removal preview: %+v, %v", res, err)
	}
	if _, err := m.Apply(opts); err != nil || snapshotFile(t, rules).exists {
		t.Fatalf("unchanged rules were not removed: %v", err)
	}
	checkStatus("in-sync")
	state, err := m.readState()
	if err != nil || state.LastApplied["grok"] != "" {
		t.Fatalf("stale Grok ownership after cleanup: %+v, %v", state, err)
	}
}

func TestAgentsGrokRemovalRequiresPreviousWrite(t *testing.T) {
	m, home := testAgentsManager(t)
	m.SelectedTools = []string{"grok"}
	rules := filepath.Join(home, ".grok", "rules", "dotfiles.md")
	opts := ApplyOptions{Tools: []string{"grok"}}
	// A matching file from elsewhere did not come from this machine's apply.
	block := strings.TrimSuffix(grokRulesBlock, "\n")
	mustWriteFile(t, m.SSOTPath(), block)
	mustWriteFile(t, rules, agentsManagedHeader+"\n\n"+block)
	if res, err := m.Apply(opts); err != nil || len(res.Items) != 1 || res.Items[0].Changed {
		t.Fatalf("matching rules should be untouched: %+v, %v", res, err)
	}
	mustWriteFile(t, m.SSOTPath(), "no rules\n")
	for _, contents := range []string{agentsManagedHeader + "\n\n" + block, ""} {
		mustWriteFile(t, rules, contents)
		before := snapshotTree(t, home)
		var conflict *ProtectedWriteConflictError
		if _, err := m.Apply(opts); !errors.As(err, &conflict) || !sameTree(before, snapshotTree(t, home)) {
			t.Fatalf("untracked rules must be protected, got %v", err)
		}
		if diff, err := m.Diff("grok"); err != nil || diff == "" {
			t.Fatalf("pending removal missing from diff: %q, %v", diff, err)
		}
	}
}

func TestAgentsGrokProtectsEdits(t *testing.T) {
	for _, action := range []string{"remove", "overwrite", "remove linked file"} {
		t.Run(action, func(t *testing.T) {
			m, home := testAgentsManager(t)
			m.SelectedTools = []string{"grok"}
			rules := filepath.Join(home, ".grok", "rules", "dotfiles.md")
			mustWriteFile(t, m.SSOTPath(), grokRulesBlock)
			opts := ApplyOptions{Tools: []string{"grok"}}
			if _, err := m.Apply(opts); err != nil {
				t.Fatal(err)
			}
			// Removing just the header is an edit too.
			const edited = grokRulesBlock
			personal := filepath.Join(home, "personal.md")
			if action == "remove linked file" {
				if err := os.Rename(rules, personal); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(personal, rules); err != nil {
					t.Fatal(err)
				}
			}
			mustWriteFile(t, rules, edited)
			if action != "overwrite" {
				mustWriteFile(t, m.SSOTPath(), "shared\n")
			}
			before := snapshotTree(t, home)
			var conflict *ProtectedWriteConflictError
			if _, err := m.Apply(opts); !errors.As(err, &conflict) || !strings.Contains(err.Error(), "--tool grok --force") ||
				!sameTree(before, snapshotTree(t, home)) {
				t.Fatalf("missing protected conflict or changed files: %v", err)
			}
			opts.Force = true
			res, err := m.Apply(opts)
			if err != nil || len(res.Items) != 1 || !res.Items[0].BackedUp || snapshotFile(t, res.Items[0].BackupPath).body != edited {
				t.Fatalf("forced %s did not preserve original bytes: %+v, %v", action, res, err)
			}
			if action == "overwrite" {
				if snapshotFile(t, rules).body != agentsManagedHeader+"\n\n"+grokRulesBlock {
					t.Fatal("forced write did not restore the managed header")
				}
			} else if _, err := os.Lstat(rules); !os.IsNotExist(err) {
				t.Fatalf("rules entry still exists after forced removal: %v", err)
			}
			if action == "remove linked file" && snapshotFile(t, personal).body != edited {
				t.Fatal("cleanup removed or changed the link destination")
			}
		})
	}
}

func TestAgentsGrokSharedFile(t *testing.T) {
	m, home := testAgentsManager(t)
	m.SelectedTools = []string{"grok"}
	claude, _ := m.TargetPath("claude")
	rules := filepath.Join(home, ".grok", "rules", "dotfiles.md")
	mustWriteFile(t, claude, "original\n")
	if err := os.MkdirAll(filepath.Dir(rules), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(claude, rules); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{grokRulesBlock, "no rules\n"} {
		mustWriteFile(t, m.SSOTPath(), source)
		before := snapshotTree(t, home)
		_, err := m.Apply(ApplyOptions{Tools: []string{"grok"}, Force: true})
		if err == nil || !strings.Contains(err.Error(), "same file") || !strings.Contains(err.Error(), rules) ||
			!strings.Contains(err.Error(), claude) || !sameTree(before, snapshotTree(t, home)) {
			t.Fatalf("shared target must block before backup or write: %v", err)
		}
	}
}

func TestAgentsApplySharedTarget(t *testing.T) {
	for _, name := range []string{"symlink", "hard link", "dangling symlink", "standard profile", "linked directory"} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
			t.Setenv("CODEX_HOME", "")
			if name == "standard profile" {
				t.Setenv("CODEX_HOME", filepath.Join(home, "active"))
			}
			mgr := NewAgentsManager(nil, home)
			mustWriteFile(t, mgr.SSOTPath(), "# shared\n\n<!-- dotfiles:asuite:alean:start -->\nrules\n<!-- dotfiles:asuite:alean:end -->\n")
			codex := filepath.Join(home, ".codex", "AGENTS.md")
			other := filepath.Join(home, ".claude", "CLAUDE.md")
			tools := []string{"qwen", "codex", "claude"}
			if err := os.MkdirAll(filepath.Dir(codex), 0o755); err != nil {
				t.Fatal(err)
			}
			if name == "linked directory" {
				// The directory exists but neither name for the file does.
				other = filepath.Join(home, ".qwen", "AGENTS.md")
				if err := os.Symlink(".codex", filepath.Dir(other)); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.MkdirAll(filepath.Dir(other), 0o755); err != nil {
					t.Fatal(err)
				}
				if name != "dangling symlink" {
					mustWriteFile(t, codex, "user edit\n")
				}
				if name == "hard link" {
					if err := os.Link(codex, other); err != nil {
						t.Fatal(err)
					}
				} else if err := os.Symlink("../.codex/AGENTS.md", other); err != nil {
					t.Fatal(err)
				}
			}
			before := snapshotTree(t, home)
			for _, opts := range []ApplyOptions{{DryRun: true}, {}, {Force: true}} {
				opts.Tools = tools
				_, err := mgr.Apply(opts)
				if err == nil || !strings.Contains(err.Error(), "same file") ||
					!strings.Contains(err.Error(), codex) || !strings.Contains(err.Error(), other) {
					t.Errorf("dry=%v force=%v: expected both conflicting paths, got %v", opts.DryRun, opts.Force, err)
				}
				step := "separate regular file"
				if name == "linked directory" {
					step = "separate directories"
				}
				if err == nil || !strings.Contains(err.Error(), step) || !strings.Contains(err.Error(), "apply again") {
					t.Errorf("missing repair step %q: %v", step, err)
				}
				if !sameTree(before, snapshotTree(t, home)) {
					t.Fatal("shared target caused partial writes, state changes or backups")
				}
			}
		})
	}
}

func TestAgentsSharedFile(t *testing.T) {
	for _, layout := range []string{"equal renders", "different renders", "case-only dangling links", "standard profile"} {
		t.Run(layout, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
			t.Setenv("CODEX_HOME", "")
			if layout == "standard profile" {
				t.Setenv("CODEX_HOME", filepath.Join(home, "active"))
			}
			m := NewAgentsManager(nil, home)
			m.SelectedTools = []string{"claude", "codex", "kiro"}
			mustWriteFile(t, m.SSOTPath(), "# shared\n")
			if layout == "different renders" {
				mustWriteFile(t, filepath.Join(m.SSOTDirPath(), "overlays", "claude.md"), "Claude only\n")
			}
			codexRender, err := m.Render("codex")
			if err != nil {
				t.Fatal(err)
			}
			claudeRender, err := m.Render("claude")
			if err != nil {
				t.Fatal(err)
			}
			wantEqual := layout != "different renders"
			if (claudeRender == codexRender) != wantEqual {
				t.Fatalf("fixture requires equal renders = %t", wantEqual)
			}
			claude, _ := m.TargetPath("claude")
			codex := filepath.Join(home, ".codex", "AGENTS.md")
			if err := os.MkdirAll(filepath.Dir(claude), 0o755); err != nil {
				t.Fatal(err)
			}
			if layout == "case-only dangling links" {
				if err := os.MkdirAll(filepath.Dir(codex), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("../Rules.md", codex); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("../rules.md", claude); err != nil {
					t.Fatal(err)
				}
			} else {
				contents := "hand edit\n"
				if layout == "equal renders" {
					contents = codexRender // Even an in-sync pair requires separate files.
				}
				mustWriteFile(t, codex, contents)
				if err := os.Symlink(codex, claude); err != nil {
					t.Fatal(err)
				}
			}
			before := snapshotTree(t, home)
			var refusal string
			for _, id := range []string{"claude", "codex"} {
				for _, force := range []bool{false, true} {
					_, err := m.Apply(ApplyOptions{Tools: []string{id}, Force: force})
					if err == nil {
						t.Errorf("apply %s force=%t accepted a shared file", id, force)
						continue
					}
					refusal = err.Error()
					for _, want := range []string{"claude target " + claude, "codex target " + codex, "same file", "regular file", "apply again"} {
						if !strings.Contains(refusal, want) {
							t.Errorf("apply %s force=%t missing %q in %s", id, force, want, refusal)
						}
					}
				}
			}
			statuses, err := m.Status()
			if err != nil {
				t.Fatal(err)
			}
			shared := 0
			for _, st := range statuses {
				if st.TargetPath == claude || st.TargetPath == codex {
					shared++
					if st.Drift != "shared-file" || st.Detail == "" || st.Detail != refusal {
						t.Errorf("missing apply refusal for %s: %s %s", st.TargetPath, st.Drift, st.Detail)
					}
				} else if st.Drift == "shared-file" {
					t.Errorf("unrelated target marked shared: %s", st.TargetPath)
				}
			}
			if shared != 2 || !sameTree(before, snapshotTree(t, home)) {
				t.Error("expected two affected rows and no changes to targets, backups or state")
			}
			if _, err := m.Apply(ApplyOptions{Tools: []string{"kiro"}}); err != nil {
				t.Fatalf("unrelated shared pair blocked kiro: %v", err)
			}
			kiro, _ := m.TargetPath("kiro")
			if got, err := os.ReadFile(kiro); err != nil || !strings.Contains(string(got), "# shared") {
				t.Fatalf("missing kiro render: %q, %v", got, err)
			}
		})
	}
}

func TestAgentsSharedFileOnlyChecksManagedTargets(t *testing.T) {
	m, _ := testAgentsManager(t)
	m.SelectedTools = []string{"claude"}
	mustWriteFile(t, m.SSOTPath(), "shared\n")
	// The Codex destination exists in the registry but is outside this selection.
	codex, _ := m.TargetPath("codex")
	claude, _ := m.TargetPath("claude")
	mustWriteFile(t, codex, "personal\n")
	if err := os.MkdirAll(filepath.Dir(claude), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(codex, claude); err != nil {
		t.Fatal(err)
	}
	rows, err := m.Status()
	if err != nil || len(rows) != 1 || rows[0].Drift == "shared-file" {
		t.Fatalf("unexpected collision outside selection: %+v, %v", rows, err)
	}
	if _, err := m.Apply(ApplyOptions{Tools: []string{"claude"}, DryRun: true}); err != nil {
		t.Fatal(err)
	}
}

func TestAgentsApplyTargetRepairs(t *testing.T) {
	m, home := testAgentsManager(t)
	mustWriteFile(t, m.SSOTPath(), "shared\n")
	check := func(tool, step string) {
		t.Helper()
		ids := []string{tool}
		if err := m.CheckApplyTargets(ids); err == nil || !strings.Contains(err.Error(), step) {
			t.Errorf("preflight missing %q: %v", step, err)
		}
		if _, err := m.Apply(ApplyOptions{Tools: ids}); err == nil || !strings.Contains(err.Error(), step) {
			t.Errorf("apply missing %q: %v", step, err)
		}
	}
	m.SelectedTools = nil
	check("unsupported", "dot ai agents list")
	m.SelectedTools = []string{"claude"}
	check("codex", "dot ai setup --agents")
	m.SelectionError = errors.New("invalid configuration")
	check("claude", "modules.ai.tooling.agents")
	m.SelectionError = nil

	target, _ := m.TargetPath("claude")
	mustWriteFile(t, filepath.Dir(target), "blocking entry\n")
	check("claude", "parent is a directory")
	if err := os.Remove(filepath.Dir(target)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "missing"), filepath.Dir(target)); err != nil {
		t.Fatal(err)
	}
	opts := ApplyOptions{Tools: []string{"claude"}}
	if _, err := m.Apply(opts); err == nil || !strings.Contains(err.Error(), "writable directory") {
		t.Errorf("missing directory repair: %v", err)
	}
	if err := os.Mkdir(filepath.Join(home, "missing"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "other", "file"), target); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Apply(opts); err == nil || !strings.Contains(err.Error(), "destination directory") {
		t.Errorf("missing link destination repair: %v", err)
	}
}

func TestAgentsSharedFileSameHome(t *testing.T) {
	for _, tc := range []struct{ layout, other, setting string }{
		{"same path", "kimi", "KIMI_CODE_HOME"},
		{"directory alias", "kimi", "KIMI_CODE_HOME"},
		{"case-only directories", "kimi", "KIMI_CODE_HOME"},
		{"opencode override", "opencode", "OPENCODE_CONFIG_DIR"},
		{"opencode fallback", "opencode", "XDG_CONFIG_HOME"},
	} {
		t.Run(tc.layout, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
			t.Setenv("OPENCODE_CONFIG_DIR", "")
			root := filepath.Join(home, "shared")
			other := root
			switch tc.layout {
			case "directory alias":
				other = filepath.Join(home, "alias")
				mustWriteFile(t, filepath.Join(root, "AGENTS.md"), "original\n")
				if err := os.Symlink(root, other); err != nil {
					t.Fatal(err)
				}
			case "case-only directories":
				other = filepath.Join(home, "Shared")
			case "opencode fallback":
				root = filepath.Join(other, "opencode")
			}
			t.Setenv("CODEX_HOME", root)
			t.Setenv(tc.setting, other)
			m := NewAgentsManager(nil, home)
			m.SelectedTools = []string{"codex", tc.other}
			mustWriteFile(t, m.SSOTPath(), "# shared\n")
			before := snapshotTree(t, home)
			ids := []string{"codex"}
			refusal := m.CheckApplyTargets(ids)
			if refusal == nil {
				t.Fatal("preflight accepted a shared home")
			}
			for _, want := range []string{"CODEX_HOME", tc.setting, "separate directories", "dot ai setup --agents", "apply again"} {
				if !strings.Contains(refusal.Error(), want) {
					t.Errorf("missing %q in %v", want, refusal)
				}
			}
			if strings.Contains(refusal.Error(), "Replace the link") {
				t.Errorf("there is no file link to replace: %v", refusal)
			}
			if tc.layout == "case-only directories" && !strings.Contains(refusal.Error(), "more than letter case") {
				t.Errorf("missing case-only directory repair: %v", refusal)
			}
			for _, force := range []bool{false, true} {
				if _, err := m.Apply(ApplyOptions{Tools: ids, Force: force}); err == nil || err.Error() != refusal.Error() {
					t.Errorf("force=%v: got %v, want %v", force, err, refusal)
				}
			}
			rows, err := m.Status()
			if err != nil {
				t.Fatal(err)
			}
			shared := 0
			for _, row := range rows {
				if row.Drift == "shared-file" && row.Detail == refusal.Error() {
					shared++
				}
			}
			if shared != 2 || !sameTree(before, snapshotTree(t, home)) {
				t.Fatalf("want two affected rows and no writes, got %+v", rows)
			}
		})
	}
}

func TestAgentsSharedFileCaseOnlyCodexHomes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("CODEX_HOME", filepath.Join(home, ".CODEX"))
	m := NewAgentsManager(nil, home)
	m.SelectedTools = []string{"codex"}
	err := m.CheckApplyTargets([]string{"codex"})
	if err == nil || !strings.Contains(err.Error(), "Set CODEX_HOME") || !strings.Contains(err.Error(), "more than letter case") {
		t.Fatalf("case-only names do not prove a profile alias: %v", err)
	}
}

func TestAgentsSharedFileDanglingCodex(t *testing.T) {
	for _, layout := range []string{"missing file", "missing directory", "third agent"} {
		t.Run(layout, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
			t.Setenv("CODEX_HOME", filepath.Join(home, "active"))
			m := NewAgentsManager(nil, home)
			m.SelectedTools = []string{"codex"}
			mustWriteFile(t, m.SSOTPath(), "# shared\n")
			active, _ := m.TargetPath("codex")
			standard := filepath.Join(home, ".codex", "AGENTS.md")
			if layout != "missing directory" {
				if err := os.MkdirAll(filepath.Dir(standard), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(filepath.Dir(active), 0o755); err != nil {
				t.Fatal(err)
			}
			const link = "../.codex/AGENTS.md"
			if err := os.Symlink(link, active); err != nil {
				t.Fatal(err)
			}
			if layout == "third agent" {
				m.SelectedTools = append(m.SelectedTools, "kimi")
				t.Setenv("KIMI_CODE_HOME", filepath.Dir(standard))
			}
			before := snapshotTree(t, home)
			rows, err := m.Status()
			if err != nil {
				t.Fatal(err)
			}
			opts := ApplyOptions{Tools: []string{"codex"}, DryRun: true}
			if layout == "third agent" {
				_, err := m.Apply(opts)
				if len(rows) != 2 || rows[0].Drift != "shared-file" || rows[1].Drift != "shared-file" ||
					err == nil || !strings.Contains(err.Error(), "kimi target") || !strings.Contains(err.Error(), "KIMI_CODE_HOME") ||
					!strings.Contains(err.Error(), "separate directories") || !sameTree(before, snapshotTree(t, home)) {
					t.Fatalf("alias must still conflict with Kimi: %+v, %v", rows, err)
				}
				return
			}
			if len(rows) != 1 || rows[0].Drift != "target-missing" || rows[0].TargetPath != active {
				t.Errorf("want one missing active profile: %+v", rows)
			}
			preview, err := m.Apply(opts)
			if err != nil || len(preview.Items) != 1 || !sameTree(before, snapshotTree(t, home)) {
				t.Fatalf("expected one unwritten preview: %+v, %v", preview, err)
			}
			if layout == "missing directory" {
				if _, err := os.Stat(filepath.Dir(standard)); !os.IsNotExist(err) {
					t.Fatal("preview created the standard directory")
				}
			}
			opts.DryRun = false
			for _, changed := range []bool{true, false} {
				res, err := m.Apply(opts)
				if err != nil || len(res.Items) != 1 || res.Items[0].Changed != changed || res.Items[0].BackedUp {
					t.Fatalf("want one apply with changed=%t: %+v, %v", changed, res, err)
				}
			}
			if got, err := os.Readlink(active); err != nil || got != link {
				t.Fatalf("active link changed: %q, %v", got, err)
			}
			if got, err := os.ReadFile(standard); err != nil || string(got) != agentsManagedHeader+"\n\n# shared\n" {
				t.Fatalf("standard contents: %q, %v", got, err)
			}
		})
	}
}

func TestAgentsSharedFileCodexProfiles(t *testing.T) {
	for _, hard := range []bool{false, true} {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
		t.Setenv("CODEX_HOME", filepath.Join(home, "active"))
		m := NewAgentsManager(nil, home)
		m.SelectedTools = []string{"codex"}
		mustWriteFile(t, m.SSOTPath(), "# shared\n")
		active, _ := m.TargetPath("codex")
		standard := filepath.Join(home, ".codex", "AGENTS.md")
		mustWriteFile(t, standard, "original\n")
		if err := os.MkdirAll(filepath.Dir(active), 0o755); err != nil {
			t.Fatal(err)
		}
		link := os.Symlink
		if hard {
			link = os.Link
		}
		if err := link(standard, active); err != nil {
			t.Fatal(err)
		}
		before := snapshotTree(t, home)
		rows, err := m.Status()
		if err != nil {
			t.Fatal(err)
		}
		result, err := m.Apply(ApplyOptions{Tools: []string{"codex"}, Force: true})
		if hard {
			if len(rows) != 2 || rows[0].Drift != "shared-file" || rows[1].Drift != "shared-file" ||
				err == nil || !strings.Contains(err.Error(), active) || !strings.Contains(err.Error(), standard) ||
				!strings.Contains(err.Error(), "separate regular file") || !strings.Contains(err.Error(), "apply again") ||
				!sameTree(before, snapshotTree(t, home)) {
				t.Errorf("hard-linked profiles: rows=%+v, err=%v", rows, err)
			}
		} else if err != nil || len(rows) != 1 || rows[0].Drift == "shared-file" || len(result.Items) != 1 {
			t.Errorf("profile alias should be managed once: rows=%+v, err=%v", rows, err)
		}
	}
}

func TestAgentsSharedFileBackupOfUnsharedLink(t *testing.T) {
	m, home := testAgentsManager(t)
	mustWriteFile(t, m.SSOTPath(), "new instructions\n")
	claude, _ := m.TargetPath("claude")
	personal := filepath.Join(home, "local", "instructions.md")
	const old = "original bytes\r\n"
	mustWriteFile(t, personal, old)
	if err := os.MkdirAll(filepath.Dir(claude), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(personal, claude); err != nil {
		t.Fatal(err)
	}
	res, err := m.Apply(ApplyOptions{Tools: []string{"claude"}, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(personal); err != nil || !strings.Contains(string(got), "new instructions") {
		t.Fatalf("write did not reach target: %q, %v", got, err)
	}
	backup := res.Items[0].BackupPath
	if got, err := os.ReadFile(backup); err != nil || string(got) != old {
		t.Errorf("backup bytes = %q, %v", got, err)
	}
	if info, err := os.Lstat(backup); err != nil || !info.Mode().IsRegular() {
		t.Errorf("backup is not a regular file: %s, %v", backup, err)
	}
}

func TestAgentsApplyNonRegularBackupRefusal(t *testing.T) {
	m, home := testAgentsManager(t)
	mustWriteFile(t, m.SSOTPath(), "new instructions\n")
	target, err := m.TargetPath("claude")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(os.DevNull, target); err != nil {
		t.Fatal(err)
	}
	before := snapshotTree(t, home)
	_, err = m.Apply(ApplyOptions{Tools: []string{"claude"}, Force: true})
	if err == nil {
		t.Fatal("forced apply accepted a non-regular backup source")
	}
	for _, want := range []string{"cannot back up claude target " + target, "expected a regular file", "Replace the link", "separate regular file", "apply again"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in refusal: %v", want, err)
		}
	}
	if !sameTree(before, snapshotTree(t, home)) {
		t.Fatal("backup refusal changed the target, backups or state")
	}
}

func TestAgentsSharedFileBackupErrors(t *testing.T) {
	m, home := testAgentsManager(t)
	target, _ := m.TargetPath("claude")
	if _, err := m.backupTarget("claude", target); err == nil || !errors.Is(err, os.ErrNotExist) ||
		!strings.Contains(err.Error(), target) || !strings.Contains(err.Error(), "Check the target") {
		t.Errorf("missing backup source needs a repair step: %v", err)
	}
	mustWriteFile(t, m.SSOTPath(), "new\n")
	mustWriteFile(t, target, "original\n")
	backup := filepath.Join(home, ".local", "share", "dotfiles", "backup", "agents")
	mustWriteFile(t, backup, "blocking file\n")
	before := snapshotTree(t, home)
	_, err := m.Apply(ApplyOptions{Tools: []string{"claude"}, Force: true})
	if err == nil || !strings.Contains(err.Error(), target) || !strings.Contains(err.Error(), backup) ||
		!strings.Contains(err.Error(), "writable directory") || !sameTree(before, snapshotTree(t, home)) {
		t.Fatalf("backup failure must name the repair and preserve the target: %v", err)
	}
}

func TestAgentsApplyUnresolvableTarget(t *testing.T) {
	mgr, home := testAgentsManager(t)
	mustWriteFile(t, mgr.SSOTPath(), "# shared\n")
	claude, _ := mgr.TargetPath("claude")
	if err := os.MkdirAll(filepath.Dir(claude), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(claude, claude); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Status(); err == nil || !strings.Contains(err.Error(), claude) || !strings.Contains(err.Error(), "links and permissions") {
		t.Errorf("status must explain how to repair an unreadable target: %v", err)
	}
	_, err := mgr.Apply(ApplyOptions{Tools: []string{"codex", "claude"}, Force: true})
	if err == nil || !strings.Contains(err.Error(), claude) || !strings.Contains(err.Error(), "links and permissions") {
		t.Fatalf("expected a repair hint for the symlink loop, got %v", err)
	}
	if snapshotFile(t, mgr.StatePath()).exists || snapshotFile(t, filepath.Join(home, ".codex", "AGENTS.md")).exists {
		t.Fatal("wrote state or another target before resolving the symlink loop")
	}
}

func TestAgentsApplyDistinctLinkedTarget(t *testing.T) {
	mgr, home := testAgentsManager(t)
	mustWriteFile(t, mgr.SSOTPath(), "# shared\n")
	claude, _ := mgr.TargetPath("claude")
	if err := os.MkdirAll(filepath.Dir(claude), 0o755); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(home, "personal.md")
	if err := os.Symlink(other, claude); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Apply(ApplyOptions{Tools: []string{"claude", "codex"}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(snapshotFile(t, other).body, "# shared") {
		t.Fatal("did not write through the independent Claude link")
	}
}

func TestAgentsApplyPreviewUsesBothCodexProfiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("CODEX_HOME", filepath.Join(home, "active"))
	mgr := NewAgentsManager(nil, home)
	mustWriteFile(t, mgr.SSOTPath(), "saved\n")
	opts := ApplyOptions{Tools: []string{"codex"}, DryRun: true, PreviewSSOT: []byte("proposed\n")}
	result, err := mgr.Apply(opts)
	if err != nil || len(result.Items) != 2 {
		t.Fatalf("preview = %+v, %v", result, err)
	}
	for _, item := range result.Items {
		if !strings.Contains(item.Diff, "+proposed") || snapshotFile(t, item.TargetPath).exists {
			t.Fatalf("expected an unwritten preview: %+v", item)
		}
	}
	// Reusing the options for a real apply must still read the saved source.
	opts.DryRun = false
	if _, err := mgr.Apply(opts); err != nil {
		t.Fatal(err)
	}
	for _, item := range result.Items {
		if got := snapshotFile(t, item.TargetPath).body; got != agentsManagedHeader+"\n\nsaved\n" {
			t.Fatalf("applied %q to %s", got, item.TargetPath)
		}
	}
}

func TestAgentsRenderAntigravityFallsBackToGeminiOverlay(t *testing.T) {
	mgr, _ := testAgentsManager(t)
	mustWrite(t, mgr.SSOTPath(), []byte("shared\n"))
	mustWrite(t, filepath.Join(mgr.SSOTDirPath(), "overlays", "gemini.md"), []byte("google cli only\n"))

	rendered, err := mgr.Render("antigravity")
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(rendered, "<!-- overlay:gemini -->\ngoogle cli only\n") {
		t.Fatalf("legacy gemini overlay missing: %q", rendered)
	}
}

func TestAgentsGeminiAliasDeduplicatesApply(t *testing.T) {
	mgr, _ := testAgentsManager(t)
	mustWrite(t, mgr.SSOTPath(), []byte("shared\n"))

	res, err := mgr.Apply(ApplyOptions{Tools: []string{"antigravity", "gemini"}})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(res.Items) != 1 || res.Items[0].ToolID != "antigravity" {
		t.Fatalf("items = %+v, want one antigravity item", res.Items)
	}
	target, err := mgr.TargetPath("gemini")
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "shared\n") {
		t.Fatalf("target = %q", got)
	}
	state, err := mgr.readState()
	if err != nil {
		t.Fatal(err)
	}
	if state.LastApplied["antigravity"] == "" {
		t.Fatalf("antigravity last-applied missing: %+v", state.LastApplied)
	}
	if state.LastApplied["gemini"] != "" {
		t.Fatalf("gemini alias should not keep separate state: %+v", state.LastApplied)
	}
}

func TestAgentsGeminiLastAppliedStateMigratesToAntigravity(t *testing.T) {
	mgr, _ := testAgentsManager(t)
	mustWrite(t, mgr.SSOTPath(), []byte("first\n"))
	rendered, err := mgr.Render("gemini")
	if err != nil {
		t.Fatalf("render gemini alias: %v", err)
	}
	target, err := mgr.TargetPath("antigravity")
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, target, []byte(rendered))
	if err := mgr.writeState(&agentsState{LastApplied: map[string]string{
		"gemini": normalizedHash([]byte(rendered)),
	}}); err != nil {
		t.Fatal(err)
	}

	mustWrite(t, mgr.SSOTPath(), []byte("second\n"))
	res, err := mgr.Apply(ApplyOptions{Tools: []string{"gemini"}})
	if err != nil {
		t.Fatalf("apply with legacy gemini state: %v", err)
	}
	if len(res.Items) != 1 || res.Items[0].Conflict {
		t.Fatalf("unexpected apply result: %+v", res.Items)
	}
	state, err := mgr.readState()
	if err != nil {
		t.Fatal(err)
	}
	if state.LastApplied["antigravity"] == "" || state.LastApplied["gemini"] != "" {
		t.Fatalf("state was not migrated to canonical id: %+v", state.LastApplied)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "second\n") {
		t.Fatalf("target was not updated: %q", got)
	}
}

func TestAgentsApplyWritesStateOutsideSyncedSSOTDir(t *testing.T) {
	mgr, home := testAgentsManager(t)
	mustWrite(t, mgr.SSOTPath(), []byte("shared\n"))
	if _, err := mgr.Apply(ApplyOptions{Tools: []string{"codex"}}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	want := filepath.Join(home, ".local", "share", "dotfiles", "agents", "state.json")
	if got := mgr.StatePath(); got != want {
		t.Fatalf("StatePath = %q, want %q", got, want)
	}
	if _, err := os.Stat(want); err != nil {
		t.Fatalf("state not written to machine-local path: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mgr.SSOTDirPath(), ".state.json")); !os.IsNotExist(err) {
		t.Fatalf("state leaked into the synced SSOT dir, stat err=%v", err)
	}
}

func TestAgentsBackupRestoreRoundTrip(t *testing.T) {
	eng, home, root := testEngine(t)
	mgr := NewAgentsManager(eng.Runner, home)
	mustWrite(t, mgr.SSOTPath(), []byte("shared\n"))
	if _, err := mgr.Apply(ApplyOptions{}); err != nil {
		t.Fatalf("apply: %v", err)
	}

	snap, err := eng.Backup(BackupOptions{})
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	newHome := t.TempDir()
	restorer := &Engine{
		Runner:   exec.NewRunner(false, slog.Default()),
		HomeDir:  newHome,
		Root:     root,
		Hostname: "testhost",
		User:     "tester",
	}
	if _, err := restorer.Restore(RestoreOptions{Version: snap.Version}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	restoredMgr := NewAgentsManager(restorer.Runner, newHome)
	got, err := os.ReadFile(restoredMgr.SSOTPath())
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "shared\n" {
		t.Fatalf("restored SSOT = %q", got)
	}
	res, err := restoredMgr.Apply(ApplyOptions{})
	if err != nil {
		t.Fatalf("post-restore apply: %v", err)
	}
	for _, item := range res.Items {
		if item.Changed {
			t.Fatalf("post-restore apply should be no-op, changed %+v", item)
		}
	}
}

func TestAgentsRegistryFiltersOptional(t *testing.T) {
	mgr, _ := testAgentsManager(t)
	mustWrite(t, mgr.SSOTPath(), []byte("shared\n"))

	statuses, err := mgr.Status()
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	foundAntigravity := false
	for _, st := range statuses {
		if st.Tool.ID == "antigravity" {
			foundAntigravity = true
			if st.Drift != "target-missing" {
				t.Fatalf("antigravity drift = %q, want target-missing", st.Drift)
			}
		}
	}
	if !foundAntigravity {
		t.Fatal("optional antigravity tool missing from status")
	}
	if target, err := mgr.TargetPath("gemini"); err != nil || !strings.HasSuffix(target, filepath.Join(".gemini", "GEMINI.md")) {
		t.Fatalf("gemini alias target = %q, err=%v", target, err)
	}
}

func TestAgentsRegistryIncludesKiroAndKimi(t *testing.T) {
	mgr, _ := testAgentsManager(t)
	kiro, ok := mgr.Tool("kiro")
	if !ok || kiro.Optional {
		t.Fatalf("kiro tool = %+v, ok=%v; want non-optional entry", kiro, ok)
	}
	if target, err := mgr.TargetPath("kiro"); err != nil || !strings.HasSuffix(target, filepath.Join(".kiro", "steering", "AGENTS.md")) {
		t.Fatalf("kiro target = %q, err=%v", target, err)
	}
	kimi, ok := mgr.Tool("kimi")
	if !ok || !kimi.Optional {
		t.Fatalf("kimi tool = %+v, ok=%v; want optional entry", kimi, ok)
	}
	if target, err := mgr.TargetPath("kimi"); err != nil || !strings.HasSuffix(target, filepath.Join(".kimi-code", "AGENTS.md")) {
		t.Fatalf("kimi target = %q, err=%v", target, err)
	}
}

func TestAgentsRegistryCopilotIsFirstClass(t *testing.T) {
	mgr, _ := testAgentsManager(t)
	copilot, ok := mgr.Tool("copilot")
	if !ok || copilot.Optional {
		t.Fatalf("copilot tool = %+v, ok=%v; want non-optional entry", copilot, ok)
	}
	// Copilot CLI 1.x reads ~/.copilot/copilot-instructions.md, not the old
	// ~/.config/github-copilot/AGENTS.md.
	if target, err := mgr.TargetPath("copilot"); err != nil || !strings.HasSuffix(target, filepath.Join(".copilot", "copilot-instructions.md")) {
		t.Fatalf("copilot target = %q, err=%v", target, err)
	}
}

func TestIsManagedAgentsFile(t *testing.T) {
	dir := t.TempDir()

	managed := filepath.Join(dir, "managed.md")
	if err := os.WriteFile(managed, []byte(agentsManagedHeader+"\n\n# body\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !IsManagedAgentsFile(managed) {
		t.Error("managed file not recognized")
	}

	user := filepath.Join(dir, "user.md")
	if err := os.WriteFile(user, []byte("# my own instructions\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if IsManagedAgentsFile(user) {
		t.Error("user-authored file misdetected as managed")
	}

	if IsManagedAgentsFile(filepath.Join(dir, "missing.md")) {
		t.Error("missing file misdetected as managed")
	}
}

// The Claude render drops the alean block and must get back the source's own
// ending, so an imported file does not show a whitespace-only change.
func TestAleanBlockRoundTripKeepsSourceEnding(t *testing.T) {
	block := SuiteInstructionBlock{Tool: claudeRulesPlugin, Text: "## agent-lean rules\n\nrules\n"}
	start, end := suiteBlockMarkers(claudeRulesPlugin)
	for _, src := range []string{"", "X", "X\n", "X\n\n", "X\n\n\n", "X\r\n", "X\r\n\r\n"} {
		patched, err := patchSuiteInstructionBlock(src, block)
		if err != nil {
			t.Fatalf("%q: patch: %v", src, err)
		}
		got, err := removeInstructionBlock(patched, claudeRulesPlugin, start, end)
		if err != nil || got != src {
			t.Fatalf("%q: round trip = %q, %v (patched %q)", src, got, err, patched)
		}
	}
}

// Editing the last user section with `dot ai agents author` must not swallow
// the start marker of the managed block that follows it.
func TestSectionEditKeepsFollowingManagedBlock(t *testing.T) {
	block := SuiteInstructionBlock{Tool: claudeRulesPlugin, Text: "## agent-lean rules\n\nrules\n"}
	start, end := suiteBlockMarkers(claudeRulesPlugin)
	doc, err := setMarkdownSection("", "style", "first")
	if err != nil {
		t.Fatal(err)
	}
	doc, err = patchSuiteInstructionBlock(doc, block)
	if err != nil {
		t.Fatal(err)
	}
	doc, err = setMarkdownSection(doc, "style", "second")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(doc, start) != 1 || strings.Count(doc, end) != 1 {
		t.Fatalf("markers lost:\n%s", doc)
	}
	got, err := removeInstructionBlock(doc, claudeRulesPlugin, start, end)
	if err != nil || got != "## style\nsecond\n" {
		t.Fatalf("claude source = %q, %v", got, err)
	}
	if markdownSection(doc, "style") != "second" {
		t.Fatalf("section = %q", markdownSection(doc, "style"))
	}
}

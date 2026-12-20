package aitooling

import (
	"context"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func writeDoctorFile(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func writeDoctorSuite(t *testing.T, e *Engine, version string) {
	t.Helper()
	writeDoctorFile(t, filepath.Join(e.opts.HomeDir, suiteBinaryRel), "#!/bin/sh\necho asuite "+version+"\n", 0o700)
}

// #483 AC5: the doctor flags host entries naming a path inside the legacy store.
func TestSuiteDoctorFlagsLegacyStoreLeftovers(t *testing.T) {
	e := testEngine(t)
	home := e.opts.HomeDir
	writeDoctorSuite(t, e, "0.1.3")

	// amem is still served from the legacy store; dot's own tree never counts.
	amem := filepath.Join(e.FamilyRoot(), "amem", "current", "bin", "amem")
	writeDoctorFile(t, amem, "x", 0o700)
	dot := filepath.Join(e.FamilyRoot(), "dot", "current", "bin", "dot")
	writeDoctorFile(t, dot, "x", 0o700)
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"amem": amem, "dot": dot} {
		if err := os.Symlink(target, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}

	kiro := filepath.Join(home, ".kiro", "settings", "mcp.json")
	writeDoctorFile(t, kiro, "{\n  \"mcpServers\": {\n    \"vmem\": {\"command\": \""+filepath.Join(e.FamilyRoot(), "vmem", "current", "bin", "vmem")+"\"}\n  }\n}\n", 0o600)
	codex := filepath.Join(home, ".codex", "config.toml")
	writeDoctorFile(t, codex, "[mcp_servers.ares]\ncommand = \"~/.local/share/dotfiles/tools/ares/current/bin/ares\"\n[x]\nd = \"~/.local/share/dotfiles/tools/dot/current/bin/dot\"\n", 0o600)
	before, _ := os.ReadFile(kiro)

	report := e.SuiteDoctor(context.Background(), "")
	if report.Failed() || report.Version != "0.1.3" || report.Minimum != DefaultSuiteMinimum {
		t.Fatalf("report = %+v", report)
	}
	var served, hosts []SuiteFinding
	for _, f := range report.Findings {
		switch f.Check {
		case "legacy-store-served":
			served = append(served, f)
		case "legacy-host-entry":
			hosts = append(hosts, f)
		}
	}
	if len(served) != 1 || !strings.Contains(served[0].Detail, "amem") || served[0].Next != "dot admit --class maintenance -- "+e.SuiteCommandPrefix()+"asuite install amem --adopt" {
		t.Fatalf("served = %+v", served)
	}
	if len(hosts) != 2 {
		t.Fatalf("host findings = %+v", hosts)
	}
	got := map[string]int{}
	for _, f := range hosts {
		got[f.Path] = f.Line
		if f.State != SuiteFindingWarn {
			t.Errorf("host finding state = %s", f.State)
		}
	}
	if got[kiro] != 3 || got[codex] != 2 {
		t.Fatalf("host finding lines = %v", got)
	}
	if after, _ := os.ReadFile(kiro); string(after) != string(before) {
		t.Fatal("doctor modified a host config")
	}
}

func TestSuiteDoctorAsuiteState(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		e := testEngine(t)
		r := e.SuiteDoctor(context.Background(), "")
		if !r.Failed() || r.Findings[0].Next != e.doctorDotCommand(suiteInstallHint) {
			t.Fatalf("report = %+v", r)
		}
	})
	t.Run("too old", func(t *testing.T) {
		e := testEngine(t)
		writeDoctorSuite(t, e, "0.1.1")
		r := e.SuiteDoctor(context.Background(), "0.1.3")
		if !r.Failed() || !strings.Contains(r.Findings[0].Detail, "older than required 0.1.3") {
			t.Fatalf("report = %+v", r)
		}
	})
	t.Run("clean", func(t *testing.T) {
		e := testEngine(t)
		writeDoctorSuite(t, e, "0.2.0")
		if result := e.withSuitePATHLinks(SuiteInstallResult{}, "0.2.0"); len(result.Warnings) != 0 {
			t.Fatal(result.Warnings)
		}
		r := e.SuiteDoctor(context.Background(), "0.1.3")
		if r.Failed() || len(r.Findings) != 1 || r.Findings[0].State != SuiteFindingOK {
			t.Fatalf("report = %+v", r)
		}
	})
}

// Review #90: an active CODEX_HOME profile is inspected instead of ~/.codex.
func TestSuiteDoctorReadsActiveProfile(t *testing.T) {
	e := testEngine(t)
	e.opts.ExplicitHome = false
	writeDoctorSuite(t, e, "0.1.3")
	profile := t.TempDir()
	t.Setenv("CODEX_HOME", profile)
	for _, key := range []string{"CLAUDE_CONFIG_DIR", "KIMI_CODE_HOME", "OPENCODE_CONFIG_DIR"} {
		t.Setenv(key, "")
	}
	stale := filepath.Join(profile, "config.toml")
	writeDoctorFile(t, stale, "[mcp_servers.amem]\ncommand = \""+filepath.Join(e.FamilyRoot(), "amem", "current", "bin", "amem")+"\"\n", 0o600)
	// The default root holds nothing; only the profile file may be reported.
	writeDoctorFile(t, filepath.Join(e.opts.HomeDir, ".codex", "config.toml"), "", 0o600)

	var hosts []SuiteFinding
	for _, f := range e.SuiteDoctor(context.Background(), "").Findings {
		if f.Check == "legacy-host-entry" {
			hosts = append(hosts, f)
		}
	}
	if len(hosts) != 1 || hosts[0].Path != stale || hosts[0].Line != 2 {
		t.Fatalf("host findings = %+v", hosts)
	}
	if !strings.Contains(hosts[0].Next, "' sync --tools amem --apply") {
		t.Fatalf("next = %q", hosts[0].Next)
	}
}

func TestSuiteDoctorReportsAllLegacyPathsOnOneLine(t *testing.T) {
	e := testEngine(t)
	writeDoctorSuite(t, e, "0.1.3")
	path := filepath.Join(e.opts.HomeDir, ".claude.json")
	writeDoctorFile(t, path, `{"mcpServers":{"dot":{"command":"~/.local/share/dotfiles/tools/dot/current/bin/dot"},"amem":{"command":"~/.local/share/dotfiles/tools/amem/current/bin/amem"},"vmem":{"command":"~/.local/share/dotfiles/tools/vmem/current/bin/vmem"},"ares":{"command":"`+e.FamilyRoot()+`/ares/current/bin/ares"}}}`, 0o600)
	got := e.legacyHostEntryFindings()
	if len(got) != 3 {
		t.Fatalf("findings = %+v", got)
	}
	for i, id := range []string{"amem", "vmem", "ares"} {
		if got[i].Path != path || got[i].Line != 1 || !strings.Contains(got[i].Next, "dot admit --class maintenance -- "+e.SuiteCommandPrefix()+"asuite install "+id+" --adopt") {
			t.Errorf("finding %d = %+v", i, got[i])
		}
	}
}

func TestSuiteDoctorReadsAntigravityAppMCPConfig(t *testing.T) {
	e := testEngine(t)
	path := filepath.Join(e.opts.HomeDir, ".gemini", "antigravity", "mcp_config.json")
	writeDoctorFile(t, path, `{"command":"$HOME/.local/share/dotfiles/tools/amem/current/bin/amem"}`, 0o600)
	got := e.legacyHostEntryFindings()
	if len(got) != 1 || got[0].Path != path {
		t.Fatalf("Antigravity app findings = %+v", got)
	}
}

func TestSuiteDoctorReadsQwenPiAndGeminiProfiles(t *testing.T) {
	for _, tc := range []struct{ key, overrideFile, defaultFile string }{
		{"QWEN_HOME", "settings.json", ".qwen/settings.json"},
		{"PI_CODING_AGENT_DIR", "mcp.json", ".pi/agent/mcp.json"},
		{"GEMINI_CLI_HOME", ".gemini/settings.json", ".gemini/settings.json"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			e := testEngine(t)
			e.opts.ExplicitHome = false
			profile := t.TempDir()
			value := profile
			switch tc.key {
			case "QWEN_HOME":
				profile = filepath.Join(e.opts.HomeDir, "alternate-qwen")
				value = "~/alternate-qwen"
			case "PI_CODING_AGENT_DIR":
				value = " " + profile + " "
			}
			t.Setenv(tc.key, value)
			active, fallback := filepath.Join(profile, tc.overrideFile), filepath.Join(e.opts.HomeDir, tc.defaultFile)
			for _, path := range []string{active, fallback} {
				writeDoctorFile(t, path, `{"command":"${HOME}/.local/share/dotfiles/tools/amem/bin/amem"}`, 0o600)
			}
			if got := e.legacyHostEntryFindings(); len(got) != 1 || got[0].Path != active {
				t.Fatalf("active profile findings = %+v", got)
			}
			e.opts.ExplicitHome = true
			if got := e.legacyHostEntryFindings(); len(got) != 1 || got[0].Path != fallback {
				t.Fatalf("explicit home findings = %+v", got)
			}
		})
	}
}

func TestSuiteDoctorReportsConfigsItCannotScan(t *testing.T) {
	e := testEngine(t)
	dir := filepath.Join(e.opts.HomeDir, ".codex", "config.toml")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	large := filepath.Join(e.opts.HomeDir, ".claude.json")
	writeDoctorFile(t, large, "", 0o600)
	if err := os.Truncate(large, maxSuiteHostConfig+1); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(e.opts.HomeDir, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(dangling), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing.json", dangling); err != nil {
		t.Fatal(err)
	}
	got := e.legacyHostEntryFindings()
	if len(got) != 3 {
		t.Fatalf("unscanned config findings = %+v", got)
	}
	for _, finding := range got {
		if finding.Check != "host-config-unscanned" || finding.State != SuiteFindingWarn || finding.Next == "" {
			t.Fatalf("unexpected finding %+v", finding)
		}
	}
}

func TestSuiteDoctorReadsJcodeMCPConfigs(t *testing.T) {
	e := testEngine(t)
	profile := t.TempDir()
	t.Setenv("JCODE_HOME", profile)
	mcp := `{"command":"~/.local/share/dotfiles/tools/amem/bin/amem"}`
	toml := `command = "$HOME/.local/share/dotfiles/tools/vmem/bin/vmem"`
	for _, root := range []string{profile, filepath.Join(e.opts.HomeDir, ".jcode")} {
		writeDoctorFile(t, filepath.Join(root, "mcp.json"), mcp, 0o600)
		writeDoctorFile(t, filepath.Join(root, "config.toml"), toml, 0o600)
	}
	for _, tc := range []struct {
		explicit bool
		root     string
	}{
		{false, profile},
		{true, filepath.Join(e.opts.HomeDir, ".jcode")},
	} {
		e.opts.ExplicitHome = tc.explicit
		got := e.legacyHostEntryFindings()
		if len(got) != 2 || got[0].Path != filepath.Join(tc.root, "mcp.json") ||
			got[1].Path != filepath.Join(tc.root, "config.toml") {
			t.Fatalf("explicit home=%v, findings = %+v", tc.explicit, got)
		}
	}
}

func TestSuiteDoctorReadsOpenCodeFileAndInlineConfigOverrides(t *testing.T) {
	e := testEngine(t)
	e.opts.ExplicitHome = false
	path := filepath.Join(t.TempDir(), "custom.jsonc")
	t.Setenv("OPENCODE_CONFIG", path)
	writeDoctorFile(t, path, `{"command":"~/.local/share/dotfiles/tools/amem/bin/amem"}`, 0o600)
	t.Setenv("OPENCODE_CONFIG_CONTENT", "{\n\"command\":\"~/.local/share/dotfiles/tools/vmem/bin/vmem\",\"other\":\"private text\"\n}")
	got := e.legacyHostEntryFindings()
	if len(got) != 2 || got[0].Path != path || got[0].Line != 1 ||
		got[1].Path != "OPENCODE_CONFIG_CONTENT" || got[1].Line != 2 ||
		!strings.Contains(got[1].Next, "update or unset OPENCODE_CONFIG_CONTENT") {
		t.Fatalf("OpenCode findings = %+v", got)
	}
	if strings.Contains(got[1].Detail, "private text") {
		t.Fatalf("inline config leaked into finding: %+v", got[1])
	}
	e.opts.ExplicitHome = true
	if got := e.legacyHostEntryFindings(); len(got) != 0 {
		t.Fatalf("explicit home read OpenCode overrides: %+v", got)
	}
}

func TestSuiteDoctorReportsUnreadablePATHDirectory(t *testing.T) {
	e := testEngine(t)
	path := filepath.Join(e.opts.HomeDir, ".local", "bin")
	writeDoctorFile(t, path, "not a directory", 0o600)
	got := e.legacyServedFindings()
	if len(got) != 1 || got[0].Check != "legacy-store-unscanned" || got[0].Path != path ||
		got[0].State != SuiteFindingWarn || got[0].Next == "" {
		t.Fatalf("PATH findings = %+v", got)
	}
}

func TestSuiteDoctorGuidesKiroThroughSuiteAndCopilotThroughDotMCP(t *testing.T) {
	e := testEngine(t)
	bin := filepath.Join(e.opts.HomeDir, suiteBinaryRel)
	writeDoctorFile(t, bin, "#!/bin/sh\n", 0o700)
	for _, file := range []string{".kiro/settings/mcp.json", ".copilot/mcp-config.json"} {
		writeDoctorFile(t, filepath.Join(e.opts.HomeDir, file), `{"command":"~/.local/share/dotfiles/tools/vmem/bin/vmem"}`, 0o600)
	}
	got := e.legacyHostEntryFindings()
	if len(got) != 2 {
		t.Fatalf("findings = %+v", got)
	}
	for _, finding := range got {
		adopt := "dot admit --class maintenance -- " + e.SuiteCommandPrefix() + "asuite install vmem --adopt, then "
		want := adopt + e.doctorDotCommand("dot ai mcp install vmem")
		if strings.HasSuffix(finding.Path, "/.kiro/settings/mcp.json") {
			kiro := "/usr/bin/env -i HOME=" + doctorShellQuote(e.opts.HomeDir) + " PATH=" + doctorShellQuote(e.pathEnv()) + " " + doctorShellQuote(bin) + " sync --hosts kiro --tools vmem"
			want = adopt + kiro + " (preview), then " + kiro + " --apply"
		}
		if finding.Next != want {
			t.Errorf("%s next step = %q, want %q", finding.Path, finding.Next, want)
		}
	}
}

func TestSuiteDoctorWarnsInsteadOfScanningDefaultForRelativeProfile(t *testing.T) {
	for _, tc := range []struct{ key, file string }{
		{"CLAUDE_CONFIG_DIR", ".claude.json"},
		{"CODEX_HOME", ".codex/config.toml"},
		{"KIMI_CODE_HOME", ".kimi-code/mcp.json"},
		{"OPENCODE_CONFIG_DIR", ".config/opencode/opencode.json"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			e := testEngine(t)
			e.opts.ExplicitHome = false
			t.Setenv(tc.key, "relative/profile")
			writeDoctorFile(t, filepath.Join(e.opts.HomeDir, tc.file), `{"command":"~/.local/share/dotfiles/tools/amem/bin/amem"}`, 0o600)
			got := e.legacyHostEntryFindings()
			if len(got) != 1 || got[0].Check != "host-config-unscanned" ||
				!strings.Contains(got[0].Detail, tc.key+" is relative") || got[0].Next == "" {
				t.Fatalf("findings = %+v", got)
			}
		})
	}
}

func TestSuiteDoctorRefusesRelativeHome(t *testing.T) {
	e := testEngine(t)
	e.opts.HomeDir = "relative/home"
	report := e.SuiteDoctor(context.Background(), "")
	if !report.Failed() || len(report.Findings) != 1 || report.Findings[0].Check != "home" ||
		!strings.Contains(report.Findings[0].Next, "absolute --home") {
		t.Fatalf("report = %+v", report)
	}
}

func TestSuiteDoctorSyncHintUsesQuotedManagedBinary(t *testing.T) {
	e := testEngine(t)
	e.opts.HomeDir = filepath.Join(e.opts.HomeDir, "home with a '")
	writeDoctorSuite(t, e, "0.1.3")
	path := filepath.Join(e.opts.HomeDir, ".codex", "config.toml")
	writeDoctorFile(t, path, `command = "~/.local/share/dotfiles/tools/amem/bin/amem"`, 0o600)
	got := e.legacyHostEntryFindings()
	quoted := "'" + strings.ReplaceAll(filepath.Join(e.opts.HomeDir, suiteBinaryRel), "'", "'\"'\"'") + "'"
	if len(got) != 1 || !strings.Contains(got[0].Next, quoted+" sync --tools amem (preview)") ||
		!strings.Contains(got[0].Next, quoted+" sync --tools amem --apply") {
		t.Fatalf("findings = %+v", got)
	}
}

func TestSuiteDoctorCleansDefaultClaudeConfigDirectory(t *testing.T) {
	e := testEngine(t)
	e.opts.ExplicitHome = false
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(e.opts.HomeDir, ".claude")+"/.")
	path := filepath.Join(e.opts.HomeDir, ".claude.json")
	writeDoctorFile(t, path, `{"command":"~/.local/share/dotfiles/tools/amem/bin/amem"}`, 0o600)
	writeDoctorFile(t, filepath.Join(e.opts.HomeDir, ".claude", ".claude.json"), `{"command":"~/.local/share/dotfiles/tools/vmem/bin/vmem"}`, 0o600)
	got := e.legacyHostEntryFindings()
	if len(got) != 1 || got[0].Path != path {
		t.Fatalf("findings = %+v", got)
	}
}

func TestSuiteDoctorWarnsForRelativeOpenCodeXDGHome(t *testing.T) {
	e := testEngine(t)
	e.opts.ExplicitHome = false
	t.Setenv("HOME", e.opts.HomeDir)
	t.Setenv("XDG_CONFIG_HOME", "relative")
	t.Setenv("OPENCODE_CONFIG_DIR", "")
	paths, findings := e.suiteHostConfigs()
	if len(findings) != 1 || findings[0].Check != "host-config-unscanned" ||
		!strings.Contains(findings[0].Detail, "XDG_CONFIG_HOME is relative") {
		t.Fatalf("findings = %+v", findings)
	}
	for _, path := range paths {
		if strings.HasSuffix(path, "opencode.json") || strings.HasSuffix(path, "opencode.jsonc") {
			t.Errorf("unexpected OpenCode path %q", path)
		}
	}
}

// #91 item 1: a symlink chain ending in the legacy store is reported.
func TestSuiteDoctorFollowsSymlinkChains(t *testing.T) {
	e := testEngine(t)
	amem := filepath.Join(e.FamilyRoot(), "amem", "current", "bin", "amem")
	writeDoctorFile(t, amem, "x", 0o700)
	hop := filepath.Join(e.opts.HomeDir, "hop", "amem")
	if err := os.MkdirAll(filepath.Dir(hop), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(amem, hop); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(e.opts.HomeDir, ".local", "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hop, filepath.Join(bin, "amem")); err != nil {
		t.Fatal(err)
	}
	got := e.legacyServedFindings()
	if len(got) != 1 || !strings.Contains(got[0].Detail, "(amem)") || got[0].Next != "dot admit --class maintenance -- "+e.SuiteCommandPrefix()+"asuite install amem --adopt" {
		t.Fatalf("served findings = %+v", got)
	}
}

func TestSuiteDoctorKiroWithoutSuiteAndOpenCodeAdoption(t *testing.T) {
	e := testEngine(t)
	e.opts.ExplicitHome = false
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("OPENCODE_CONFIG", "")
	t.Setenv("OPENCODE_CONFIG_CONTENT", `{"command":"~/.local/share/dotfiles/tools/vmem/bin/vmem"}`)
	writeDoctorFile(t, filepath.Join(e.opts.HomeDir, ".kiro", "settings", "mcp.json"), `{"command":"~/.local/share/dotfiles/tools/atex/bin/atex"}`, 0o600)
	got := e.legacyHostEntryFindings()
	want := map[string]string{
		"OPENCODE_CONFIG_CONTENT":                                      "dot admit --class maintenance -- asuite install vmem --adopt, then update or unset OPENCODE_CONFIG_CONTENT",
		filepath.Join(e.opts.HomeDir, ".kiro", "settings", "mcp.json"): "run dot ai suite install (agent-suite v0.1.15+ required for Kiro), then rerun dot ai suite doctor",
	}
	seen := 0
	for _, f := range got {
		if prefix, ok := want[f.Path]; ok {
			seen++
			if !strings.HasPrefix(f.Next, prefix) {
				t.Errorf("%s next = %q, want prefix %q", f.Path, f.Next, prefix)
			}
		}
	}
	if seen != 2 {
		t.Fatalf("findings = %+v", got)
	}
}

// #91 item 4: a set-but-empty JCODE_HOME is refused, not read as ~/.jcode.
func TestSuiteDoctorRefusesEmptyJcodeHome(t *testing.T) {
	e := testEngine(t)
	e.opts.ExplicitHome = false
	t.Setenv("JCODE_HOME", "")
	writeDoctorFile(t, filepath.Join(e.opts.HomeDir, ".jcode", "mcp.json"), `{"command":"~/.local/share/dotfiles/tools/amem/bin/amem"}`, 0o600)
	got := e.legacyHostEntryFindings()
	var refused bool
	for _, f := range got {
		if f.Check == "legacy-host-entry" && strings.HasPrefix(f.Path, filepath.Join(e.opts.HomeDir, ".jcode")) {
			t.Fatalf("empty JCODE_HOME fell back to ~/.jcode: %+v", f)
		}
		if f.Check == "host-config-unscanned" && f.Detail == "JCODE_HOME is set but empty" && strings.Contains(f.Next, "unset JCODE_HOME") {
			refused = true
		}
	}
	if !refused {
		t.Fatalf("findings = %+v", got)
	}
}

func TestSuiteDoctorRemediationStaysInExplicitHome(t *testing.T) {
	e := testEngine(t)
	e.opts.HomeDir = filepath.Join(e.opts.HomeDir, "alternate home")
	bin := filepath.Join(e.opts.HomeDir, suiteBinaryRel)
	writeDoctorFile(t, bin, "#!/bin/sh\nif [ \"$1\" = --version ]; then printf 'asuite 0.1.3\\n'; else printf '%s\\n' \"$HOME\" \"${AGENT_SUITE_HOME-unset}\"; fi\n", 0o700)
	t.Setenv("AGENT_SUITE_HOME", t.TempDir())
	for _, f := range []string{".codex/config.toml", ".kiro/settings/mcp.json"} {
		writeDoctorFile(t, filepath.Join(e.opts.HomeDir, f), `command = "~/.local/share/dotfiles/tools/amem/bin/amem"`, 0o600)
	}
	got := e.legacyHostEntryFindings()
	if len(got) != 2 {
		t.Fatalf("findings = %+v", got)
	}
	flag := " --home " + doctorShellQuote(e.opts.HomeDir)
	for _, finding := range got {
		if !strings.Contains(finding.Next, "dot admit --class maintenance -- "+e.SuiteCommandPrefix()+"asuite install amem --adopt") {
			t.Fatalf("adopt hint = %q", finding.Next)
		}
		sync := " sync --tools amem"
		if strings.HasSuffix(finding.Path, "mcp.json") {
			sync = " sync --hosts kiro --tools amem"
		}
		args := strings.Split(finding.Next, ", then ")
		if len(args) != 3 || !strings.HasPrefix(args[2], "/usr/bin/env -i HOME="+doctorShellQuote(e.opts.HomeDir)) ||
			!strings.HasSuffix(args[1], sync+" (preview)") || !strings.HasSuffix(args[2], sync+" --apply") {
			t.Fatalf("sync hint = %q", finding.Next)
		}
		out, err := osexec.Command("/bin/sh", "-c", args[2]).CombinedOutput()
		if err != nil || string(out) != e.opts.HomeDir+"\nunset\n" {
			t.Fatalf("sync environment = %q, %v", out, err)
		}
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	report := e.SuiteDoctor(context.Background(), "")
	if len(report.Findings) == 0 || report.Findings[0].Next != suiteInstallHint+flag {
		t.Fatalf("missing-suite hint = %+v", report)
	}
}

func TestSuiteDoctorWarnsAboutMissingAndForeignPATHLinks(t *testing.T) {
	e := testEngine(t)
	writeDoctorSuite(t, e, DefaultSuiteMinimum)
	storeAlias := filepath.Join(e.opts.HomeDir, ".agenthub", "suite", "bin", "ast")
	foreign := filepath.Join(e.opts.HomeDir, suitePATHDir, "ast")
	writeDoctorFile(t, foreign, "unmanaged", 0o700)
	findings := e.suitePATHFindings()
	if len(findings) != 2 || findings[0].State != SuiteFindingWarn || findings[1].State != SuiteFindingWarn ||
		!strings.Contains(findings[0].Detail, "missing") || findings[1].Path != foreign ||
		!strings.Contains(findings[1].Detail, "store alias "+storeAlias) ||
		!strings.Contains(findings[1].Next, "remove or rename") ||
		!strings.Contains(findings[0].Next, "dot ai suite install --home") {
		t.Fatalf("findings = %+v", findings)
	}
}

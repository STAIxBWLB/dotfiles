package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestAIHooksApplyUsesCustomConfigAndHonorsDryRun(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	home := t.TempDir()
	writeCLITestFile(t, filepath.Join(home, ".config", "dotfiles", "claude", "hooks", "fixture.sh"), "#!/bin/bash\n# dot-hook: event=SessionStart matcher=startup timeout=5\ncat >/dev/null\n")

	extraDir := filepath.Join(t.TempDir(), "Orca Profile")
	if err := os.MkdirAll(extraDir, 0o755); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(extraDir, "settings.json")
	settingsBody := "{\n  \"preserve\": true\n}\n"
	if err := os.WriteFile(settingsPath, []byte(settingsBody), 0o644); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(t.TempDir(), "hooks-config.yaml")
	configBody := "modules:\n  ai:\n    claude_config_dirs:\n      - " + strconv.Quote(extraDir) + "\n"
	writeCLITestFile(t, configPath, configBody)

	out, stderr, err := runDotForTest("--home", home, "ai", "hooks", "apply", "--dry-run", "--config", configPath)
	if err != nil {
		t.Fatalf("hooks apply --dry-run: %v\nstdout=%s\nstderr=%s", err, out, stderr)
	}
	if !strings.Contains(out, settingsPath) {
		t.Fatalf("dry-run did not preview the configured settings target %s:\n%s", settingsPath, out)
	}
	if got, err := os.ReadFile(settingsPath); err != nil || string(got) != settingsBody {
		t.Fatalf("dry-run changed configured settings: %q, %v", got, err)
	}
	deployed := filepath.Join(home, ".claude", "hooks", "fixture.sh")
	if _, err := os.Stat(deployed); !os.IsNotExist(err) {
		t.Fatalf("dry-run wrote a deployed fixture: %v", err)
	}
}

func TestAIHooksStatusReportsUnmanagedCallersAndEmptySourceDir(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	home := t.TempDir()
	hooksDir := filepath.Join(home, ".claude", "hooks")
	localFile := filepath.Join(hooksDir, "local.sh")
	jsFile := filepath.Join(hooksDir, "lib", "fixture.js")
	writeCLITestFile(t, localFile, "#!/bin/sh\nexit 0\n")
	writeCLITestFile(t, jsFile, "// fixture\n")
	if err := os.Chmod(localFile, 0o755); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	missingBinary := filepath.Join(home, "absent", "hook-runner")
	settingsBody := fmt.Sprintf(`{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":%q},{"type":"command","command":%q}]}]}}`, localFile, missingBinary+" "+jsFile)
	writeCLITestFile(t, settingsPath, settingsBody)

	out, stderr, err := runDotForTest("--home", home, "ai", "hooks", "status")
	if err != nil {
		t.Fatalf("hooks status: %v\nstdout=%s\nstderr=%s", err, out, stderr)
	}
	for _, want := range []string{
		"no hook sources found; source directory: " + filepath.Join(home, ".config", "dotfiles", "claude", "hooks"),
		"unmanaged file: " + localFile,
		"unmanaged file: " + jsFile,
		"called by " + settingsPath,
		"command binary missing: " + missingBinary,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("status output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "local hook") {
		t.Fatalf("status still classifies an unmanaged file as a special local hook:\n%s", out)
	}
}

func TestAIHooksTestReportsResultsAndFailsOnProblem(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	home := t.TempDir()
	sourceDir := filepath.Join(home, ".config", "dotfiles", "claude", "hooks")
	writeCLITestFile(t, filepath.Join(sourceDir, "passing.sh"), "#!/bin/bash\n# dot-hook: event=SessionStart matcher=startup timeout=5\nprintf '{\"ok\":true}'\n")
	writeCLITestFile(t, filepath.Join(sourceDir, "failing.sh"), "#!/bin/bash\n# dot-hook: event=PreToolUse matcher=Bash timeout=5\necho fixture problem >&2\nexit 1\n")

	out, stderr, err := runDotForTest("--home", home, "ai", "hooks", "test")
	if err == nil {
		t.Fatalf("hooks test succeeded despite a failing fixture\nstdout=%s\nstderr=%s", out, stderr)
	}
	for _, want := range []string{"passing      pass", "failing      fail:", "fixture problem"} {
		if !strings.Contains(out, want) {
			t.Errorf("hooks test output missing %q:\n%s", want, out)
		}
	}
}

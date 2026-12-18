package cli

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGrokRulesPreviews(t *testing.T) {
	offlineToolingHost(t)
	home := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GROK_HOME", t.TempDir())
	t.Setenv("COLUMNS", "")
	t.Setenv("DOTFILES_PROFILE", "")
	t.Setenv("DOTFILES_NAME", "Fixture")
	t.Setenv("DOTFILES_EMAIL", "fixture@example.invalid")
	cfg := writeAgentsConfig(t, home, "grok")
	const block = "<!-- dotfiles:asuite:alean:start -->\nrules\n<!-- dotfiles:asuite:alean:end -->\n"
	writeCLITestFile(t, ssotFor(t, home), "# shared\n\n"+block)
	rules := filepath.Join(home, ".grok", "rules", "dotfiles.md")
	claude := filepath.Join(home, ".claude", "CLAUDE.md")
	run := func(args ...string) string {
		t.Helper()
		out, stderr, err := runDotForTest(append([]string{"--home", home, "--config", cfg}, args...)...)
		if err != nil {
			t.Fatalf("%v: %v\n%s\n%s", args, err, stderr, out)
		}
		return out
	}
	check := func(drift, verb string) {
		t.Helper()
		status := run("ai", "agents", "status")
		for _, want := range []string{rules, drift, "grok reads " + claude + " through its Claude compat"} {
			if !strings.Contains(status, want) {
				t.Errorf("status missing %q: %s", want, status)
			}
		}
		for _, args := range [][]string{{"apply", "--module", "ai", "--dry-run", "--yes"}, {"diff", "--module", "ai"}} {
			want := "grok (" + drift + ")"
			if drift == "removal-pending" {
				want = "remove obsolete Grok rules " + rules
			}
			if out := run(args...); !strings.Contains(out, want) {
				t.Errorf("missing pending Grok change for %v: %s", args, out)
			}
		}
		if out := run("ai", "agents", "apply", "--tool", "grok", "--dry-run"); !strings.Contains(out, verb) || !strings.Contains(out, rules) {
			t.Errorf("missing %q for %s: %s", verb, rules, out)
		}
	}
	check("target-missing", "would write")
	if _, err := os.Stat(rules); !os.IsNotExist(err) {
		t.Fatal("preview created the rules file")
	}
	run("ai", "agents", "apply", "--tool", "grok")
	body := readFile(t, rules)
	if !strings.HasSuffix(body, block) || strings.Contains(body, "# shared") {
		t.Fatalf("unexpected rules: %q", body)
	}
	if _, err := os.Stat(claude); !os.IsNotExist(err) {
		t.Fatal("single-tool apply also wrote Claude")
	}
	writeCLITestFile(t, ssotFor(t, home), "# shared\n")
	check("removal-pending", "would remove")
	if readFile(t, rules) != body {
		t.Fatal("preview changed rules")
	}
	if out := run("ai", "agents", "apply", "--tool", "grok"); !strings.Contains(out, "removed") {
		t.Fatalf("missing removal message: %s", out)
	}
	if _, err := os.Stat(rules); !os.IsNotExist(err) {
		t.Fatalf("rules survived removal: %v", err)
	}
	audit, stderr, err := runDotForTest("--home", home, "ai", "audit", "tail", "1")
	if err != nil || !strings.Contains(audit, "\"type\":\"ai.agents.apply\"") ||
		!strings.Contains(audit, "\"tool\":\"grok\"") || !strings.Contains(audit, "\"removed\":true") {
		t.Fatalf("missing Grok removal in audit: %v, %s, %s", err, stderr, audit)
	}
}

func TestSuiteBlockOutputCapsIOCopy(t *testing.T) {
	const limit = 16 << 20
	var out suiteBlockOutput
	source := struct{ io.Reader }{strings.NewReader(strings.Repeat("x", limit+1))}
	n, err := io.Copy(&out, source)
	if err == nil || !strings.Contains(err.Error(), "exceeds 16 MiB") || n != limit || out.buffer.Len() != limit {
		t.Fatalf("io.Copy = %d, %v; captured %d bytes", n, err, out.buffer.Len())
	}
}

func TestAgentsApplyUsesSuiteAndMinimumFromDotfilesHome(t *testing.T) {
	actual, override := t.TempDir(), t.TempDir()
	t.Setenv("HOME", actual)
	t.Setenv("DOTFILES_HOME", override)
	t.Setenv("PATH", t.TempDir())
	writeCLITestFile(t, filepath.Join(override, ".config/dotfiles/config.yaml"), "modules:\n  ai:\n    suite_min_version: 0.1.4\n")
	writeCLITestFile(t, ssotFor(t, override), "# override\n")
	writeCLITestFile(t, ssotFor(t, actual), "# actual\n")
	binary := filepath.Join(override, ".local/share/dotfiles/asuite/bin/asuite")
	writeSuite := func(version string) {
		t.Helper()
		writeCLITestFile(t, binary, strings.ReplaceAll("#!/bin/sh\nif [ \"$1\" = --version ]; then printf 'asuite 0.1.4\\n'; else printf '%s\\n' '[{\"tool\":\"amem\",\"text\":\"from override\"}]'; fi\n", "0.1.4", version))
		if err := os.Chmod(binary, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeSuite("0.1.3")
	out, stderr, err := runDotForTest("ai", "agents", "apply", "--tool", "codex")
	if err != nil || !strings.Contains(out+stderr, "older than required 0.1.4") ||
		readFile(t, ssotFor(t, override)) != "# override\n" {
		t.Fatalf("apply below minimum = %q %q, %v", out, stderr, err)
	}
	writeSuite("0.1.4")
	if out, stderr, err := runDotForTest("ai", "agents", "apply", "--tool", "codex"); err != nil {
		t.Fatalf("apply = %q %q, %v", out, stderr, err)
	}
	status, stderr, err := runDotForTest("ai", "agents", "status")
	if err != nil || !strings.Contains(status, ssotFor(t, override)) || strings.Contains(status, ssotFor(t, actual)) {
		t.Fatalf("status = %q %q, %v", status, stderr, err)
	}
	if !strings.Contains(readFile(t, ssotFor(t, override)), "from override") || readFile(t, ssotFor(t, actual)) != "# actual\n" {
		t.Fatal("apply did not use the requested home")
	}
}

func TestAgentsApplyReportsSuiteOutputOverflow(t *testing.T) {
	home, actual := t.TempDir(), t.TempDir()
	t.Setenv("HOME", actual)
	t.Setenv("PATH", t.TempDir())
	writeCLITestFile(t, ssotFor(t, home), "# unchanged\n")
	binary := filepath.Join(home, ".local/share/dotfiles/asuite/bin/asuite")
	writeCLITestFile(t, binary, "#!/bin/sh\nif [ \"$1\" = --version ]; then printf 'asuite 0.1.3\\n'; else /usr/bin/head -c 16777217 /dev/zero; exit 1; fi\n")
	if err := os.Chmod(binary, 0o700); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := runDotForTest("--home", home, "ai", "agents", "apply", "--tool", "codex")
	if err != nil || !strings.Contains(out+stderr, "asuite blocks report exceeds 16 MiB") ||
		readFile(t, ssotFor(t, home)) != "# unchanged\n" {
		t.Fatalf("apply = %q %q, %v", out, stderr, err)
	}
	if got := treeOf(t, actual); len(got) != 0 {
		t.Fatal("process home changed")
	}
}

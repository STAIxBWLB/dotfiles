package cli

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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

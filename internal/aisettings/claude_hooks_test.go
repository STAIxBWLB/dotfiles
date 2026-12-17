package aisettings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dotexec "github.com/STAIxBWLB/dotfiles/internal/exec"
)

func TestClaudeHooksPrivateSources(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home dir")
	src := filepath.Join(home, ClaudeHooksSourceRelPath)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(src, 0o755))
	must(os.MkdirAll(filepath.Join(home, ".claude", "hooks"), 0o755))
	must(os.WriteFile(filepath.Join(src, "ok.sh"), []byte("#!/bin/bash\n# dot-hook: event=SessionStart matcher=startup timeout=5\ncat >/dev/null\n"), 0o644))
	must(os.WriteFile(filepath.Join(src, "noisy.sh"), []byte("#!/bin/bash\n# dot-hook: event=PreToolUse matcher=Bash timeout=5\necho oops >&2\n"), 0o644))
	// SessionStart's matcher selects the input source dot hooks test sends.
	must(os.WriteFile(filepath.Join(src, "resume.sh"), []byte("#!/bin/bash\n# dot-hook: event=SessionStart matcher=resume timeout=5\ngrep -q '\"source\":\"resume\"' || exit 3\n"), 0o644))
	must(os.WriteFile(filepath.Join(home, ".claude", "hooks", "local.sh"), []byte("#!/bin/bash\n"), 0o755))
	settings := filepath.Join(home, ".claude", "settings.json")
	orig := "{\n  \"model\": \"x\",\n  \"hooks\": {\n    \"SessionStart\": [\n      {\n        \"matcher\": \"startup\",\n        \"hooks\": [\n          {\n            \"type\": \"command\",\n            \"command\": \"bash ~/.claude/hooks/ok.sh\"\n          }\n        ]\n      }\n    ],\n    \"Stop\": [\n      {\n        \"hooks\": [\n          {\n            \"type\": \"command\",\n            \"command\": \"'" + filepath.Join(home, ".claude/hooks/gone.sh") + "' # dot-hook:gone\"\n          }\n        ]\n      }\n    ]\n  },\n  \"theme\": \"dark\"\n}\n"
	must(os.WriteFile(settings, []byte(orig), 0o644))

	var out bytes.Buffer
	m := &ClaudeHooksManager{Runner: dotexec.NewRunner(false, slog.Default()), HomeDir: home, Out: &out}
	t.Setenv("XDG_CONFIG_HOME", "")

	checks, err := m.Test()
	must(err)
	got := map[string]string{}
	for _, c := range checks {
		got[c.Name] = c.Problem
	}
	if got["ok"] != "" || got["resume"] != "" || !strings.Contains(got["noisy"], "stderr") {
		t.Fatalf("Test() = %v", got)
	}

	if _, err := m.Apply(false); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(settings)
	s := string(raw)
	if !strings.Contains(s, "# dot-hook:ok") || !strings.Contains(s, "# dot-hook:noisy") || strings.Contains(s, "dot-hook:gone") {
		t.Fatalf("settings after apply:\n%s", s)
	}
	// An interpreter registration is adopted in place, not duplicated.
	if strings.Count(s, "hooks/ok.sh") != 1 {
		t.Fatalf("ok.sh registered more than once:\n%s", s)
	}
	if !strings.HasPrefix(s, "{\n  \"model\": \"x\",") || !strings.HasSuffix(s, "  \"theme\": \"dark\"\n}\n") {
		t.Fatalf("content outside hooks changed:\n%s", s)
	}
	if !strings.Contains(out.String(), "-") {
		t.Fatalf("no diff printed before write")
	}
	if fi, err := os.Stat(filepath.Join(home, ".claude", "hooks", "ok.sh")); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("deployed ok.sh: %v %v", fi, err)
	}

	st, err := m.Status()
	must(err)
	for _, sc := range st.Scripts {
		if sc.State != "in-sync" {
			t.Fatalf("%s %s after apply", sc.Name, sc.State)
		}
	}
	if len(st.Unmanaged) != 1 || filepath.Base(st.Unmanaged[0].Path) != "local.sh" {
		t.Fatalf("unmanaged = %+v", st.Unmanaged)
	}

	// A matching copy that lost its exec bit is repaired without --force.
	okPath := filepath.Join(home, ".claude", "hooks", "ok.sh")
	must(os.Chmod(okPath, 0o644))
	if st, _ = m.Status(); st.Scripts[1].State != "not-executable" {
		t.Fatalf("ok state = %s with mode 0644", st.Scripts[1].State)
	}
	_, err = m.Apply(false)
	must(err)
	if fi, _ := os.Stat(okPath); fi.Mode().Perm() != 0o755 {
		t.Fatalf("mode repair: mode %v", fi.Mode())
	}

	// Adoption covers only the script run directly or by bash, sh or zsh.
	for cmd, want := range map[string]bool{
		"~/.claude/hooks/ok.sh":              true,
		"bash '" + okPath + "'":              true,
		"/bin/zsh $HOME/.claude/hooks/ok.sh": true,
		"sha256sum ~/.claude/hooks/ok.sh":    false,
		"bash ~/.claude/hooks/ok.sh --x":     false,
	} {
		if m.commandRuns(cmd, okPath) != want {
			t.Fatalf("commandRuns(%q) != %v", cmd, want)
		}
	}
	// A null deploy record reads as empty.
	saved, _ := os.ReadFile(m.statePath())
	must(os.WriteFile(m.statePath(), []byte("null\n"), 0o644))
	if m.readState() == nil {
		t.Fatal("null deploy record read as nil")
	}
	must(os.WriteFile(m.statePath(), saved, 0o644))

	// A bare name is looked up on PATH; shell keywords and builtins count.
	// A path with an apostrophe round-trips through the generated quoting.
	if got := commandBinary(`'/a/it'\''s/x.sh' # dot-hook:x`, home); got != "/a/it's/x.sh" {
		t.Fatalf("commandBinary = %q", got)
	}
	if _, err := parseHookHeader([]byte("# dot-hook: event=Stop timeout=5\n")); err == nil {
		t.Fatal("header without matcher= was accepted")
	}
	// A dry run executes no hook.
	m.Runner = dotexec.NewRunner(true, slog.Default())
	if checks, err := m.Test(); err != nil || !checks[0].Skipped {
		t.Fatalf("dry-run Test = %+v, %v", checks, err)
	}
	m.Runner = dotexec.NewRunner(false, slog.Default())
	if m.binaryExists("no-such-dot-hook-binary --x") || !m.binaryExists("if true; then :; fi") || !m.binaryExists("cat") {
		t.Fatal("binaryExists misjudged a bare name")
	}

	// An edited source leaves even an unedited deployed copy alone without --force (AC5).
	must(os.WriteFile(filepath.Join(src, "ok.sh"), []byte("#!/bin/bash\n# dot-hook: event=SessionStart matcher=startup timeout=5\ncat >/dev/null; exit 0\n"), 0o644))
	st, _ = m.Status()
	for _, sc := range st.Scripts {
		if sc.Name == "ok" && sc.State != "outdated" {
			t.Fatalf("ok %s after source edit", sc.State)
		}
	}
	// A hand-edited deployed copy is refused without --force, and the
	// apply writes nothing at all.
	noisyPath := filepath.Join(home, ".claude", "hooks", "noisy.sh")
	must(os.WriteFile(noisyPath, []byte("#!/bin/bash\n"), 0o755))
	before, _ := os.ReadFile(settings)
	okBefore, _ := os.ReadFile(okPath)
	var stop *ClaudeHooksBlockedError
	_, err = m.Apply(false)
	if !errors.As(err, &stop) || len(stop.Refused) != 2 || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("refused apply err = %v", err)
	}
	unchanged := func(what string) {
		t.Helper()
		after, _ := os.ReadFile(settings)
		okAfter, _ := os.ReadFile(okPath)
		if !bytes.Equal(before, after) || !bytes.Equal(okBefore, okAfter) {
			t.Fatalf("%s: apply wrote despite a stop", what)
		}
	}
	unchanged("refused")

	// A symlinked deployment path stops even a forced apply.
	outside := filepath.Join(t.TempDir(), "outside.sh")
	must(os.WriteFile(outside, []byte("keep\n"), 0o644))
	must(os.Remove(noisyPath))
	must(os.Symlink(outside, noisyPath))
	_, err = m.Apply(true)
	if !errors.As(err, &stop) || len(stop.Blocked) != 1 || !strings.Contains(err.Error(), "remove or replace") {
		t.Fatalf("symlink apply err = %v", err)
	}
	if got, _ := os.ReadFile(outside); string(got) != "keep\n" {
		t.Fatalf("symlink target written: %q", got)
	}
	unchanged("symlink")

	// A copy edited after preflight stops the apply instead of being overwritten.
	must(os.Remove(noisyPath))
	must(os.WriteFile(noisyPath, []byte("#!/bin/bash\n"), 0o755))
	raced := false
	m.Out = writerFunc(func(p []byte) (int, error) {
		if !raced {
			raced = true
			must(os.WriteFile(okPath, []byte("#!/bin/bash\n# edited meanwhile\n"), 0o755))
		}
		return len(p), nil
	})
	_, err = m.Apply(true)
	m.Out = &out
	if !errors.As(err, &stop) || len(stop.Refused) != 1 {
		t.Fatalf("race apply err = %v", err)
	}
	if got, _ := os.ReadFile(noisyPath); string(got) != "#!/bin/bash\n" {
		t.Fatalf("noisy.sh written during a stopped apply: %q", got)
	}

	// Settings in another JSON layout are refused, not reformatted.
	must(os.WriteFile(settings, []byte(`{"model":"x"}`), 0o644))
	if _, err := m.Apply(true); err == nil || !strings.Contains(err.Error(), "2-space") {
		t.Fatalf("compact layout err = %v", err)
	}

	// A hook that leaves a background child still times out.
	must(os.WriteFile(filepath.Join(src, "ok.sh"), []byte("#!/bin/bash\n# dot-hook: event=SessionStart matcher=startup timeout=1\nsleep 30 &\nsleep 30\n"), 0o644))
	start := time.Now()
	checks, err = m.Test()
	must(err)
	if time.Since(start) > 5*time.Second || checks[1].Name != "ok" || !strings.Contains(checks[1].Problem, "within") {
		t.Fatalf("timeout checks = %+v after %s", checks, time.Since(start))
	}
	must(os.WriteFile(filepath.Join(src, "ok.sh"), []byte("#!/bin/bash\n# dot-hook: event=SessionStart matcher=startup timeout=5\ncat >/dev/null; exit 0\n"), 0o644))

	// A source without a header is an error naming the file.
	must(os.WriteFile(filepath.Join(src, "bad.sh"), []byte("#!/bin/bash\n"), 0o644))
	if _, err := m.Status(); err == nil || !strings.Contains(err.Error(), "bad.sh") {
		t.Fatalf("bad header err = %v", err)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// A home path holding glob characters must still find Orca profile settings.
func TestClaudeHookTargetsEscapeHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "a[b]*")
	settings := filepath.Join(home, orcaProfilesDir, "p1", "home", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settings), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := (&ClaudeHooksManager{HomeDir: home}).Targets()
	if len(got) != 2 || got[1] != settings {
		t.Fatalf("Targets = %q; want the Orca profile settings %s", got, settings)
	}
}

func TestClaudeHooksSessionStartRetirement(t *testing.T) {
	home := t.TempDir()
	m := &ClaudeHooksManager{
		Runner: dotexec.NewRunner(false, slog.Default()), HomeDir: home, ExplicitHome: true,
	}
	source := filepath.Join(home, ClaudeHooksSourceRelPath, "summary.sh")
	deployed := filepath.Join(home, ".claude", "hooks", "summary.sh")
	backup := filepath.Join(home, "summary.sh")
	const script = "#!/bin/sh\n# dot-hook: event=SessionStart matcher=startup|compact timeout=5\nexit 0\n"
	mustWriteFile(t, source, script)

	// The two profiles differ so copying one over the other cannot pass.
	profiles := map[string]string{
		filepath.Join(home, ".claude", "settings.json"):                     "light",
		filepath.Join(home, orcaProfilesDir, "p1", "home", "settings.json"): "dark",
	}
	settings := func(theme string, managed bool) string {
		t.Helper()
		extra := ""
		if managed {
			extra = fmt.Sprintf(`,{"matcher":"startup|compact","hooks":[{"type":"command","command":%q,"timeout":5}]}`,
				claudeHookCommand(deployed, "summary"))
		}
		raw := fmt.Sprintf(`{"theme":%q,"hooks":{
			"SessionStart":[{"matcher":"*","hooks":[{"type":"command","command":"amem hook SessionStart"}]}%s],
			"Stop":[{"hooks":[{"type":"command","command":"echo keep"}]}]}}`, theme, extra)
		var buf bytes.Buffer
		if err := json.Indent(&buf, []byte(raw), "", "  "); err != nil {
			t.Fatal(err)
		}
		return buf.String() + "\n"
	}
	for path, theme := range profiles {
		mustWriteFile(t, path, settings(theme, false))
	}
	apply := func(phase string, managed bool) []string {
		t.Helper()
		result, err := m.Apply(false)
		if err != nil {
			t.Fatalf("%s: %v", phase, err)
		}
		for path, theme := range profiles {
			if got, want := snapshotFile(t, path).body, settings(theme, managed); got != want {
				t.Fatalf("%s: %s = %s, want %s", phase, path, got, want)
			}
		}
		if got := snapshotFile(t, deployed).body; got != script {
			t.Fatalf("%s: deployed copy changed or disappeared", phase)
		}
		return result.Written
	}

	apply("initial", true)
	if err := os.Rename(source, backup); err != nil {
		t.Fatal(err)
	}
	apply("retire", false)
	if written := apply("repeat", false); len(written) != 0 {
		t.Fatalf("second apply wrote %v", written)
	}
	st, err := m.Status()
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Unmanaged) != 1 || st.Unmanaged[0].Path != deployed || len(st.Unmanaged[0].RegisteredIn) != 0 {
		t.Fatalf("want one unregistered copy, got %+v", st.Unmanaged)
	}
	if err := os.Rename(backup, source); err != nil {
		t.Fatal(err)
	}
	apply("rollback", true)
	st, err = m.Status()
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Unmanaged) != 0 || len(st.Scripts) != 1 || st.Scripts[0].State != "in-sync" {
		t.Fatalf("rollback did not restore management: %+v", st)
	}
}

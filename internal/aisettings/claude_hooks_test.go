package aisettings

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	must(os.WriteFile(filepath.Join(home, ".claude", "hooks", "local.sh"), []byte("#!/bin/bash\n"), 0o755))
	settings := filepath.Join(home, ".claude", "settings.json")
	orig := "{\n  \"model\": \"x\",\n  \"hooks\": {\n    \"SessionStart\": [\n      {\n        \"matcher\": \"startup\",\n        \"hooks\": [\n          {\n            \"type\": \"command\",\n            \"command\": \"~/.claude/hooks/ok.sh\"\n          }\n        ]\n      }\n    ],\n    \"Stop\": [\n      {\n        \"hooks\": [\n          {\n            \"type\": \"command\",\n            \"command\": \"'" + filepath.Join(home, ".claude/hooks/gone.sh") + "' # dot-hook:gone\"\n          }\n        ]\n      }\n    ]\n  },\n  \"theme\": \"dark\"\n}\n"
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
	if got["ok"] != "" || !strings.Contains(got["noisy"], "stderr") {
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

	// An edited source updates an unedited deployed copy without --force.
	must(os.WriteFile(filepath.Join(src, "ok.sh"), []byte("#!/bin/bash\n# dot-hook: event=SessionStart matcher=startup timeout=5\ncat >/dev/null; exit 0\n"), 0o644))
	st, _ = m.Status()
	for _, sc := range st.Scripts {
		if sc.Name == "ok" && sc.State != "outdated" {
			t.Fatalf("ok %s after source edit", sc.State)
		}
	}
	// A hand-edited deployed copy is refused without --force.
	must(os.WriteFile(filepath.Join(home, ".claude", "hooks", "noisy.sh"), []byte("#!/bin/bash\n"), 0o755))
	res, err := m.Apply(false)
	must(err)
	if len(res.Refused) != 1 || filepath.Base(res.Refused[0]) != "noisy.sh" {
		t.Fatalf("refused = %v", res.Refused)
	}

	// A source without a header is an error naming the file.
	must(os.WriteFile(filepath.Join(src, "bad.sh"), []byte("#!/bin/bash\n"), 0o644))
	if _, err := m.Status(); err == nil || !strings.Contains(err.Error(), "bad.sh") {
		t.Fatalf("bad header err = %v", err)
	}
}

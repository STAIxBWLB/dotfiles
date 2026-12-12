package aisettings

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	dotexec "github.com/STAIxBWLB/dotfiles/internal/exec"
)

// A hook that needs an event's own fields passes dot ai hooks test, and the
// header's matcher picks the value of the field that event matches on.
func TestClaudeHookSamplesPerEvent(t *testing.T) {
	home := t.TempDir()
	src := filepath.Join(home, ClaudeHooksSourceRelPath)
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	cases := []struct{ event, matcher, want string }{
		{"UserPromptSubmit", "*", `"prompt":"[^"]+"`},
		{"SessionEnd", "*", `"reason":"other"`},
		{"SessionEnd", "logout", `"reason":"logout"`},
		{"SessionStart", "*", `"source":"startup"`},
		{"SessionStart", "resume|fork", `"seconds_since_last_response":[0-9]+.*"source":"resume"`},
		{"PreToolUse", "Write|Edit", `"content":"".*"tool_name":"Write"`},
		{"PreToolUse", "*", `"command":"true".*"tool_name":"Bash"`},
		{"PreToolUse", "^(Edit|Write)$", `"old_string":.*"tool_name":"Edit"`},
		{"PostToolUse", "mcp__memory__.*", `"mcp_server":\{"name":"memory".*"tool_name":"mcp__memory__example".*"tool_response":\[\{"text":"[^"]+","type":"text"`},
		{"PermissionDenied", "Bash", `"reason":"[^"]+".*"tool_name":"Bash"`},
		{"Notification", "idle_prompt", `"notification_type":"idle_prompt"`},
		{"SubagentStop", "^my-plugin:reviewer$", `"agent_type":"my-plugin:reviewer".*"last_assistant_message":`},
		{"Stop", "*", `"last_assistant_message":"[^"]+".*"stop_hook_active":false`},
		{"PreCompact", "auto", `"trigger":"auto"`},
		{"PreModelSwitch", ".*haiku.*", `"to_model":"claude-haiku-4-5"`},
		{"ConfigChange", "user_settings", `"file_path":"[^"]+/\.claude/settings\.json".*"source":"user_settings"`},
		{"ConfigChange", "local_settings", `"file_path":"[^"]+/settings\.local\.json"`},
		{"ConfigChange", "policy_settings", `"file_path":"[^"]+/managed-settings\.json"`},
		{"ConfigChange", "skills", `"file_path":"[^"]+/SKILL\.md"`},
		{"InstructionsLoaded", "path_glob_match", `"globs":\["[^"]+"\].*"trigger_file_path":"[^"]+"`},
		{"InstructionsLoaded", "include", `"parent_file_path":"[^"]+"`},
		{"FileChanged", ".envrc|.env", `"event":"change".*"file_path":"[^"]*/\.envrc"`},
		{"PostToolUse", "Write", `"tool_response":\{"filePath":"[^"]+","type":"create"\}`},
		{"StopFailure", "no-such|server_error", `"error":"server_error"`},
		{"FileChanged", `^\.envrc$`, `"file_path":"[^"]*/\.envrc"`},
		{"FileChanged", `^data\.csv$`, `"file_path":"[^"]*/data\.csv"`},
		{"FileChanged", "data.csv", `"file_path":"[^"]*/data\.csv"`},
		{"NotAnEvent", "Foo|Bar", `"source":"startup".*"file_path":.*"tool_name":"Foo"`},
	}
	for i, c := range cases {
		body := fmt.Sprintf("#!/bin/bash\n# dot-hook: event=%s matcher=%s timeout=5\ngrep -qE '%s' || exit 3\n", c.event, c.matcher, c.want)
		if err := os.WriteFile(filepath.Join(src, fmt.Sprintf("h%02d.sh", i)), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// CwdChanged runs in the directory it reports.
	cases = append(cases, struct{ event, matcher, want string }{"CwdChanged", "*", "cwd"})
	body := "#!/bin/bash\n# dot-hook: event=CwdChanged matcher=* timeout=5\n" +
		"in=$(cat)\n[[ $in == *\"\\\"cwd\\\":\\\"$PWD\\\"\"* && $in == *\"\\\"new_cwd\\\":\\\"$PWD\\\"\"* ]] || exit 3\n"
	if err := os.WriteFile(filepath.Join(src, "z.sh"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	m := &ClaudeHooksManager{Runner: dotexec.NewRunner(false, slog.Default()), HomeDir: home}
	checks, err := m.Test()
	if err != nil || len(checks) != len(cases) {
		t.Fatalf("Test() = %+v, %v", checks, err)
	}
	for i, c := range checks {
		if c.Problem != "" {
			t.Errorf("%s matcher=%s: %s", cases[i].event, cases[i].matcher, c.Problem)
		}
	}
}

// Every path a sample names exists, so a hook that reads it does not fail.
func TestClaudeHookSamplePathsExist(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "a file.txt")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for event, field := range map[string]string{
		"InstructionsLoaded": "file_path", "ConfigChange": "file_path", "FileChanged": "file_path",
		"CwdChanged": "new_cwd", "DirectoryAdded": "directory", "WorktreeRemove": "worktree_path",
		"SubagentStop": "agent_transcript_path",
	} {
		in, err := claudeHookSample(event, "*", home, file, file)
		if err != nil {
			t.Fatalf("%s: %v", event, err)
		}
		p, _ := in[field].(string)
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s %s: %v", event, field, err)
		}
	}
}

// Claude Code reads a WorktreeCreate command hook's stdout as a path.
func TestClaudeHookWorktreeCreateOutput(t *testing.T) {
	home := t.TempDir()
	for body, ok := range map[string]bool{
		"echo banner; echo \"$PWD/wt\"": true,
		"echo wt":                       true,
		"echo '{wt'":                    true,
		"echo '{}'":                     false,
		"echo banner; echo '[]'":        false,
		"printf '{\n}\n'":               false,
		"true":                          false,
	} {
		source := filepath.Join(t.TempDir(), "h.sh")
		if err := os.WriteFile(source, []byte(body+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		got := runHookOnce(claudeHook{event: "WorktreeCreate", source: source, timeout: 5}, home, home, nil)
		if (got == "") != ok {
			t.Errorf("%q: problem = %q, want pass %v", body, got, ok)
		}
	}
}

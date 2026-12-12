package aisettings

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// claudeHookSample builds the stdin JSON `dot ai hooks test` sends for an
// event, with the fields https://code.claude.com/docs/en/hooks documents for
// it. The header's matcher selects the value of the field that event matches
// on. Every file and directory the input names exists under home. An event
// this does not know gets the generic input.
func claudeHookSample(event, matcher, home, transcript, file string) (map[string]any, error) {
	in := map[string]any{
		"session_id": "dot-hooks-test", "transcript_path": transcript, "cwd": home,
		"hook_event_name": event,
	}
	set := func(fields map[string]any) {
		for k, v := range fields {
			in[k] = v
		}
	}
	// match sets the field the matcher filters on; known[0] is the default.
	match := func(field string, known ...string) {
		exact := exactMatcher
		if event == "StopFailure" {
			exact = narrowExactMatcher
		}
		in[field] = sampleMatch(matcher, exact, known)
	}
	var fsErr error
	mkdir := func(rel string) string {
		p := filepath.Join(home, rel)
		if err := os.MkdirAll(p, 0o755); err != nil {
			fsErr = err
		}
		return p
	}
	touch := func(rel, content string) string {
		p := filepath.Join(home, rel)
		mkdir(filepath.Dir(rel))
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			fsErr = err
		}
		return p
	}

	switch event {
	case "SessionStart":
		match("source", "startup", "resume", "clear", "compact", "fork")
		in["model"] = "claude-opus-5"
		if in["source"] == "resume" || in["source"] == "fork" {
			set(map[string]any{
				"seconds_since_last_response": 5400, "context_tokens": 182340,
				"prompt_cache_likely_expired": true, "estimated_cache_write_usd": 1.1396,
			})
		}
	case "Setup":
		match("trigger", "init", "maintenance")
	case "InstructionsLoaded":
		match("load_reason", "session_start", "nested_traversal", "path_glob_match", "include", "compact")
		set(map[string]any{"file_path": touch("CLAUDE.md", ""), "memory_type": "Project"})
		switch in["load_reason"] {
		case "nested_traversal":
			in["trigger_file_path"] = file
		case "path_glob_match":
			set(map[string]any{"globs": []any{"**/*.txt"}, "trigger_file_path": file})
		case "include":
			in["file_path"], in["parent_file_path"] = touch("included.md", ""), in["file_path"]
		}
	case "UserPromptSubmit":
		set(map[string]any{"permission_mode": "default", "prompt": "Say hello"})
	case "UserPromptExpansion":
		match("command_name", "example-skill")
		set(map[string]any{
			"permission_mode": "default", "expansion_type": "slash_command", "command_args": "arg1 arg2",
			"command_source": "userSettings", "prompt": "/" + in["command_name"].(string) + " arg1 arg2",
		})
	case "PreSkillShellCommand":
		match("tool_name", "Bash", "PowerShell")
		set(map[string]any{
			"permission_mode": "default", "tool_input": map[string]any{"command": "true"}, "tool_use_id": "toolu_dot_hooks_test",
			"command_name": "example-skill", "command_source": "userSettings", "invoked_by": "user",
		})
	case "MessageDisplay":
		set(map[string]any{
			"turn_id": "0c9e6a2f-7d41-4f4e-9a15-3f4f7c2b8d10", "message_id": "5b2a9c8e-1f63-4d8a-b7c4-9e0d2a6f1c3b",
			"index": 0, "final": false, "delta": "Hello\n",
		})
	case "PreToolUse", "PermissionRequest", "PermissionDenied", "PostToolUse", "PostToolUseFailure":
		match("tool_name", "Bash", "Edit", "Write", "Read", "Glob", "Grep", "WebFetch", "WebSearch", "Agent",
			"PowerShell", "AskUserQuestion", "ExitPlanMode", "mcp__example__tool")
		tool := in["tool_name"].(string)
		set(map[string]any{"permission_mode": "default", "tool_input": sampleToolInput(tool, home, file)})
		if rest, ok := strings.CutPrefix(tool, "mcp__"); ok {
			server, _, _ := strings.Cut(rest, "__")
			in["mcp_server"] = map[string]any{"name": server, "source": "user"}
		}
		if event != "PermissionRequest" {
			in["tool_use_id"] = "toolu_dot_hooks_test"
		}
		switch event {
		case "PermissionRequest":
			in["permission_suggestions"] = []any{}
		case "PermissionDenied":
			set(map[string]any{"permission_mode": "auto", "reason": "[Irreversible Local Destruction]"})
		case "PostToolUse":
			set(map[string]any{"tool_response": sampleToolResponse(tool, file), "duration_ms": 12})
		case "PostToolUseFailure":
			set(map[string]any{"error": "Exit code 1", "is_interrupt": false, "duration_ms": 12})
		}
	case "PostToolBatch":
		set(map[string]any{"permission_mode": "default", "tool_calls": []any{map[string]any{
			"tool_name": "Read", "tool_input": sampleToolInput("Read", home, file),
			"tool_use_id": "toolu_dot_hooks_test", "tool_response": "",
		}}})
	case "Notification":
		match("notification_type", "permission_prompt", "idle_prompt", "auth_success", "auth_storage_failure",
			"elicitation_dialog", "elicitation_url_dialog", "elicitation_complete", "elicitation_response",
			"agent_needs_input", "agent_completed", "quota_auto_resume_fired", "quota_auto_resume_stale",
			"quota_auto_resume_disabled", "plugin_notification")
		in["message"] = "Claude needs your permission"
	case "SubagentStart", "SubagentStop":
		match("agent_type", "general-purpose", "Explore", "Plan")
		in["agent_id"] = "agent-abc123"
		if event == "SubagentStop" {
			set(map[string]any{
				"permission_mode": "default", "stop_hook_active": false, "last_assistant_message": "Done.",
				"agent_transcript_path": touch(".claude/projects/a project/subagents/agent-abc123.jsonl", ""),
				"background_tasks":      []any{}, "session_crons": []any{},
			})
		}
	case "TaskCreated", "TaskCompleted":
		set(map[string]any{
			"task_id": "1", "task_subject": "Example task", "task_description": "An example",
			"teammate_name": "implementer", "team_name": "session-a1b2c3d4",
		})
		if event == "TaskCompleted" {
			in["permission_mode"] = "default"
		}
	case "TeammateIdle":
		set(map[string]any{"permission_mode": "default", "teammate_name": "researcher", "team_name": "session-a1b2c3d4"})
	case "Stop":
		set(map[string]any{
			"permission_mode": "default", "stop_hook_active": false, "last_assistant_message": "Done.",
			"background_tasks": []any{}, "session_crons": []any{},
		})
	case "StopFailure":
		match("error", "rate_limit", "authentication_failed", "oauth_org_not_allowed", "account_on_hold",
			"billing_error", "invalid_request", "model_not_found", "server_error", "max_output_tokens",
			"cloud_credential_error", "unknown")
		set(map[string]any{"error_details": "Example error", "last_assistant_message": "API Error: example"})
	case "Interrupt":
		match("source", "user", "session", "system")
		set(map[string]any{"permission_mode": "default", "reason": "stop", "via": "terminal"})
	case "ConfigChange":
		match("source", "user_settings", "project_settings", "local_settings", "policy_settings", "skills")
		switch in["source"] {
		case "local_settings":
			in["file_path"] = touch(".claude/settings.local.json", "{}\n")
		case "policy_settings":
			in["file_path"] = touch("managed/managed-settings.json", "{}\n")
		case "skills":
			in["file_path"] = touch(".claude/skills/example/SKILL.md", "---\nname: example\ndescription: An example\n---\n")
		default:
			in["file_path"] = touch(".claude/settings.json", "{}\n")
		}
	case "CwdChanged":
		dir := mkdir("a dir")
		set(map[string]any{"old_cwd": home, "new_cwd": dir, "cwd": dir})
	case "DirectoryAdded":
		match("source", "slash_command", "register_repo_root")
		in["directory"] = mkdir("a dir")
	case "FileChanged":
		// The matcher names the files to watch, |-separated and literal, and
		// then filters the changed file's basename like any other matcher.
		name, _, _ := strings.Cut(matcher, "|")
		if re, err := regexp.Compile(matcher); err != nil || !re.MatchString(name) {
			name = sampleMatch(matcher, narrowExactMatcher, []string{".envrc", ".env"})
		}
		set(map[string]any{"file_path": touch(filepath.Base(name), ""), "event": "change"})
	case "WorktreeCreate":
		in["name"] = "example"
	case "WorktreeRemove":
		in["worktree_path"] = mkdir(".claude/worktrees/example")
	case "PreCompact":
		match("trigger", "manual", "auto")
		in["custom_instructions"] = nil
	case "PostCompact":
		match("trigger", "manual", "auto")
		in["compact_summary"] = "An example summary"
	case "PreModelSwitch", "PostModelSwitch":
		match("to_model", "claude-opus-5", "claude-sonnet-5", "claude-haiku-4-5")
		set(map[string]any{
			"from_model": "claude-opus-4-6", "requested_model": in["to_model"], "source": "command",
			"context_tokens": 182340, "prompt_cache_warm": true, "cache_ttl": "5m",
			"estimated_cache_write_usd": 1.1396, "pricing": "catalog",
		})
	case "SessionEnd":
		match("reason", "other", "clear", "resume", "logout", "prompt_input_exit")
	case "Elicitation":
		match("mcp_server_name", "example")
		set(map[string]any{
			"message": "Please provide your username", "mode": "form",
			"requested_schema": map[string]any{"type": "object", "properties": map[string]any{
				"username": map[string]any{"type": "string", "title": "Username"},
			}},
		})
	case "ElicitationResult":
		match("mcp_server_name", "example")
		set(map[string]any{"action": "accept", "content": map[string]any{"username": "example"}, "mode": "form"})
	default:
		tool, _, _ := strings.Cut(matcher, "|")
		set(map[string]any{"source": "startup", "tool_name": tool, "tool_input": sampleToolInput("", home, file)})
	}
	return in, fsErr
}

// exactMatcher is the form Claude Code compares as a list of exact names;
// any other matcher is an unanchored regular expression.
var exactMatcher = regexp.MustCompile(`^[A-Za-z0-9_ ,|-]+$`)

// narrowExactMatcher is the exact form StopFailure and FileChanged use.
var narrowExactMatcher = regexp.MustCompile(`^[A-Za-z0-9_|]+$`)

// sampleMatch returns a value the matcher accepts: its first listed name, or
// for a regular expression the first known value it matches. An expression
// that matches no known value is turned into a name by dropping its anchors
// and wildcards, which covers `mcp__memory__.*` and `^plugin:agent$` but not
// groups or classes.
func sampleMatch(matcher string, exact *regexp.Regexp, known []string) string {
	if matcher == "*" {
		return known[0]
	}
	if exact.MatchString(matcher) {
		for _, name := range strings.FieldsFunc(matcher, func(r rune) bool { return r == '|' || r == ',' }) {
			if name = strings.TrimSpace(name); name != "" {
				return name
			}
		}
		return known[0]
	}
	if re, err := regexp.Compile(matcher); err == nil {
		for _, v := range known {
			if re.MatchString(v) {
				return v
			}
		}
	}
	first, _, _ := strings.Cut(matcher, "|")
	first = strings.TrimSuffix(strings.TrimPrefix(first, "^"), "$")
	return strings.NewReplacer(`\.`, ".", ".*", "example", ".+", "example").Replace(first)
}

func sampleToolInput(tool, home, file string) map[string]any {
	switch tool {
	case "Bash", "PowerShell":
		return map[string]any{"command": "true", "description": "Do nothing"}
	case "Write":
		return map[string]any{"file_path": file, "content": ""}
	case "Edit":
		return map[string]any{"file_path": file, "old_string": "a", "new_string": "b", "replace_all": false}
	case "Read":
		return map[string]any{"file_path": file}
	case "Glob":
		return map[string]any{"pattern": "**/*.txt", "path": home}
	case "Grep":
		return map[string]any{"pattern": "TODO", "path": home}
	case "WebFetch":
		return map[string]any{"url": "https://example.com/", "prompt": "Summarize the page"}
	case "WebSearch":
		return map[string]any{"query": "example"}
	case "Agent":
		return map[string]any{"prompt": "Say hello", "description": "Say hello", "subagent_type": "general-purpose"}
	case "AskUserQuestion":
		return map[string]any{"questions": []any{map[string]any{
			"question": "Which one?", "header": "Choice", "multiSelect": false,
			"options": []any{
				map[string]any{"label": "A", "description": "The first"},
				map[string]any{"label": "B", "description": "The second"},
			},
		}}}
	case "ExitPlanMode":
		return map[string]any{"plan": "## Example plan", "planFilePath": file}
	}
	return map[string]any{"command": "true", "file_path": file}
}

func sampleToolResponse(tool, file string) any {
	if strings.HasPrefix(tool, "mcp__") {
		return []any{map[string]any{"type": "text", "text": "An example result"}}
	}
	switch tool {
	case "Bash", "PowerShell":
		return map[string]any{"stdout": "", "stderr": "", "interrupted": false, "isImage": false}
	case "Write":
		return map[string]any{"filePath": file, "type": "create"}
	case "Edit":
		return map[string]any{"filePath": file}
	case "Agent":
		return map[string]any{
			"status": "completed", "agentId": "agent-abc123", "resolvedModel": "claude-opus-5",
			"content":     []any{map[string]any{"type": "text", "text": "Done."}},
			"totalTokens": 12450, "totalDurationMs": 48211, "totalToolUseCount": 7,
			"usage": map[string]any{
				"input_tokens": 8320, "output_tokens": 130,
				"cache_creation_input_tokens": 0, "cache_read_input_tokens": 4000,
			},
		}
	case "ExitPlanMode":
		return map[string]any{"plan": "## Example plan", "filePath": file}
	}
	return map[string]any{}
}

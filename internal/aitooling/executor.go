package aitooling

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/STAIxBWLB/dotfiles/internal/config"
	"github.com/STAIxBWLB/dotfiles/internal/resourceguard"
)

type command struct {
	Path       string
	Args       []string
	Env        []string
	Dir        string
	Input      []byte
	Timeout    time.Duration
	JSONStdout bool // Keep stdout separate and decode structured failures.
}
type executor func(context.Context, command) (string, error)

// Keep installer output private. Structured commands can return an error
// diagnostic separately from their JSON result.
func execute(ctx context.Context, c command) (string, error) {
	limit := c.Timeout
	if limit == 0 {
		limit = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.Path, c.Args...)
	cmd.Dir = c.Dir
	cmd.Env = c.Env
	cmd.Stdin = bytes.NewReader(c.Input)
	cmd.WaitDelay = 2 * time.Second
	var out limitedBuffer
	cmd.Stdout = &out
	var stderr diagnosticTail
	if c.JSONStdout {
		cmd.Stderr = &stderr
	} else {
		cmd.Stderr = &out
	}
	err := resourceguard.RunCommand(ctx, cmd)
	if err != nil {
		if c.JSONStdout {
			return out.String(), decodeCommandDiagnostic(filepath.Base(c.Path), err, stderr.data)
		}
		return "", fmt.Errorf("%s failed: %w", filepath.Base(c.Path), err)
	}

	return out.String(), nil
}

type diagnosticTail struct{ data []byte }

func (b *diagnosticTail) Write(p []byte) (int, error) {
	const limit = 16 << 10
	n := len(p)
	if n >= limit {
		b.data = append(b.data[:0], p[n-limit:]...)
		return n, nil
	}
	if overflow := len(b.data) + n - limit; overflow > 0 {
		b.data = b.data[:copy(b.data, b.data[overflow:])]
	}
	b.data = append(b.data, p...)
	return n, nil
}

type jsonCommandFailure struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Next    string `json:"next"`
	cause   error
}

func (d *jsonCommandFailure) Error() string {
	detail := d.cause.Error() + ": "
	if d.Code != "" {
		detail += d.Code + ": "
	}
	detail += d.Message
	if d.Next != "" {
		detail += "; next: " + d.Next
	}
	return detail
}

func (d *jsonCommandFailure) Unwrap() error { return d.cause }

func decodeCommandDiagnostic(bin string, err error, stderr []byte) error {
	cause := fmt.Errorf("%s failed: %w", bin, err)
	lines := bytes.Split(bytes.TrimSpace(stderr), []byte{'\n'})
	for i := len(lines) - 1; i >= 0; i-- {
		var d jsonCommandFailure
		if json.Unmarshal(lines[i], &d) == nil && d.valid() {
			d.cause = cause
			return &d
		}
	}
	return cause
}

func (d *jsonCommandFailure) valid() bool {
	return d.Code != "" && strings.IndexFunc(d.Code, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_'
	}) < 0 && strings.TrimSpace(d.Message) != "" &&
		strings.IndexFunc(d.Message, unicode.IsControl) < 0 && strings.IndexFunc(d.Next, unicode.IsControl) < 0
}

type limitedBuffer struct{ buffer bytes.Buffer }

func (b *limitedBuffer) String() string { return b.buffer.String() }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	remaining := (1 << 20) - b.buffer.Len()
	if remaining > 0 {
		if len(p) > remaining {
			p = p[:remaining]
		}
		_, _ = b.buffer.Write(p)
	}
	return n, nil
}
func setEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, v := range env {
		if !strings.HasPrefix(v, prefix) {
			out = append(out, v)
		}
	}
	return append(out, prefix+value)
}

// Refuse inherited relative profiles before environment substitutes managed roots.
func (e *Engine) validateProviderProfiles() error {
	if e.opts.ExplicitHome {
		return nil
	}
	for _, key := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "OPENCODE_CONFIG_DIR"} {
		if value := os.Getenv(key); value != "" && !filepath.IsAbs(value) {
			return fmt.Errorf("%s is relative; unset it or supply an absolute directory", key)
		}
	}
	return nil
}

func (e *Engine) environment() []string {
	env := os.Environ()
	if e.opts.ExplicitHome {
		// Do not let an inherited account profile redirect an explicit-home run.
		for _, k := range []string{"CODEX_HOME", "KIMI_CODE_HOME", "OPENCODE_CONFIG_DIR", "OPENCODE_CONFIG", "OPENCODE_CONFIG_CONTENT", "AGENTS_HOME", "CLAUDE_MEM_DATA_DIR", "ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GROK_DEPLOYMENT_KEY", "XAI_API_KEY", "GITHUB_TOKEN", "GH_TOKEN", "CLAUDE_CONFIG_DIR", "CLAUDE_CODE_PLUGIN_CACHE_DIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "NPM_CONFIG_PREFIX", "npm_config_prefix", "UV_TOOL_DIR", "UV_TOOL_BIN_DIR"} {
			env = setEnv(env, k, "")
		}
	}
	env = setEnv(env, "HOME", e.opts.HomeDir)
	env = setEnv(env, "CODEX_HOME", e.profile("codex"))
	env = setEnv(env, "KIMI_CODE_HOME", e.profile("kimi"))
	env = setEnv(env, "OPENCODE_CONFIG_DIR", e.profile("opencode"))
	env = setEnv(env, "CLAUDE_CONFIG_DIR", e.profile("claude"))
	env = setEnv(env, "XDG_CONFIG_HOME", config.ConfigHome(e.opts.HomeDir, e.opts.ExplicitHome))
	env = setEnv(env, "CARGO_BUILD_JOBS", "2")
	env = setEnv(env, "GOMAXPROCS", "2")
	env = setEnv(env, "CI", "1")
	env = setEnv(env, "CLAUDE_MEM_ONLINE_OPTIN", "false")
	env = setEnv(env, "PATH", e.pathEnv())
	return env
}
func (e *Engine) profile(id string) string {
	defaults := map[string]string{"claude": ".claude", "codex": ".codex", "kimi": ".kimi-code", "qwen": ".qwen", "grok": ".grok", "opencode": filepath.Join(".config", "opencode")}
	keys := map[string]string{"claude": "CLAUDE_CONFIG_DIR", "codex": "CODEX_HOME", "kimi": "KIMI_CODE_HOME", "opencode": "OPENCODE_CONFIG_DIR"}
	if !e.opts.ExplicitHome {
		if v := os.Getenv(keys[id]); filepath.IsAbs(v) {
			return v
		}
	}
	if id == "opencode" {
		return filepath.Join(config.ConfigHome(e.opts.HomeDir, e.opts.ExplicitHome), "opencode")
	}

	return filepath.Join(e.opts.HomeDir, defaults[id])
}
func (e *Engine) pathEnv() string {
	h := e.opts.HomeDir
	var dirs []string
	// fnm multishell shims disappear when the session ends. Resolve their target
	// before persisting or passing PATH to noninteractive child processes.
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if e.opts.ExplicitHome {
			actual, _ := os.UserHomeDir()
			if actual != h && strings.HasPrefix(dir, actual+string(os.PathSeparator)) {
				continue
			}
		}
		if strings.Contains(dir, "fnm_multishells") {
			if resolved, err := filepath.EvalSymlinks(dir); err == nil {
				dir = resolved
			} else {
				continue
			}
		}
		dirs = append(dirs, dir)
	}
	// Existing PATH is authoritative for provider adoption. Managed default
	// install locations are fallbacks, not a way to shadow the user's CLI.
	dirs = append(dirs, filepath.Join(h, ".local", "bin"), filepath.Join(h, ".kimi-code", "bin"), filepath.Join(h, ".grok", "bin"), filepath.Join(h, ".opencode", "bin"), filepath.Join(h, ".bun", "bin"))
	return strings.Join(dirs, string(os.PathListSeparator))
}

// FindExecutable looks up a tool using the engine's managed PATH.
func (e *Engine) FindExecutable(name string) string { return e.find(name) }

func (e *Engine) find(name string) string {
	for _, dir := range filepath.SplitList(e.pathEnv()) {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return p
		}
	}
	return ""
}
func (e *Engine) run(ctx context.Context, path string, args ...string) (string, error) {
	if err := e.validateProviderProfiles(); err != nil {
		return "", err
	}
	return e.exec(ctx, command{Path: path, Args: args, Env: e.environment(), Dir: e.opts.HomeDir})
}

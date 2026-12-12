package aisettings

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/claudecfg"
	"github.com/STAIxBWLB/dotfiles/internal/config"
	dotexec "github.com/STAIxBWLB/dotfiles/internal/exec"
	"github.com/STAIxBWLB/dotfiles/internal/fileutil"
)

// ClaudeHookTag prefixes the trailing comment on every hook command dot
// registers (`# dot-hook:<name>`). Claude Code runs hook commands through a
// shell, so the comment is inert; dot replaces only entries carrying it.
const ClaudeHookTag = "# dot-hook:"

// ClaudeHooksSourceRelPath is the private dir, relative to home, that holds
// the hook sources. The repo ships no hook content.
const ClaudeHooksSourceRelPath = ".config/dotfiles/claude/hooks"

// claudeHook is one source script and the registration its header declares
// in a `# dot-hook: event=<E> matcher=<M> timeout=<N>` line.
type claudeHook struct {
	name    string
	event   string
	matcher string
	timeout int
	source  string
	src     []byte
}

// orcaProfilesDir holds Orca's per-profile Claude config dirs at <id>/home.
const orcaProfilesDir = "Library/Application Support/orca/claude-profiles"

// ClaudeHooksManager deploys the managed hook scripts to ~/.claude/hooks and
// registers them in every Claude config dir's settings.json.
type ClaudeHooksManager struct {
	Runner    *dotexec.Runner
	HomeDir   string
	ExtraDirs []string  // config.modules.ai.claude_config_dirs
	Out       io.Writer // diffs go here before anything is written
	SourceDir string    // default ~/.config/dotfiles/claude/hooks
	// ExplicitHome is set when the home was chosen with --home, so sources
	// come from that home's .config rather than an ambient XDG_CONFIG_HOME.
	ExplicitHome bool
}

// ClaudeHookScript is the state of one managed script.
type ClaudeHookScript struct {
	Name  string
	Path  string
	State string // in-sync, missing, outdated (dot's last copy), hand-edited
}

// ClaudeHookTarget is the state of one settings.json.
type ClaudeHookTarget struct {
	Path          string
	Drift         string   // in-sync or out-of-sync
	Untagged      []string // untagged commands that duplicate a managed hook
	MissingBinary []string // commands whose binary does not exist
}

// ClaudeHookFile is a file under ~/.claude/hooks that dot does not manage.
type ClaudeHookFile struct {
	Path         string
	RegisteredIn []string // settings.json files whose entries call it
}

// ClaudeHooksStatus is the read-only report of `dot ai hooks status`.
type ClaudeHooksStatus struct {
	Scripts   []ClaudeHookScript
	Targets   []ClaudeHookTarget
	Unmanaged []ClaudeHookFile
}

// ClaudeHooksResult reports what Apply wrote (or would write).
type ClaudeHooksResult struct {
	DryRun  bool
	Written []string
}

// ClaudeHooksBlockedError stops an apply that would leave any script
// undeployed; nothing is written (all-or-nothing).
type ClaudeHooksBlockedError struct {
	Refused []string // differ from their source; need --force
	Blocked []string // symlinks or dirs; refused even with --force
}

func (e *ClaudeHooksBlockedError) Error() string {
	var b strings.Builder
	b.WriteString("Claude hooks not applied; nothing was written")
	for _, p := range e.Refused {
		fmt.Fprintf(&b, "\n  %s differs from its source; review with dot ai hooks status, overwrite with dot ai hooks apply --force", p)
	}
	for _, p := range e.Blocked {
		fmt.Fprintf(&b, "\n  %s is a symlink or directory, not a regular file; remove or replace it, then rerun dot ai hooks apply", p)
	}
	return b.String()
}

// ClaudeHookCheck is the outcome of running one source in `dot ai hooks test`.
type ClaudeHookCheck struct {
	Name    string
	Problem string // empty when the hook passed
	Skipped bool   // dry run: the hook was not executed
}

// SourceRoot is the private dir the hook sources are read from.
func (m *ClaudeHooksManager) SourceRoot() string {
	if m.SourceDir != "" {
		return m.SourceDir
	}
	return filepath.Join(config.ConfigHome(m.HomeDir, m.ExplicitHome), "dotfiles", "claude", "hooks")
}

// statePath records the sha256 of each script dot last deployed, so status
// tells an unedited earlier copy (outdated) from a hand edit. It sits beside
// the source dir, in dot's own config tree.
func (m *ClaudeHooksManager) statePath() string {
	return filepath.Join(filepath.Dir(m.SourceRoot()), "hooks-deployed.json")
}

func (m *ClaudeHooksManager) readState() map[string]string {
	state := map[string]string{}
	if data, err := os.ReadFile(m.statePath()); err == nil {
		_ = json.Unmarshal(data, &state)
	}
	if state == nil { // the file held null
		state = map[string]string{}
	}
	return state
}

// loadHooks reads every *.sh in the source dir. A missing dir means no
// managed hooks; a source without a valid header line is an error.
func (m *ClaudeHooksManager) loadHooks() ([]claudeHook, error) {
	entries, err := os.ReadDir(m.SourceRoot())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var hooks []claudeHook
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sh") {
			continue
		}
		path := filepath.Join(m.SourceRoot(), e.Name())
		src, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		h, err := parseHookHeader(src)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		h.name, h.source, h.src = strings.TrimSuffix(e.Name(), ".sh"), path, src
		hooks = append(hooks, h)
	}
	return hooks, nil
}

func parseHookHeader(src []byte) (claudeHook, error) {
	var h claudeHook
	for _, line := range strings.SplitN(string(src), "\n", 30) {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "# dot-hook:")
		if !ok {
			continue
		}
		for _, kv := range strings.Fields(rest) {
			k, v, _ := strings.Cut(kv, "=")
			switch k {
			case "event":
				h.event = v
			case "matcher":
				h.matcher = v
			case "timeout":
				n, err := strconv.Atoi(v)
				if err != nil || n <= 0 {
					return h, fmt.Errorf("dot-hook header: timeout %q is not a positive integer", v)
				}
				h.timeout = n
			default:
				return h, fmt.Errorf("dot-hook header: unknown key %q", k)
			}
		}
		if h.event == "" || h.matcher == "" || h.timeout == 0 {
			return h, errors.New("dot-hook header needs event=, matcher= and timeout=")
		}
		return h, nil
	}
	return h, errors.New("no `# dot-hook: event=<E> matcher=<M> timeout=<N>` header line")
}

func (m *ClaudeHooksManager) hooksDir() string {
	return filepath.Join(m.HomeDir, ".claude", "hooks")
}

func (m *ClaudeHooksManager) scriptPath(name string) string {
	return filepath.Join(m.hooksDir(), name+".sh")
}

// claudeHookCommand is the tagged command registered for a hook. The path is
// single-quoted: a home under an Orca profile or a test dir may hold spaces.
func claudeHookCommand(path, name string) string {
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "' " + ClaudeHookTag + name
}

// Targets lists the settings.json files dot registers hooks in:
// ~/.claude/settings.json always, plus every Orca profile home and extra
// config dir whose settings.json is a regular file.
func (m *ClaudeHooksManager) Targets() []string {
	targets := []string{claudecfg.SettingsPath(m.HomeDir)}
	// ReadDir, not Glob: the home path may hold pattern characters.
	var candidates []string
	profiles, _ := os.ReadDir(filepath.Join(m.HomeDir, orcaProfilesDir))
	for _, profile := range profiles {
		candidates = append(candidates, filepath.Join(m.HomeDir, orcaProfilesDir, profile.Name(), "home", "settings.json"))
	}
	for _, dir := range m.ExtraDirs {
		dir = expandHookHome(dir, m.HomeDir)
		candidates = append(candidates, filepath.Join(dir, "settings.json"))
	}
	seen := map[string]bool{targets[0]: true}
	for _, path := range candidates {
		path = filepath.Clean(path)
		if seen[path] {
			continue
		}
		if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
			continue
		}
		seen[path] = true
		targets = append(targets, path)
	}
	return targets
}

func expandHookHome(path, home string) string {
	for _, prefix := range []string{"~/", "$HOME/", "${HOME}/"} {
		if strings.HasPrefix(path, prefix) {
			return filepath.Join(home, path[len(prefix):])
		}
	}
	return path
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// scriptState classifies the live copy of one managed script.
func (m *ClaudeHooksManager) scriptState(h claudeHook, state map[string]string) (string, []byte) {
	if fi, err := os.Lstat(m.scriptPath(h.name)); err == nil && !fi.Mode().IsRegular() {
		return "not-regular", nil // a symlink or dir is never written through
	}
	live, err := os.ReadFile(m.scriptPath(h.name))
	if err != nil {
		return "missing", nil
	}
	if bytes.Equal(live, h.src) {
		if fi, err := os.Stat(m.scriptPath(h.name)); err == nil && fi.Mode().Perm() != 0o755 {
			return "not-executable", live
		}
		return "in-sync", live
	}
	if state[m.scriptPath(h.name)] == sha256Hex(live) {
		return "outdated", live
	}
	return "hand-edited", live
}

// Status reports drift without writing anything.
func (m *ClaudeHooksManager) Status() (*ClaudeHooksStatus, error) {
	st := &ClaudeHooksStatus{}
	hooks, err := m.loadHooks()
	if err != nil {
		return nil, err
	}
	deployed := m.readState()
	for _, h := range hooks {
		state, _ := m.scriptState(h, deployed)
		st.Scripts = append(st.Scripts, ClaudeHookScript{Name: h.name, Path: m.scriptPath(h.name), State: state})
	}
	commands := map[string][]string{} // settings path -> every hook command in it
	targets := m.Targets()
	for _, path := range targets {
		raw, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		edited, untagged, err := m.editSettings(raw, hooks)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		t := ClaudeHookTarget{Path: path, Drift: "in-sync", Untagged: untagged}
		if !bytes.Equal(edited, raw) {
			t.Drift = "out-of-sync"
		}
		cmds, err := settingsHookCommands(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		commands[path] = cmds
		for _, c := range cmds {
			if !m.binaryExists(c) {
				t.MissingBinary = append(t.MissingBinary, c)
			}
		}
		st.Targets = append(st.Targets, t)
	}
	managed := map[string]bool{}
	for _, h := range hooks {
		managed[m.scriptPath(h.name)] = true
	}
	err = filepath.WalkDir(m.hooksDir(), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return filepath.SkipDir
			}
			return err
		}
		if d.IsDir() || managed[path] {
			return nil
		}
		f := ClaudeHookFile{Path: path}
		for _, target := range targets {
			for _, c := range commands[target] {
				if m.commandCalls(c, path) {
					f.RegisteredIn = append(f.RegisteredIn, target)
					break
				}
			}
		}
		st.Unmanaged = append(st.Unmanaged, f)
		return nil
	})
	return st, err
}

// commandCalls reports whether a hook command names path, spelled
// absolute, with ~ or with $HOME.
func (m *ClaudeHooksManager) commandCalls(command, path string) bool {
	if strings.Contains(command, path) {
		return true
	}
	rel, err := filepath.Rel(m.HomeDir, path)
	if err != nil {
		return false
	}
	for _, prefix := range []string{"~/", "$HOME/", "${HOME}/"} {
		if strings.Contains(command, prefix+rel) {
			return true
		}
	}
	return false
}

// commandBinary returns the first word of a hook command with quotes
// stripped and a leading ~ or $HOME expanded.
func commandBinary(command, home string) string {
	command = strings.TrimSpace(command)
	var bin string
	if command != "" && command[0] == '\'' {
		// Invert claudeHookCommand's quoting, where ' is written '\''.
		var b strings.Builder
		for rest := command[1:]; ; {
			end := strings.IndexByte(rest, '\'')
			if end < 0 {
				break
			}
			b.WriteString(rest[:end])
			rest = rest[end+1:]
			if !strings.HasPrefix(rest, "\\''") {
				break
			}
			b.WriteByte('\'')
			rest = rest[3:]
		}
		bin = b.String()
	} else if command != "" && command[0] == '"' {
		if end := strings.IndexByte(command[1:], '"'); end >= 0 {
			bin = command[1 : 1+end]
		}
	} else if fields := strings.Fields(command); len(fields) > 0 {
		bin = fields[0]
	}
	return expandHookHome(bin, home)
}

// binaryExists is true for commands it cannot judge statically (an env
// assignment or a variable it does not expand), so status reports only
// binaries that are certainly missing. A bare name is looked up the way
// bash would, so shell keywords and builtins count as present.
func (m *ClaudeHooksManager) binaryExists(command string) bool {
	bin := commandBinary(command, m.HomeDir)
	if bin == "" || strings.ContainsAny(bin, "$=`") {
		return true
	}
	if !strings.Contains(bin, "/") {
		if _, err := osexec.LookPath(bin); err == nil {
			return true
		}
		return osexec.Command("/bin/bash", "-c", `type -t -- "$1" >/dev/null`, "_", bin).Run() == nil
	}
	_, err := os.Stat(bin)
	return err == nil
}

// Apply deploys the scripts and registers them in every target. It is
// all-or-nothing: a script that differs from its source without force, or
// a symlink or dir at a script path, stops it before any write. Every diff
// is printed to Out before the first write.
func (m *ClaudeHooksManager) Apply(force bool) (*ClaudeHooksResult, error) {
	res := &ClaudeHooksResult{DryRun: m.Runner.DryRun}
	type scriptWrite struct {
		path    string
		src     []byte
		modeFix bool   // content matches; only the mode is repaired
		live    []byte // bytes seen at preflight
		existed bool
	}
	hooks, err := m.loadHooks()
	if err != nil {
		return nil, err
	}
	deployed := m.readState()
	var scripts []scriptWrite
	stop := &ClaudeHooksBlockedError{}
	for _, h := range hooks {
		path := m.scriptPath(h.name)
		state, live := m.scriptState(h, deployed)
		switch {
		case state == "in-sync":
			continue
		case state == "not-regular":
			stop.Blocked = append(stop.Blocked, path)
			continue
		case state != "missing" && state != "not-executable" && !force: // AC5
			stop.Refused = append(stop.Refused, path)
			continue
		}
		scripts = append(scripts, scriptWrite{path, h.src, state == "not-executable", live, state != "missing"})
	}
	if len(stop.Refused)+len(stop.Blocked) > 0 {
		return nil, stop
	}
	for _, s := range scripts {
		if s.modeFix {
			if m.Out != nil {
				fmt.Fprintf(m.Out, "chmod 0755 %s\n", s.path)
			}
		} else {
			m.printDiff(s.path, s.live, s.src)
		}
	}
	targets := m.Targets()
	for _, path := range targets {
		raw, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		edited, _, err := m.editSettings(raw, hooks)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		m.printDiff(path, raw, edited)
	}

	// Revalidate every script right before the first write: a copy created
	// or edited since preflight stops the apply, not gets overwritten (AC5).
	// ponytail: a write between this check and the rename still wins; a
	// lock Claude honors would be needed to close it.
	for _, s := range scripts {
		fi, lerr := os.Lstat(s.path)
		now, rerr := os.ReadFile(s.path)
		switch {
		case lerr == nil && !fi.Mode().IsRegular():
			stop.Blocked = append(stop.Blocked, s.path)
		case (lerr == nil) != s.existed || (lerr == nil && (rerr != nil || !bytes.Equal(now, s.live))):
			stop.Refused = append(stop.Refused, s.path)
		}
	}
	if len(stop.Refused)+len(stop.Blocked) > 0 {
		return nil, stop
	}
	for _, s := range scripts {
		changed, err := fileutil.EnsureFileAtomic(m.Runner, m.HomeDir, s.path, s.src, 0o755)
		if err != nil {
			return nil, err
		}
		if !m.Runner.DryRun {
			// EnsureFile keeps an existing file's mode; a hook must run.
			if err := os.Chmod(s.path, 0o755); err != nil {
				return nil, err
			}
		}
		if changed || s.modeFix {
			res.Written = append(res.Written, s.path)
		}
		deployed[s.path] = sha256Hex(s.src)
	}
	if len(scripts) > 0 {
		data, _ := json.MarshalIndent(deployed, "", "  ")
		// Atomic: the rename replaces a symlink instead of writing through it.
		if _, err := fileutil.EnsureFileAtomic(m.Runner, m.HomeDir, m.statePath(), append(data, '\n'), 0o644); err != nil {
			return nil, err
		}
	}
	for _, path := range targets {
		changed, err := claudecfg.MutateFile(m.Runner, m.HomeDir, path, func(raw []byte) ([]byte, error) {
			edited, _, err := m.editSettings(raw, hooks)
			if err != nil {
				return nil, err
			}
			if bytes.Equal(edited, raw) {
				return nil, claudecfg.ErrNoChange
			}
			return edited, nil
		})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if changed {
			res.Written = append(res.Written, path)
		}
	}
	return res, nil
}

func (m *ClaudeHooksManager) printDiff(path string, from, to []byte) {
	if m.Out == nil || bytes.Equal(from, to) {
		return
	}
	fmt.Fprint(m.Out, contextTextDiff(path, path+" (dot)", string(from), string(to), 3))
}

// jsonField is one key of a JSON object, its value kept as the raw bytes
// read so untouched values are written back byte for byte.
type jsonField struct {
	key   string
	value json.RawMessage
}

func decodeObject(raw []byte) ([]jsonField, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, fmt.Errorf("%w: expected a JSON object", claudecfg.ErrInvalidJSON)
	}
	var fields []jsonField
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("%w: %v", claudecfg.ErrInvalidJSON, err)
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, fmt.Errorf("%w: %v", claudecfg.ErrInvalidJSON, err)
		}
		fields = append(fields, jsonField{tok.(string), v})
	}
	if _, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("%w: %v", claudecfg.ErrInvalidJSON, err)
	}
	return fields, nil
}

func encodeObject(fields []jsonField) json.RawMessage {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, f := range fields {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(marshalRaw(f.key))
		b.WriteByte(':')
		b.Write(f.value)
	}
	b.WriteByte('}')
	return b.Bytes()
}

// marshalRaw marshals without HTML escaping, matching how Claude Code
// writes settings.json (JSON.stringify).
func marshalRaw(v any) json.RawMessage {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimRight(b.Bytes(), "\n")
}

func setField(fields []jsonField, key string, value json.RawMessage) []jsonField {
	for i := range fields {
		if fields[i].key == key {
			fields[i].value = value
			return fields
		}
	}
	return append(fields, jsonField{key, value})
}

func getField(fields []jsonField, key string) json.RawMessage {
	for _, f := range fields {
		if f.key == key {
			return f.value
		}
	}
	return nil
}

// managedHookName returns the manifest name a hook command belongs to:
// tagged (any dot-hook tag, so a hook dropped from the manifest is removed)
// or untagged but running a managed script (adoption). untagged reports the
// second case.
func (m *ClaudeHooksManager) managedHookName(command string, hooks []claudeHook) (name string, untagged bool) {
	if i := strings.Index(command, ClaudeHookTag); i >= 0 {
		return strings.TrimSpace(command[i+len(ClaudeHookTag):]), false
	}
	for _, h := range hooks {
		if m.commandRuns(command, m.scriptPath(h.name)) {
			return h.name, true
		}
	}
	return "", false
}

// commandRuns reports whether command is exactly script, optionally
// quoted and run by bash, sh or zsh, written absolute or from ~ or $HOME.
// A command that only passes the path to another program does not count.
func (m *ClaudeHooksManager) commandRuns(command, script string) bool {
	rest := strings.TrimSpace(command)
	if word, tail, ok := strings.Cut(rest, " "); ok {
		switch filepath.Base(word) {
		case "bash", "sh", "zsh":
			rest = strings.TrimSpace(tail)
		}
	}
	if n := len(rest); n >= 2 && (rest[0] == '\'' || rest[0] == '"') && rest[n-1] == rest[0] {
		rest = rest[1 : n-1]
	}
	forms := []string{script}
	if rel, err := filepath.Rel(m.HomeDir, script); err == nil && !strings.HasPrefix(rel, "..") {
		forms = append(forms, "~/"+rel, "$HOME/"+rel, "${HOME}/"+rel)
	}
	return slices.Contains(forms, rest)
}

// editSettings returns raw with every dot-owned or adoptable hook replaced
// by the manifest's tagged entries. A converted entry keeps its position;
// other tools' entries, keys and order are left as read. untagged lists
// the untagged commands it converts.
func (m *ClaudeHooksManager) editSettings(raw []byte, hooks []claudeHook) (edited []byte, untagged []string, err error) {
	var top []jsonField
	if len(bytes.TrimSpace(raw)) > 0 {
		if top, err = decodeObject(raw); err != nil {
			return nil, nil, err
		}
	}
	var events []jsonField
	if h := getField(top, "hooks"); h != nil {
		if events, err = decodeObject(h); err != nil {
			return nil, nil, fmt.Errorf("hooks: %w", err)
		}
	}
	type hookCmd struct {
		Type    string `json:"type"`
		Command string `json:"command"`
		Timeout int    `json:"timeout"`
	}
	type hookEntry struct {
		Matcher string    `json:"matcher"`
		Hooks   []hookCmd `json:"hooks"`
	}
	desired := map[string]json.RawMessage{}
	byName := map[string]claudeHook{}
	for _, h := range hooks {
		byName[h.name] = h
		desired[h.name] = marshalRaw(hookEntry{h.matcher, []hookCmd{{"command", claudeHookCommand(m.scriptPath(h.name), h.name), h.timeout}}})
	}
	placed := map[string]bool{}
	changed := false
	for i, ev := range events {
		var entries []json.RawMessage
		if err := json.Unmarshal(ev.value, &entries); err != nil {
			continue // not an entry list; not ours to judge
		}
		var out []json.RawMessage
		evChanged := false
		for _, entry := range entries {
			kept, names, conv, err := m.stripEntry(entry, hooks)
			if err != nil {
				return nil, nil, err
			}
			untagged = append(untagged, conv...)
			if names == nil {
				out = append(out, entry)
				continue
			}
			if kept != nil {
				out = append(out, kept)
			}
			for _, name := range names {
				if hook, ok := byName[name]; ok && hook.event == ev.key && !placed[name] {
					out = append(out, desired[name])
					placed[name] = true
				}
			}
			evChanged = true
		}
		if evChanged {
			if out == nil {
				out = []json.RawMessage{}
			}
			events[i].value = marshalRaw(out)
			changed = true
		}
	}
	for _, h := range hooks {
		if placed[h.name] {
			continue
		}
		var entries []json.RawMessage
		if v := getField(events, h.event); v != nil {
			if err := json.Unmarshal(v, &entries); err != nil {
				return nil, nil, fmt.Errorf("hooks.%s: %w: %v", h.event, claudecfg.ErrInvalidJSON, err)
			}
		}
		events = setField(events, h.event, marshalRaw(append(entries, desired[h.name])))
		changed = true
	}
	if !changed {
		return raw, untagged, nil
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		var canon bytes.Buffer
		if json.Indent(&canon, bytes.TrimSpace(raw), "", "  ") != nil || !bytes.Equal(canon.Bytes(), bytes.TrimSpace(raw)) {
			return nil, nil, fmt.Errorf("not in 2-space JSON layout; dot will not reformat other tools' entries, so reformat it (or let Claude rewrite it) and rerun")
		}
	}
	top = setField(top, "hooks", encodeObject(events))
	var b bytes.Buffer
	if err := json.Indent(&b, encodeObject(top), "", "  "); err != nil {
		return nil, nil, err
	}
	b.WriteByte('\n')
	if bytes.Equal(b.Bytes(), raw) {
		return raw, untagged, nil
	}
	return b.Bytes(), untagged, nil
}

// stripEntry removes managed hooks from one entry. names is nil when the
// entry holds none; kept is nil when nothing else is left in it.
func (m *ClaudeHooksManager) stripEntry(entry json.RawMessage, hooks []claudeHook) (kept json.RawMessage, names, untagged []string, err error) {
	fields, err := decodeObject(entry)
	if err != nil {
		return entry, nil, nil, nil // not an object; leave it
	}
	var cmds []json.RawMessage
	if err := json.Unmarshal(getField(fields, "hooks"), &cmds); err != nil {
		return entry, nil, nil, nil
	}
	var rest []json.RawMessage
	for _, h := range cmds {
		var hook struct {
			Command string `json:"command"`
		}
		_ = json.Unmarshal(h, &hook)
		name, conv := m.managedHookName(hook.Command, hooks)
		if name == "" {
			rest = append(rest, h)
			continue
		}
		names = append(names, name)
		if conv {
			untagged = append(untagged, hook.Command)
		}
	}
	if names == nil {
		return entry, nil, nil, nil
	}
	if len(rest) == 0 {
		return nil, names, untagged, nil
	}
	return encodeObject(setField(fields, "hooks", marshalRaw(rest))), names, untagged, nil
}

// settingsHookCommands lists every hook command in a settings file.
func settingsHookCommands(raw []byte) ([]string, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	var s struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return nil, nil // an unexpected shape is Claude Code's to reject
		}
		return nil, fmt.Errorf("%w: %v", claudecfg.ErrInvalidJSON, err)
	}
	var out []string
	events := make([]string, 0, len(s.Hooks))
	for ev := range s.Hooks {
		events = append(events, ev)
	}
	sort.Strings(events)
	for _, ev := range events {
		for _, e := range s.Hooks[ev] {
			for _, h := range e.Hooks {
				if h.Command != "" {
					out = append(out, h.Command)
				}
			}
		}
	}
	return out, nil
}

// contextTextDiff is unifiedTextDiff limited to ctx lines around each
// change, with the common head and tail trimmed before the LCS so a large
// settings.json does not cost a full quadratic table.
func contextTextDiff(from, to, a, b string, ctx int) string {
	if a == b {
		return ""
	}
	al, bl := diffSplitLines(a), diffSplitLines(b)
	head := 0
	for head < len(al) && head < len(bl) && al[head] == bl[head] {
		head++
	}
	tail := 0
	for tail < len(al)-head && tail < len(bl)-head && al[len(al)-1-tail] == bl[len(bl)-1-tail] {
		tail++
	}
	var ops []diffOp
	for _, l := range al[:head] {
		ops = append(ops, diffOp{' ', l})
	}
	ops = append(ops, diffOps(al[head:len(al)-tail], bl[head:len(bl)-tail])...)
	for _, l := range al[len(al)-tail:] {
		ops = append(ops, diffOp{' ', l})
	}
	show := make([]bool, len(ops))
	for i, op := range ops {
		if op.kind == ' ' {
			continue
		}
		for j := max(0, i-ctx); j <= min(len(ops)-1, i+ctx); j++ {
			show[j] = true
		}
	}
	var out strings.Builder
	fmt.Fprintf(&out, "--- %s\n+++ %s\n", from, to)
	for i, op := range ops {
		if !show[i] {
			continue
		}
		if i == 0 || !show[i-1] {
			out.WriteString("@@\n")
		}
		fmt.Fprintf(&out, "%c%s\n", op.kind, op.text)
	}
	return out.String()
}

// Test runs each source once from sample stdin JSON for its event, with a
// home, cwd and transcript path that contain a space. A hook passes when it
// exits 0 within its timeout, prints valid JSON or nothing (WorktreeCreate:
// the worktree path), and writes nothing to stderr.
func (m *ClaudeHooksManager) Test() ([]ClaudeHookCheck, error) {
	hooks, err := m.loadHooks()
	if err != nil {
		return nil, err
	}
	if m.Runner != nil && m.Runner.DryRun {
		var out []ClaudeHookCheck
		for _, h := range hooks {
			out = append(out, ClaudeHookCheck{Name: h.name, Skipped: true})
		}
		return out, nil
	}
	tmp, err := os.MkdirTemp("", "dot-hooks-test")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	home := filepath.Join(tmp, "home dir")
	transcript := filepath.Join(home, ".claude", "projects", "a project", "session.jsonl")
	file := filepath.Join(home, "a file.txt")
	if err := os.MkdirAll(filepath.Dir(transcript), 0o755); err != nil {
		return nil, err
	}
	for _, p := range []string{transcript, file} {
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			return nil, err
		}
	}
	var out []ClaudeHookCheck
	for _, h := range hooks {
		sample, err := claudeHookSample(h.event, h.matcher, home, transcript, file)
		if err != nil {
			out = append(out, ClaudeHookCheck{Name: h.name, Problem: fmt.Sprintf(
				"could not create the sample files: %v; free space or fix permissions under %s (TMPDIR), then run dot ai hooks test again", err, os.TempDir())})
			continue
		}
		input, _ := json.Marshal(sample)
		cwd, _ := sample["cwd"].(string)
		out = append(out, ClaudeHookCheck{Name: h.name, Problem: runHookOnce(h, home, cwd, input)})
	}
	return out, nil
}

func runHookOnce(h claudeHook, home, cwd string, input []byte) string {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(h.timeout)*time.Second)
	defer cancel()
	cmd := osexec.CommandContext(ctx, "/bin/bash", h.source)
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "HOME="+home, "PWD="+cwd, "CLAUDE_CONFIG_DIR="+filepath.Join(home, ".claude"))
	cmd.Stdin = bytes.NewReader(input)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// Kill the whole group so a backgrounded child cannot outlive the
	// timeout or hold the output pipes open.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	switch {
	case ctx.Err() != nil:
		return fmt.Sprintf("did not finish within %ds", h.timeout)
	case err != nil:
		return fmt.Sprintf("%v; stderr: %s", err, strings.TrimSpace(stderr.String()))
	case stderr.Len() > 0:
		return "wrote to stderr: " + strings.TrimSpace(stderr.String())
	case h.event == "WorktreeCreate":
		// Claude Code reads the last non-empty stdout line as the path.
		out := strings.TrimSpace(stdout.String())
		dir := strings.TrimSpace(out[strings.LastIndexByte(out, '\n')+1:])
		if dir != "" && !filepath.IsAbs(dir) {
			dir = filepath.Join(cwd, dir)
		}
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			return "the last stdout line is not an existing directory; print the path of the worktree the hook created there"
		}
	case len(bytes.TrimSpace(stdout.Bytes())) > 0 && !json.Valid(stdout.Bytes()):
		return "stdout is not valid JSON"
	}
	return ""
}

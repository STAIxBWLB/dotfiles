package aitooling

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
)

// Suite doctor finding states.
const (
	SuiteFindingOK   = "ok"
	SuiteFindingWarn = "warn"
	SuiteFindingFail = "fail"
)

// SuiteFinding is one read-only observation about the asuite handover.
type SuiteFinding struct {
	Check  string `json:"check"`
	State  string `json:"state"`
	Detail string `json:"detail"`
	Path   string `json:"path,omitempty"`
	Line   int    `json:"line,omitempty"`
	Next   string `json:"next,omitempty"`
}

// SuiteDoctorReport lists the findings in a stable order.
type SuiteDoctorReport struct {
	Minimum  string         `json:"minimum"`
	Binary   string         `json:"binary,omitempty"`
	Version  string         `json:"version,omitempty"`
	Findings []SuiteFinding `json:"findings"`
}

// Failed reports whether any finding is a failure.
func (r SuiteDoctorReport) Failed() bool {
	for _, f := range r.Findings {
		if f.State == SuiteFindingFail {
			return true
		}
	}
	return false
}

func doctorShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

// SuiteCommandPrefix isolates shell commands that target an explicitly selected home.
func (e *Engine) SuiteCommandPrefix() string {
	if e.opts.ExplicitHome {
		return "/usr/bin/env -i HOME=" + doctorShellQuote(e.opts.HomeDir) + " PATH=" + doctorShellQuote(e.pathEnv()) + " "
	}
	return ""
}

var suiteToolID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// ValidSuiteToolID checks tool names used in instruction blocks and shell hints.
func ValidSuiteToolID(id string) bool { return suiteToolID.MatchString(id) }

// SuiteMutationHint scopes asuite to the selected home while dot admits the
// command in the caller's maintenance slot.
func (e *Engine) SuiteMutationHint(action string) string {
	return "dot admit --class maintenance -- " + e.SuiteCommandPrefix() + "asuite " + action
}

func (e *Engine) doctorDotCommand(command string) string {
	if e.opts.ExplicitHome {
		return command + " --home " + doctorShellQuote(e.opts.HomeDir)
	}
	return command
}

// suiteHostConfigs are host config files that can hold MCP entries for family
// tools. Profile-aware hosts resolve through e.profile, so an active
// CLAUDE_CONFIG_DIR, CODEX_HOME, KIMI_CODE_HOME or OPENCODE_CONFIG_DIR is read
// instead of the default; an explicit --home keeps the home-relative defaults.
// The doctor only reads them.
func (e *Engine) suiteHostConfigs() ([]string, []SuiteFinding) {
	home := e.opts.HomeDir
	var findings []SuiteFinding
	profile := func(key, fallback string, normalize func(string) string) string {
		if e.opts.ExplicitHome || os.Getenv(key) == "" {
			return fallback
		}
		root := normalize(os.Getenv(key))
		if root == "" {
			return fallback
		}
		if filepath.IsAbs(root) {
			return filepath.Clean(root)
		}
		findings = append(findings, SuiteFinding{Check: "host-config-unscanned", State: SuiteFindingWarn,
			Detail: key + " is relative", Next: "unset " + key + " or supply an absolute directory, then rerun " + e.doctorDotCommand("dot ai suite doctor")})
		return ""
	}
	qwen := profile("QWEN_HOME", e.profile("qwen"), func(root string) string {
		if root == "~" {
			return home
		}
		if rel, ok := strings.CutPrefix(root, "~/"); ok {
			return filepath.Join(home, rel)
		}
		return root
	})
	pi := profile("PI_CODING_AGENT_DIR", filepath.Join(home, ".pi", "agent"), strings.TrimSpace)
	identity := func(root string) string { return root }
	gemini := profile("GEMINI_CLI_HOME", home, identity)
	jcode := profile("JCODE_HOME", filepath.Join(home, ".jcode"), identity)
	if value, set := os.LookupEnv("JCODE_HOME"); set && value == "" && !e.opts.ExplicitHome {
		// jcode refuses an empty JCODE_HOME, as dot ai skills status does.
		findings = append(findings, SuiteFinding{Check: "host-config-unscanned", State: SuiteFindingWarn,
			Detail: "JCODE_HOME is set but empty", Next: "unset JCODE_HOME or supply an absolute directory, then rerun " + e.doctorDotCommand("dot ai suite doctor")})
		jcode = ""
	}
	claude := profile("CLAUDE_CONFIG_DIR", e.profile("claude"), identity)
	codex := profile("CODEX_HOME", e.profile("codex"), identity)
	kimi := profile("KIMI_CODE_HOME", e.profile("kimi"), identity)
	opencode := profile("OPENCODE_CONFIG_DIR", e.profile("opencode"), identity)
	if opencode != "" && !filepath.IsAbs(opencode) {
		findings = append(findings, SuiteFinding{Check: "host-config-unscanned", State: SuiteFindingWarn,
			Detail: "XDG_CONFIG_HOME is relative", Next: "unset XDG_CONFIG_HOME or supply an absolute directory, then rerun " + e.doctorDotCommand("dot ai suite doctor")})
		opencode = ""
	}
	paths := []string{
		filepath.Join(home, ".kiro", "settings", "mcp.json"),
		filepath.Join(home, ".copilot", "mcp-config.json"),
		filepath.Join(home, ".gemini", "config", "mcp_config.json"),
		filepath.Join(home, ".gemini", "antigravity", "mcp_config.json"),
		filepath.Join(e.profile("grok"), "settings.json"),
	}
	if claude != "" {
		claudeJSON := filepath.Join(claude, ".claude.json")
		if claude == filepath.Join(home, ".claude") {
			claudeJSON = filepath.Join(home, ".claude.json")
		}
		paths = append(paths, claudeJSON, filepath.Join(claude, "settings.json"))
	}
	if codex != "" {
		paths = append(paths, filepath.Join(codex, "config.toml"))
	}
	if kimi != "" {
		paths = append(paths, filepath.Join(kimi, "mcp.json"))
	}
	if opencode != "" {
		paths = append(paths, filepath.Join(opencode, "opencode.json"), filepath.Join(opencode, "opencode.jsonc"))
	}
	if qwen != "" {
		paths = append(paths, filepath.Join(qwen, "settings.json"))
	}
	if pi != "" {
		paths = append(paths, filepath.Join(pi, "settings.json"), filepath.Join(pi, "mcp.json"))
	}
	if gemini != "" {
		paths = append(paths, filepath.Join(gemini, ".gemini", "settings.json"))
	}
	if jcode != "" {
		paths = append(paths, filepath.Join(jcode, "mcp.json"), filepath.Join(jcode, "config.toml"))
	}
	if override := os.Getenv("OPENCODE_CONFIG"); !e.opts.ExplicitHome && override != "" {
		if path, err := filepath.Abs(override); err == nil {
			paths = append(paths, path)
		} else {
			findings = append(findings, SuiteFinding{Check: "host-config-unscanned", State: SuiteFindingWarn,
				Detail: fmt.Sprintf("resolve OPENCODE_CONFIG: %v", err), Next: "set OPENCODE_CONFIG to an absolute file path, then rerun " + e.doctorDotCommand("dot ai suite doctor")})
		}
	}
	seen := map[string]bool{}
	out := paths[:0]
	for _, p := range paths {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out, findings
}

// maxSuiteHostConfig bounds each host config read.
const maxSuiteHostConfig = 8 << 20

// SuiteDoctor reports whether asuite is present at the minimum version, which
// family tools are still served from the legacy store, and which host entries
// still name a path inside it. It writes nothing and takes no admission slot.
func (e *Engine) SuiteDoctor(ctx context.Context, minimum string) SuiteDoctorReport {
	report := SuiteDoctorReport{}
	minVer, err := suiteMinimum(minimum)
	if err != nil {
		report.Findings = append(report.Findings, SuiteFinding{Check: "asuite", State: SuiteFindingFail, Detail: err.Error(), Next: "fix modules.ai.suite_min_version, then rerun " + e.doctorDotCommand("dot ai suite doctor")})
		minVer = DefaultSuiteMinimum
	}
	report.Minimum = minVer
	if !filepath.IsAbs(e.opts.HomeDir) {
		report.Findings = append(report.Findings, SuiteFinding{Check: "home", State: SuiteFindingFail,
			Detail: "tooling home is relative", Next: "pass an absolute --home or set DOTFILES_HOME to an absolute directory"})
		return report
	}
	report.Findings = append(report.Findings, e.suiteBinaryFinding(ctx, &report))
	report.Findings = append(report.Findings, e.suitePATHFindings()...)
	report.Findings = append(report.Findings, e.legacyServedFindings()...)
	report.Findings = append(report.Findings, e.legacyHostEntryFindings()...)
	return report
}

func (e *Engine) suitePATHFindings() []SuiteFinding {
	root, dir, err := e.openSuitePATHDir(false)
	if err != nil {
		return []SuiteFinding{{Check: "suite-path-link", State: SuiteFindingWarn, Path: dir,
			Detail: fmt.Sprintf("could not open asuite PATH directory: %v", err), Next: e.suitePATHDirNext()}}
	}
	if root != nil {
		defer root.Close()
	}
	var out []SuiteFinding
	for _, name := range suitePATHNames {
		path := filepath.Join(dir, name)
		missing, err := e.suiteLinkState(root, name)
		if missing || err != nil {
			detail := "managed asuite PATH link is missing"
			if err != nil {
				detail = err.Error()
			}
			out = append(out, SuiteFinding{Check: "suite-path-link", State: SuiteFindingWarn,
				Detail: detail, Path: path, Next: e.suiteLinkNext(path, err)})
		}
	}
	return out
}

func (e *Engine) suiteBinaryFinding(ctx context.Context, report *SuiteDoctorReport) SuiteFinding {
	bin := e.SuiteBinary()
	if bin == "" {
		return SuiteFinding{Check: "asuite", State: SuiteFindingFail, Detail: "asuite binary is missing", Next: e.doctorDotCommand(suiteInstallHint)}
	}
	report.Binary = bin
	installed, err := e.suiteVersion(ctx, bin)
	if err != nil {
		return SuiteFinding{Check: "asuite", State: SuiteFindingFail, Detail: err.Error(), Path: bin, Next: e.doctorDotCommand(suiteInstallHint)}
	}
	report.Version = installed
	if compareSuiteVersions(installed, report.Minimum) < 0 {
		return SuiteFinding{Check: "asuite", State: SuiteFindingFail, Detail: fmt.Sprintf("asuite %s is older than required %s", installed, report.Minimum), Path: bin, Next: e.doctorDotCommand(suiteInstallHint)}
	}
	return SuiteFinding{Check: "asuite", State: SuiteFindingOK, Detail: fmt.Sprintf("asuite %s meets minimum %s", installed, report.Minimum), Path: bin}
}

// legacyFamilyDir returns the family tool ID when path lies inside a legacy
// family prefix. The standalone dot install tree under tools/dot is dot's own
// and never counts.
func (e *Engine) legacyFamilyDir(path string) (string, bool) {
	return legacyFamilyDirUnder(e.FamilyRoot(), path)
}

// legacyFamilyDirUnder is legacyFamilyDir against an already resolved store root.
func legacyFamilyDirUnder(root, path string) (string, bool) {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	id := strings.SplitN(rel, string(filepath.Separator), 2)[0]
	if id == "" || id == "dot" || strings.HasPrefix(id, ".") {
		return "", false
	}
	return id, true
}

// legacyServedFindings reports ~/.local/bin entries that still resolve into
// the legacy family store.
func (e *Engine) legacyServedFindings() []SuiteFinding {
	binDir := filepath.Join(e.opts.HomeDir, ".local", "bin")
	entries, err := os.ReadDir(binDir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return []SuiteFinding{{Check: "legacy-store-unscanned", State: SuiteFindingWarn, Path: binDir,
			Detail: fmt.Sprintf("read family PATH entries: %v", err), Next: "check the directory and its permissions, then rerun " + e.doctorDotCommand("dot ai suite doctor")}}
	}
	var out []SuiteFinding
	for _, entry := range entries {
		link := filepath.Join(binDir, entry.Name())
		info, err := os.Lstat(link)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		target, err := os.Readlink(link)
		if err != nil {
			continue
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(binDir, target)
		}
		id, ok := e.legacyFamilyDir(filepath.Clean(target))
		if !ok {
			// A chain of links can end in the store after more than one hop.
			resolved, err := filepath.EvalSymlinks(link)
			if err != nil {
				continue
			}
			if id, ok = e.legacyFamilyDir(resolved); !ok {
				root, rerr := filepath.EvalSymlinks(e.FamilyRoot())
				if rerr != nil {
					continue
				}
				if id, ok = legacyFamilyDirUnder(root, resolved); !ok {
					continue
				}
			}
		}
		next := e.SuiteCommandPrefix() + "asuite status"
		if ValidSuiteToolID(id) {
			next = e.SuiteMutationHint("install " + id + " --adopt")
		}
		out = append(out, SuiteFinding{
			Check:  "legacy-store-served",
			State:  SuiteFindingWarn,
			Detail: fmt.Sprintf("%s is still served from the legacy store (%s)", entry.Name(), id),
			Path:   link,
			Next:   next,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// legacyStoreNeedles are the spellings of the legacy store a host entry can use.
func (e *Engine) legacyStoreNeedles() []string {
	rel := filepath.ToSlash(filepath.Join(".local", "share", "dotfiles", "tools")) + "/"
	return []string{
		filepath.ToSlash(e.FamilyRoot()) + "/",
		"~/" + rel,
		"$HOME/" + rel,
		"${HOME}/" + rel,
	}
}

// legacyHostEntryFindings reports host config lines naming a path inside a
// legacy family prefix.
func (e *Engine) legacyHostEntryFindings() []SuiteFinding {
	needles := e.legacyStoreNeedles()
	for i, needle := range needles {
		needles[i] = regexp.QuoteMeta(needle)
	}
	matcher := regexp.MustCompile("(?:" + strings.Join(needles, "|") + ")[a-z0-9][a-z0-9_-]*")
	paths, out := e.suiteHostConfigs()
	var syncCommand string
	if bin := e.SuiteBinary(); bin != "" {
		if abs, err := filepath.Abs(bin); err == nil {
			syncCommand = e.SuiteCommandPrefix() + doctorShellQuote(abs) + " sync"
		}
	}
	for _, path := range paths {
		data, err := readSuiteHostConfig(path)
		if err != nil {
			out = append(out, SuiteFinding{Check: "host-config-unscanned", State: SuiteFindingWarn, Path: path,
				Detail: err.Error(), Next: "check the file and its permissions, then rerun " + e.doctorDotCommand("dot ai suite doctor")})
			continue
		}
		out = e.scanSuiteLegacyEntries(out, matcher, syncCommand, path, string(data))
	}
	const inlineKey = "OPENCODE_CONFIG_CONTENT"
	if data := os.Getenv(inlineKey); !e.opts.ExplicitHome && data != "" {
		if len(data) > maxSuiteHostConfig {
			out = append(out, SuiteFinding{Check: "host-config-unscanned", State: SuiteFindingWarn, Path: inlineKey,
				Detail: "inline host config exceeds the 8 MiB scan limit", Next: "update or unset OPENCODE_CONFIG_CONTENT, then rerun " + e.doctorDotCommand("dot ai suite doctor")})
		} else {
			out = e.scanSuiteLegacyEntries(out, matcher, syncCommand, inlineKey, data)
		}
	}
	return out
}

func (e *Engine) scanSuiteLegacyEntries(out []SuiteFinding, matcher *regexp.Regexp, syncCommand, path, data string) []SuiteFinding {
	for i, line := range strings.Split(data, "\n") {
		text := strings.ReplaceAll(line, `\\`, "/")
		for _, hit := range matcher.FindAllStringIndex(text, -1) {
			start, end := hit[0], hit[1]
			if start > 0 && !strings.ContainsRune(" \t=\"'([{,:", rune(text[start-1])) {
				continue
			}
			if end < len(text) && !strings.ContainsRune("/ \t\r\"',]}", rune(text[end])) {
				continue
			}
			id := filepath.Base(text[start:end])
			if id == "dot" {
				continue
			}
			adopt := e.SuiteMutationHint("install "+id+" --adopt") + ", then "
			next := "run " + e.doctorDotCommand(suiteInstallHint) + ", then rerun " + e.doctorDotCommand("dot ai suite doctor")
			if syncCommand != "" {
				sync := syncCommand + " --tools " + id
				next = adopt + sync + " (preview), then " + sync + " --apply"
			}
			switch path {
			case "OPENCODE_CONFIG_CONTENT":
				next = adopt + "update or unset OPENCODE_CONFIG_CONTENT, then rerun " + e.doctorDotCommand("dot ai suite doctor")
			case filepath.Join(e.opts.HomeDir, ".kiro", "settings", "mcp.json"):
				if syncCommand == "" {
					next = "run " + e.doctorDotCommand(suiteInstallHint) + " (agent-suite v0.1.15+ required for Kiro), then rerun " + e.doctorDotCommand("dot ai suite doctor")
				} else {
					sync := syncCommand + " --hosts kiro --tools " + id
					next = adopt + sync + " (preview), then " + sync + " --apply"
				}
			case filepath.Join(e.opts.HomeDir, ".copilot", "mcp-config.json"):
				switch id {
				case "amem", "vmem", "ares":
					next = adopt + e.doctorDotCommand("dot ai mcp install "+id)
				default:
					next = adopt + "update the legacy command in this host config, then rerun " + e.doctorDotCommand("dot ai suite doctor")
				}
			}
			out = append(out, SuiteFinding{
				Check:  "legacy-host-entry",
				State:  SuiteFindingWarn,
				Detail: fmt.Sprintf("host entry names the legacy store path for %s", id),
				Path:   path,
				Line:   i + 1,
				Next:   next,
			})
		}
	}
	return out
}

func readSuiteHostConfig(path string) ([]byte, error) {
	if _, err := os.Lstat(path); os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("inspect host config: %w", err)
	}
	// Nonblocking open prevents an unexpected FIFO from hanging the doctor.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open host config: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect host config: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("host config is not a regular file")
	}
	if info.Size() > maxSuiteHostConfig {
		return nil, fmt.Errorf("host config exceeds the 8 MiB scan limit")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSuiteHostConfig+1))
	if err != nil {
		return nil, fmt.Errorf("read host config: %w", err)
	}
	if len(data) > maxSuiteHostConfig {
		return nil, fmt.Errorf("host config exceeds the 8 MiB scan limit")
	}
	return data, nil
}

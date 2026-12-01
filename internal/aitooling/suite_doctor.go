package aitooling

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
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

// suiteHostConfigs are host config files that can hold MCP entries for family
// tools. The doctor only reads them.
var suiteHostConfigs = []string{
	".claude.json",
	".claude/settings.json",
	".codex/config.toml",
	".kiro/settings/mcp.json",
	".copilot/mcp-config.json",
	".kimi-code/mcp.json",
	".qwen/settings.json",
	".gemini/settings.json",
	".gemini/config/mcp_config.json",
	".config/opencode/opencode.json",
	".pi/agent/settings.json",
	".grok/settings.json",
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
		report.Findings = append(report.Findings, SuiteFinding{Check: "asuite", State: SuiteFindingFail, Detail: err.Error(), Next: "fix modules.ai.suite_min_version"})
		minVer = DefaultSuiteMinimum
	}
	report.Minimum = minVer
	report.Findings = append(report.Findings, e.suiteBinaryFinding(ctx, &report))
	report.Findings = append(report.Findings, e.legacyServedFindings()...)
	report.Findings = append(report.Findings, e.legacyHostEntryFindings()...)
	return report
}

func (e *Engine) suiteBinaryFinding(ctx context.Context, report *SuiteDoctorReport) SuiteFinding {
	bin := e.SuiteBinary()
	if bin == "" {
		return SuiteFinding{Check: "asuite", State: SuiteFindingFail, Detail: "asuite binary is missing", Next: suiteInstallHint}
	}
	report.Binary = bin
	installed, err := e.suiteVersion(ctx, bin)
	if err != nil {
		return SuiteFinding{Check: "asuite", State: SuiteFindingFail, Detail: err.Error(), Path: bin, Next: suiteInstallHint}
	}
	report.Version = installed
	if compareSuiteVersions(installed, report.Minimum) < 0 {
		return SuiteFinding{Check: "asuite", State: SuiteFindingFail, Detail: fmt.Sprintf("asuite %s is older than required %s", installed, report.Minimum), Path: bin, Next: suiteInstallHint}
	}
	return SuiteFinding{Check: "asuite", State: SuiteFindingOK, Detail: fmt.Sprintf("asuite %s meets minimum %s", installed, report.Minimum), Path: bin}
}

// legacyFamilyDir returns the family tool ID when path lies inside a legacy
// family prefix. The standalone dot install tree under tools/dot is dot's own
// and never counts.
func (e *Engine) legacyFamilyDir(path string) (string, bool) {
	rel, err := filepath.Rel(e.FamilyRoot(), path)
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
	if err != nil {
		return nil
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
			continue
		}
		out = append(out, SuiteFinding{
			Check:  "legacy-store-served",
			State:  SuiteFindingWarn,
			Detail: fmt.Sprintf("%s is still served from the legacy store (%s)", entry.Name(), id),
			Path:   link,
			Next:   "dot ai family install " + id + " --adopt",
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
	var out []SuiteFinding
	for _, rel := range suiteHostConfigs {
		path := filepath.Join(e.opts.HomeDir, rel)
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > maxSuiteHostConfig {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(bytes.NewReader(data))
		scanner.Buffer(make([]byte, 0, 64<<10), maxSuiteHostConfig)
		for line := 1; scanner.Scan(); line++ {
			text := strings.ReplaceAll(scanner.Text(), `\\`, `/`)
			for _, needle := range needles {
				idx := strings.Index(text, needle)
				if idx < 0 {
					continue
				}
				id := strings.SplitN(text[idx+len(needle):], "/", 2)[0]
				id = strings.TrimRight(id, `"' ,]}`)
				if id == "" || id == "dot" {
					continue
				}
				out = append(out, SuiteFinding{
					Check:  "legacy-host-entry",
					State:  SuiteFindingWarn,
					Detail: fmt.Sprintf("host entry names the legacy store path for %s", id),
					Path:   path,
					Line:   line,
					Next:   "dot ai family install " + id + " --adopt, then asuite sync",
				})
				break
			}
		}
	}
	return out
}

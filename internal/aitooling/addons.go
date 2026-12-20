package aitooling

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

func (e *Engine) askillBinary() string {
	for _, path := range []string{
		filepath.Join(e.opts.HomeDir, ".local", "bin", "askill"),
		filepath.Join(e.FamilyRoot(), "askill", "current", "bin", "askill"),
	} {
		if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() && st.Mode()&0111 != 0 {
			return path
		}
	}
	return e.find("askill")
}

// askillBunMissing is the next step when askill resolves but its bun runtime
// does not. askill starts with #!/usr/bin/env bun, so running it would only
// fail with exit 127 and a stderr line dot keeps private.
const askillBunMissing = "askill runs on bun, which is not on PATH; install bun, then rerun dot ai setup"

// resolveAskill returns the askill binary, or the reason it cannot run yet.
func (e *Engine) resolveAskill() (bin, missing string) {
	bin = e.askillBinary()
	if bin == "" {
		return "", "askill is required. Run " + e.SuiteMutationHint("install askill")
	}
	if e.find("bun") == "" {
		return "", askillBunMissing
	}
	return bin, ""
}

func (e *Engine) runAskill(ctx context.Context, bin string, args ...string) (string, error) {
	if err := e.validateProviderProfiles(); err != nil {
		return "", err
	}
	env := e.environment()
	if e.opts.ExplicitHome {
		env = slices.DeleteFunc(env, func(entry string) bool { return strings.HasPrefix(entry, "JCODE_HOME=") })
		for _, key := range []string{"AGENTHUB_HOME", "PI_CODING_AGENT_DIR", "QWEN_HOME", "GEMINI_CLI_HOME"} {
			env = setEnv(env, key, "")
		}
	}
	out, err := e.exec(ctx, command{Path: bin, Args: args, Dir: e.opts.HomeDir, Env: env, JSONStdout: true})
	if err != nil {
		var diagnostic *jsonCommandFailure
		if !errors.As(err, &diagnostic) || diagnostic.Next == "" {
			err = fmt.Errorf("%w; run askill doctor", err)
		}
	}
	return out, err
}

func (e *Engine) askillTargets(ctx context.Context, bin string) ([]string, error) {
	out, err := e.runAskill(ctx, bin, "capabilities", "--json")
	if err != nil {
		return nil, fmt.Errorf("read askill capabilities: %w", err)
	}
	var capabilities struct {
		SchemaVersion int      `json:"schemaVersion"`
		Targets       []string `json:"targets"`
		SelectedSync  bool     `json:"selectedSync"`
		List          bool     `json:"list"`
	}
	if json.Unmarshal([]byte(out), &capabilities) != nil || capabilities.SchemaVersion != 2 ||
		!capabilities.SelectedSync || !capabilities.List || len(capabilities.Targets) == 0 {
		return nil, fmt.Errorf("installed askill lacks the selected skill federation contract. Run %s", e.SuiteMutationHint("update askill"))
	}
	return capabilities.Targets, nil
}

// SkillChoices lists installable names from the same provider used for selected setup.
func (e *Engine) SkillChoices(ctx context.Context) ([]string, error) {
	bin, missing := e.resolveAskill()
	if missing != "" {
		return nil, errors.New(missing)
	}
	if _, err := e.askillTargets(ctx, bin); err != nil {
		return nil, err
	}
	out, err := e.runAskill(ctx, bin, "list", "--json")
	if err != nil {
		return nil, err
	}
	var records []struct {
		Name        string `json:"name"`
		Installable bool   `json:"installable"`
	}
	if err := json.Unmarshal([]byte(out), &records); err != nil || records == nil {
		return nil, fmt.Errorf("askill returned an incompatible skill list. Run %s", e.SuiteMutationHint("update askill"))
	}
	var names []string
	for _, record := range records {
		if record.Installable && record.Name != "" && !slices.Contains(names, record.Name) {
			names = append(names, record.Name)
		}
	}
	return names, nil
}

func (e *Engine) skills(ctx context.Context, s config.AIToolingConfig, op Operation) ItemResult {
	r := ItemResult{ID: "shared-skills", Kind: "skills"}
	bin, missing := e.resolveAskill()
	if missing != "" {
		r.Status = "deferred-prerequisite"
		r.Detail = missing
		return r
	}
	if len(s.Agents) == 0 {
		r.Status = "deferred-no-agent"
		r.Detail = "no selected agent destinations"
		return r
	}
	targets, err := e.askillTargets(ctx, bin)
	if err != nil {
		r.Status = "deferred-askill-capability"
		r.Detail = err.Error()
		return r
	}
	for _, agent := range s.Agents {
		if !slices.Contains(targets, agent) {
			r.Status = "deferred-askill-capability"
			r.Detail = fmt.Sprintf("askill does not support selected target %s (advertised targets: %s); remove %s from modules.ai.tooling.agents and from modules.ai.skills.tools if listed there", agent, strings.Join(targets, ", "), agent)
			return r
		}
	}
	mode := "preview"
	if op != Inspect && !e.opts.DryRun {
		mode = "apply"
	}
	changed := false
	var completed []string
	incomplete := func() ItemResult {
		if len(completed) > 0 {
			r.Status = "partial"
			r.Detail = "askill completed setup for " + strings.Join(completed, ", ") + ". " + r.Detail
		}
		return r
	}
	for _, agent := range s.Agents {
		args := []string{"setup", agent, "--skills", strings.Join(s.Skills, ","), "--json"}
		if mode == "apply" {
			args = append(args, "--apply")
		}
		out, runErr := e.runAskill(ctx, bin, args...)
		var report skillSyncReport
		decoded := json.Unmarshal([]byte(out), &report) == nil
		if decoded && report.Mode == mode {
			if i := slices.IndexFunc(report.Rows, func(row skillSyncRow) bool { return row.Change == "refused" }); i >= 0 {
				row := report.Rows[i]
				r.Status = "deferred-skill-conflict"
				r.Detail = "askill refused selected skill setup for " + agent
				if row.Code != "" {
					r.Detail += " (" + row.Code + ")"
				}
				if row.Reason != "" {
					r.Detail += ": " + row.Reason
				}
				next := row.Next
				if next == "" {
					next = "run askill doctor"
				}
				r.Detail += "; next: " + next
				if mode == "apply" {
					var appliedSkills []string
					for _, result := range report.Rows {
						if result.Host == agent && (result.Change == "add" || result.Change == "replace") &&
							slices.Contains(s.Skills, result.Name) && !slices.Contains(appliedSkills, result.Name) {
							appliedSkills = append(appliedSkills, result.Name)
						}
					}
					if len(appliedSkills) > 0 {
						r.Status = "partial"
						r.Detail = "askill applied skills for " + agent + " (" + strings.Join(appliedSkills, ", ") + "). " + r.Detail
					}
				}
				return incomplete()
			}
		}
		if runErr != nil {
			r.Status = "failed"
			r.Detail = fmt.Sprintf("askill selected skill setup failed for %s: %v", agent, runErr)
			return incomplete()
		}
		if !decoded || !report.valid(agent, mode, s.Skills) {
			r.Status = "unknown"
			r.Detail = "askill returned an incomplete or incompatible setup report for " + agent + ". Run " + e.SuiteMutationHint("update askill")
			return incomplete()
		}
		if mode == "apply" {
			completed = append(completed, agent)
		}
		changed = changed || slices.ContainsFunc(report.Rows, func(row skillSyncRow) bool {
			return row.Change != "unchanged"
		})
	}
	switch {
	case mode == "apply":
		r.Status = "applied"
	case e.opts.DryRun:
		r.Status = "planned"
	case changed:
		r.Status = "missing"
	default:
		r.Status = "up-to-date"
	}
	r.Detail = "askill reported selected skill setup in " + mode + " mode"
	return r
}

type skillSyncReport struct {
	Mode string         `json:"mode"`
	Rows []skillSyncRow `json:"rows"`
}

type skillSyncRow struct {
	Host   string `json:"host"`
	Name   string `json:"name"`
	Change string `json:"change"`
	Code   string `json:"code"`
	Reason string `json:"reason"`
	Next   string `json:"next"`
}

func (r skillSyncReport) valid(agent, mode string, skills []string) bool {
	if r.Mode != mode || r.Rows == nil || len(r.Rows) != len(skills) {
		return false
	}
	seen := make(map[string]bool, len(skills))
	for _, row := range r.Rows {
		if row.Host != agent || !slices.Contains(skills, row.Name) || seen[row.Name] {
			return false
		}
		switch row.Change {
		case "add", "replace", "unchanged":
		default:
			return false
		}
		seen[row.Name] = true
	}
	return true
}

package aitooling

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

// alean reports the binary that the Suite family installs and reconciles the
// Claude Code plugin that delivers its rules. Dot never downloads the binary:
// `dot ai family` owns it. Hosts other than Claude get the rules from the
// family instruction block that `dot ai agents apply` renders.
func (e *Engine) alean(ctx context.Context, s config.AIToolingConfig, op Operation) []ItemResult {
	bin := ItemResult{ID: "alean", Kind: "tool"}
	if path := e.find("alean"); path == "" {
		bin.Status = "missing"
		bin.Detail = "the binary comes from the Suite family; run dot ai family install alean"
	} else if out, err := e.exec(ctx, command{Path: path, Args: []string{"--version"}, Env: e.environment(), Dir: e.opts.HomeDir, Timeout: 15 * time.Second}); err != nil {
		bin.Status = "unknown"
		bin.Detail = "installed executable version probe failed"
	} else if bin.Installed = versionInOutput.FindString(out); bin.Installed == "" {
		bin.Status = "unknown"
		bin.Detail = "installed version could not be parsed"
	} else {
		bin.Status = "installed"
		bin.Detail = "managed by the Suite family (dot ai family)"
	}
	items := []ItemResult{bin}

	plugin := ItemResult{ID: "alean/claude", Kind: "integration"}
	switch {
	case !slices.Contains(s.Agents, "claude"):
		plugin.Status = "deferred-no-agent"
		plugin.Detail = "the alean plugin is for Claude Code; other hosts read the rules from the family instruction block"
	case slices.Contains(s.Tools, "ponytail"):
		plugin.Status = "deferred-conflict"
		plugin.Detail = rulesConflictDetail
	default:
		plugin = e.plugin(ctx, "alean", "claude", s.Pins["alean"], op)
		if plugin.Installed != "" && bin.Installed != "" && plugin.Installed != bin.Installed {
			note := fmt.Sprintf("plugin %s differs from binary %s", plugin.Installed, bin.Installed)
			if plugin.Detail != "" {
				note = plugin.Detail + "; " + note
			}
			plugin.Detail = note
		}
	}
	return append(items, plugin)
}

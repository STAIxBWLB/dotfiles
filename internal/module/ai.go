package module

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/STAIxBWLB/dotfiles/internal/aisettings"
	"github.com/STAIxBWLB/dotfiles/internal/aitooling"
	"github.com/STAIxBWLB/dotfiles/internal/config"
)

// AIModule manages AI CLI/config helper shell configs and Claude settings.
type AIModule struct{}

func (m *AIModule) Name() string { return "ai" }

func (m *AIModule) managedFiles(rc *RunContext) []templatedFile {
	files := []templatedFile{
		{
			templatePath: "shell/30-ai.sh.tmpl",
			destPath:     filepath.Join(rc.HomeDir, ".config", "shell", "30-ai.sh"),
			isTemplate:   true,
			perm:         0644,
		},
		{
			templatePath: "claude/settings.json.tmpl",
			destPath:     filepath.Join(rc.HomeDir, ".config", "claude", "settings.json"),
			isTemplate:   true,
			perm:         0644,
		},
	}
	if !aiSelectsClaude(rc.Config.Modules.AI.Tooling) {
		return files[:1]
	}
	if protectedClaudeProfileSettings(rc, files[1].destPath) {
		// A Claude profile's settings.json belongs to Claude Code and its
		// add-ons; the template does not carry enabledPlugins, hooks or the
		// status line, so writing it would drop them.
		return files[:1]
	}
	return files
}

// protectedClaudeProfileSettings reports whether dest is a Claude profile's
// settings.json rather than a file dot owns. Check and Apply read this one list,
// so --dry-run, dot diff and dot status agree with the write that follows. A
// directory reached through a symlink or, on a case-insensitive volume, through
// a differently cased spelling, and a settings file that is itself a link into
// the profile, name the same profile.
func protectedClaudeProfileSettings(rc *RunContext, dest string) bool {
	var paths profilePathComparison
	for _, dir := range claudeProfileDirs(rc) {
		settings := dir + string(filepath.Separator) + "settings.json"
		if paths.sameFile(filepath.Dir(dest), dir) || paths.sameFile(dest, settings) {
			return true
		}
	}
	return false
}

// claudeProfileDirs names the profiles whose settings.json dot leaves alone:
// the default profile under the selected home, every Orca profile under it, the
// directory $CLAUDE_CONFIG_DIR names, and every modules.ai.claude_config_dirs
// entry.
func claudeProfileDirs(rc *RunContext) []string {
	dirs := []string{filepath.Join(rc.HomeDir, ".claude")}
	dirs = append(dirs, orcaClaudeProfileDirs(rc.HomeDir)...)
	// An explicit home (--home or $DOTFILES_HOME) manages that home's profiles
	// only: the ambient variable names the invoking user's profile, which is not
	// dot's to protect in a tree it was told to manage.
	if !rc.ExplicitHome {
		if dir := os.Getenv("CLAUDE_CONFIG_DIR"); filepath.IsAbs(dir) {
			dirs = append(dirs, dir)
		}
	}
	for _, dir := range rc.Config.Modules.AI.ClaudeConfigDirs {
		if dir = expandProfileHome(dir, rc.HomeDir); dir != "" {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// orcaProfilesDir is where Orca keeps a Claude config dir per profile, at
// <id>/home - the directories the hooks manager registers hooks in.
const orcaProfilesDir = "Library/Application Support/orca/claude-profiles"

// orcaClaudeProfileDirs names every Orca profile's Claude config dir under
// home. The hooks manager targets each one it finds, so a profile Orca created
// is live without any modules.ai.claude_config_dirs entry naming it.
func orcaClaudeProfileDirs(home string) []string {
	profiles, err := os.ReadDir(filepath.Join(home, orcaProfilesDir))
	if err != nil {
		return nil
	}
	dirs := make([]string, 0, len(profiles))
	for _, profile := range profiles {
		dirs = append(dirs, filepath.Join(home, orcaProfilesDir, profile.Name(), "home"))
	}
	return dirs
}

// expandProfileHome resolves the ~ and $HOME spellings claude_config_dirs
// accepts, the prefixes the Claude hooks manager expands its targets with.
func expandProfileHome(path, home string) string {
	for _, prefix := range []string{"~/", "$HOME/", "${HOME}/"} {
		if strings.HasPrefix(path, prefix) {
			return filepath.Join(home, path[len(prefix):])
		}
	}
	return path
}

// A location is an existing inode, or a name relative to the last existing
// directory. A new home can lack both .config/claude and .claude.
type profileLocation struct {
	info    os.FileInfo
	path    string
	missing string
}

type profilePathComparison struct {
	caseFold map[string]bool
}

func (c *profilePathComparison) sameFile(a, b string) bool {
	left, ok := resolveExisting(a)
	if !ok {
		return true // An uncertain destination must never receive the template.
	}
	right, ok := resolveExisting(b)
	return !ok || c.sameResolvedPath(left, right)
}

func (c *profilePathComparison) sameResolvedPath(a, b profileLocation) bool {
	if !os.SameFile(a.info, b.info) {
		return false
	}
	if a.missing == b.missing {
		return true
	}
	if !strings.EqualFold(a.missing, b.missing) {
		return false
	}
	folds, known := c.foldsCase(a.path)
	return !known || folds
}

// Probe a real entry in the directory without creating a file in a profile.
// An inconclusive probe cannot establish that two spellings are distinct.
func (c *profilePathComparison) foldsCase(dir string) (folds, known bool) {
	if folds, ok := c.caseFold[dir]; ok {
		return folds, true
	}
	d, err := os.Open(dir)
	if err != nil {
		return false, false
	}
	defer d.Close()
	base := dir
	names, _ := d.Readdirnames(16)
	// An empty profile still has a directory entry. Only use it as a
	// witness when its containing directory is on the same volume.
	if len(names) == 0 {
		parent, err := os.Stat(filepath.Dir(dir))
		info, statErr := d.Stat()
		if err != nil || statErr != nil || parent.Sys().(*syscall.Stat_t).Dev != info.Sys().(*syscall.Stat_t).Dev {
			return false, false
		}
		base, names = filepath.Dir(dir), []string{filepath.Base(dir)}
	}
	for _, name := range names {
		// Only change an ASCII letter, like the ones in settings.json.
		i := strings.IndexAny(name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ")
		if i < 0 {
			continue
		}
		const caseBit = 'a' ^ 'A'
		alias := name[:i] + string(name[i]^caseBit) + name[i+1:]
		info, err := os.Lstat(filepath.Join(base, name))
		if err != nil {
			continue
		}
		other, err := os.Lstat(filepath.Join(base, alias))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			continue
		}
		folds = err == nil && os.SameFile(info, other)
		if c.caseFold == nil {
			c.caseFold = make(map[string]bool)
		}
		c.caseFold[dir] = folds
		return folds, true
	}
	return false, false
}

// Let the filesystem walk every parent component, including links before
// "..". Split preserves the raw prefix. Follow the final link ourselves so
// its missing target still has an identity, even through a chain of links.
func resolveExisting(path string) (profileLocation, bool) {
	seen := make(map[string]bool)
	var missing string
	for {
		info, err := os.Lstat(path)
		if err == nil && info.Mode()&os.ModeSymlink == 0 {
			return profileLocation{info, path, missing}, true
		}
		dir, name := filepath.Split(path)
		if err == nil {
			if seen[path] || len(seen) >= 64 {
				return profileLocation{}, false
			}
			seen[path] = true
			target, err := os.Readlink(path)
			if err != nil {
				return profileLocation{}, false
			}
			if !filepath.IsAbs(target) {
				target = dir + target
			}
			path = target
			continue
		}
		if !errors.Is(err, os.ErrNotExist) || name == "" || name == "." || name == ".." {
			return profileLocation{}, false
		}
		if len(seen) > 0 && missing != "" {
			return profileLocation{}, false // dangling intermediate directory
		}
		missing = filepath.Join(name, missing)
		// Only ordinary, as-yet uncreated directories can be absent. A
		// dangling link must lead to a definite existing parent.
		if len(seen) > 0 {
			if dir == "" {
				dir = "."
			}
			parent, err := filepath.EvalSymlinks(dir)
			if err != nil {
				return profileLocation{}, false
			}
			info, err := os.Stat(parent)
			return profileLocation{info, parent, missing}, err == nil && info.IsDir()
		}
		// Keep the prefix raw here too, including a configured profile's "..".
		path = strings.TrimRight(dir, string(filepath.Separator))
		if path == "" {
			path = "."
			if dir != "" {
				path = string(filepath.Separator)
			}
		}
	}
}

func aiSelectsClaude(selection *config.AIToolingConfig) bool {
	if selection == nil {
		return true
	}
	for _, id := range selection.Agents {
		if id == "claude" {
			return true
		}
	}
	return false
}

func (m *AIModule) Check(ctx context.Context, rc *RunContext) (*CheckResult, error) {
	if err := config.ValidateAIPolicy(rc.Config.Modules.AI.Policy); err != nil {
		return nil, err
	}
	changes, _, err := checkTemplatedFiles(rc, m.managedFiles(rc))
	if err != nil {
		return nil, err
	}

	if (rc.Config.Modules.AI.Tooling == nil && rc.Config.Modules.AI.AgentsSSOT) || (rc.Config.Modules.AI.Tooling != nil && len(rc.Config.Modules.AI.Tooling.Agents) > 0) {
		manager := aisettings.NewAgentsManager(rc.Runner, rc.HomeDir, rc.ExplicitHome)
		manager.Out = rc.out()
		manager.ExplicitHome = rc.ExplicitHome
		if selection := rc.Config.Modules.AI.Tooling; selection != nil {
			manager.SelectedTools = append([]string{}, selection.Agents...)
		}
		if rc.Config.Modules.AI.Tooling != nil {
			needed, err := manager.ContinuityPolicyNeeded()
			if err != nil {
				return nil, err
			}
			if needed {
				changes = append(changes, Change{Description: "install shared development context guidance", Command: "dot ai tools apply"})
			}
		}
		statuses, err := manager.Status()
		if err != nil {
			return nil, fmt.Errorf("agents SSOT status: %w", err)
		}
		applySet := make(map[string]bool)
		for _, id := range manager.DefaultApplyTools() {
			applySet[id] = true
		}
		for _, st := range statuses {
			if !applySet[st.Tool.ID] || st.Drift == "in-sync" {
				continue
			}
			if st.Drift == "source-invalid" || st.Drift == "shared-file" {
				changes = append(changes, Change{
					Description: fmt.Sprintf("%s instructions (%s): %s", st.Tool.ID, st.Drift, st.Detail),
				})
				continue
			}
			description := fmt.Sprintf("reapply agents SSOT to %s (%s)", st.Tool.ID, st.Drift)
			if st.Drift == "removal-pending" {
				description = "remove obsolete Grok rules " + st.TargetPath
			}
			changes = append(changes, Change{
				Description: description,
				Command:     fmt.Sprintf("dot ai agents apply --tool %s", st.Tool.ID),
			})
		}
	}
	if rc.Config.Modules.AI.HUD && rc.Config.Modules.AI.Tooling == nil {
		manager := aisettings.NewHUDManager(rc.Runner, rc.HomeDir)
		statuses, err := manager.Status(nil)
		if err != nil {
			return nil, fmt.Errorf("AI HUD status: %w", err)
		}
		for _, st := range statuses {
			if st.Drift == "in-sync" {
				continue
			}
			changes = append(changes, Change{
				Description: fmt.Sprintf("apply AI HUD to %s (%s)", st.ToolID, st.Drift),
				Command:     fmt.Sprintf("dot ai hud apply --tool %s", st.ToolID),
			})
		}
	}
	if aiSelectsClaude(rc.Config.Modules.AI.Tooling) {
		manager := &aisettings.ClaudeHooksManager{
			Runner:    rc.Runner,
			HomeDir:   rc.HomeDir,
			ExtraDirs: rc.Config.Modules.AI.ClaudeConfigDirs,
			Out:       rc.out(),

			ExplicitHome: rc.ExplicitHome,
		}
		status, err := manager.Status()
		if err != nil {
			return nil, fmt.Errorf("claude hooks status: %w", err)
		}
		for _, script := range status.Scripts {
			if script.State == "in-sync" {
				continue
			}
			command := "dot ai hooks apply"
			if script.State == "outdated" || script.State == "hand-edited" {
				command += " --force"
			}
			changes = append(changes, Change{
				Description: fmt.Sprintf("apply Claude hook %s (%s)", script.Name, script.State),
				Command:     command,
			})
		}
		for _, target := range status.Targets {
			if target.Drift == "in-sync" {
				continue
			}
			changes = append(changes, Change{
				Description: fmt.Sprintf("register Claude hooks in %s", target.Path),
				Command:     "dot ai hooks apply",
			})
		}
	}
	// modules.ai.skills configures read-only diagnostics. askill deploys new
	// selected skill links. Existing Maru links stay Maru-owned until maru#668.
	if mode := rc.Config.Modules.Git.CoauthorGuard; mode != "" && mode != aisettings.CoauthorGuardOff {
		manager := aisettings.NewCoauthorGuardManager(rc.Runner, rc.HomeDir, rc.ExplicitHome)
		status, err := manager.Status(mode)
		if err != nil {
			return nil, fmt.Errorf("coauthor guard status: %w", err)
		}
		if status.AgentsDrift != "in-sync" {
			changes = append(changes, Change{
				Description: fmt.Sprintf("apply coauthor guard AGENTS instruction (%s)", status.AgentsDrift),
				Command:     "dot ai coauthor-guard apply",
			})
		}
	}

	if selection := rc.Config.Modules.AI.Tooling; selection != nil {
		report, err := newModuleToolingEngine(rc).Run(ctx, *selection, aitooling.Inspect)
		if err != nil {
			return nil, err
		}
		for _, item := range report.Items {
			if !toolingStatusSatisfied(item) {
				changes = append(changes, Change{Description: fmt.Sprintf("%s: %s (%s)", item.ID, item.Status, item.Detail), Command: "dot ai tools apply"})
			}
		}
	}
	policyChanges, err := checkModulePolicy(ctx, rc)
	if err != nil {
		return nil, err
	}
	changes = append(changes, policyChanges...)
	return &CheckResult{Satisfied: len(changes) == 0, Changes: changes}, nil
}

func (m *AIModule) Apply(ctx context.Context, rc *RunContext) (*ApplyResult, error) {
	if err := config.ValidateAIPolicy(rc.Config.Modules.AI.Policy); err != nil {
		return nil, err
	}
	var messages []string
	var toolingErr, hooksErr error
	if selection := rc.Config.Modules.AI.Tooling; selection != nil {
		if err := aitooling.ValidateSelection(*selection); err != nil {
			return nil, err
		}
		report, err := newModuleToolingEngine(rc).Run(ctx, *selection, aitooling.Ensure)
		if err != nil && len(report.Items) == 0 {
			return nil, err
		}
		for _, item := range report.Items {
			messages = append(messages, fmt.Sprintf("%s: %s (%s)", item.ID, item.Status, item.Detail))
		}

		if ctx.Err() != nil {
			return &ApplyResult{Messages: messages}, ctx.Err()
		}
		for _, item := range report.Items {
			if item.Kind == "resource" || item.ID == "admission" {
				return &ApplyResult{Messages: messages}, fmt.Errorf("tooling admission blocked: %s", item.Detail)
			}
		}
		toolingErr = err
		if toolingErr == nil && (report.Failed > 0 || report.Deferred > 0) {
			toolingErr = fmt.Errorf("tooling incomplete: %d failed, %d deferred", report.Failed, report.Deferred)
		}
	}

	fileMessages, err := applyTemplatedFiles(rc, m.managedFiles(rc))
	if err != nil {
		return nil, err
	}
	messages = append(messages, fileMessages...)

	if mode := rc.Config.Modules.Git.CoauthorGuard; mode != "" && mode != aisettings.CoauthorGuardOff {
		manager := aisettings.NewCoauthorGuardManager(rc.Runner, rc.HomeDir, rc.ExplicitHome)
		result, err := manager.Apply(aisettings.CoauthorGuardOptions{Mode: mode, DryRun: rc.DryRun, ApplyAgents: rc.Config.Modules.AI.AgentsSSOT && rc.Config.Modules.AI.Tooling == nil})
		if err != nil {
			return nil, fmt.Errorf("applying coauthor guard AGENTS instruction: %w", err)
		}
		if result.AgentsChanged {
			messages = append(messages, "applied coauthor guard AGENTS instruction")
		}
		if result.AgentsApplied {
			messages = append(messages, "reapplied agents SSOT after coauthor guard update")
		}
	}

	if (rc.Config.Modules.AI.Tooling == nil && rc.Config.Modules.AI.AgentsSSOT) || (rc.Config.Modules.AI.Tooling != nil && len(rc.Config.Modules.AI.Tooling.Agents) > 0) {
		manager := aisettings.NewAgentsManager(rc.Runner, rc.HomeDir, rc.ExplicitHome)
		manager.Out = rc.out()
		manager.ExplicitHome = rc.ExplicitHome
		if selection := rc.Config.Modules.AI.Tooling; selection != nil {
			manager.SelectedTools = append([]string{}, selection.Agents...)
		}
		ssotMissing := !rc.Runner.FileExists(manager.SSOTPath())
		if ssotMissing {
			// Fresh machines enable agents_ssot by default, so the first apply
			// must scaffold the SSOT before rendering it to tool targets.
			if _, err := manager.Init(aisettings.InitOptions{}); err != nil {
				return nil, fmt.Errorf("scaffolding agents SSOT: %w", err)
			}
			messages = append(messages, fmt.Sprintf("scaffolded agents SSOT %s", manager.SSOTPath()))
		}
		if rc.Config.Modules.AI.Tooling != nil {
			changed, err := manager.EnsureContinuityPolicy()
			if err != nil {
				return nil, err
			}
			if changed {
				messages = append(messages, "updated shared development context guidance")
			}
		}
		if ssotMissing && rc.DryRun {
			// Dry-run writes nothing, so there is no SSOT to render yet.
			messages = append(messages, "dry-run: agents SSOT apply deferred until the SSOT is scaffolded")
		} else {
			result, err := manager.Apply(aisettings.ApplyOptions{Tools: manager.DefaultApplyTools(), DryRun: rc.DryRun})
			if err != nil {
				return nil, fmt.Errorf("applying agents SSOT: %w", err)
			}
			for _, item := range result.Items {
				switch {
				case item.Remove && result.DryRun:
					messages = append(messages, "would remove obsolete Grok rules "+item.TargetPath)
				case item.Remove:
					messages = append(messages, "removed obsolete Grok rules "+item.TargetPath)
				case item.Changed:
					messages = append(messages, fmt.Sprintf("applied agents SSOT to %s", item.TargetPath))
				}
			}
			messages = append(messages, result.Warnings...)
		}
	}
	if rc.Config.Modules.AI.HUD && rc.Config.Modules.AI.Tooling == nil {
		manager := aisettings.NewHUDManager(rc.Runner, rc.HomeDir)
		result, err := manager.Apply(aisettings.HUDOptions{DryRun: rc.DryRun})
		if err != nil {
			return nil, fmt.Errorf("applying AI HUD: %w", err)
		}
		for _, item := range result.Items {
			if item.Changed {
				messages = append(messages, fmt.Sprintf("applied AI HUD to %s", item.ToolID))
			}
		}
	}
	if aiSelectsClaude(rc.Config.Modules.AI.Tooling) {
		manager := &aisettings.ClaudeHooksManager{
			Runner:    rc.Runner,
			HomeDir:   rc.HomeDir,
			ExtraDirs: rc.Config.Modules.AI.ClaudeConfigDirs,
			Out:       rc.out(),

			ExplicitHome: rc.ExplicitHome,
		}
		result, err := manager.Apply(false)
		var blocked *aisettings.ClaudeHooksBlockedError
		switch {
		case errors.As(err, &blocked):
			hooksErr = err // other AI settings still apply; dot apply still fails
		case err != nil:
			return nil, fmt.Errorf("applying Claude hooks: %w", err)
		default:
			for _, path := range result.Written {
				verb := "applied"
				if result.DryRun {
					verb = "would apply"
				}
				messages = append(messages, fmt.Sprintf("%s Claude hooks to %s", verb, path))
			}
		}
	}

	policyMessages, policyErr := applyModulePolicy(ctx, rc)
	messages = append(messages, policyMessages...)
	return &ApplyResult{Changed: len(messages) > 0, Messages: messages}, errors.Join(toolingErr, hooksErr, policyErr)
}

func newModuleToolingEngine(rc *RunContext) *aitooling.Engine {
	home, _ := os.UserHomeDir()
	return aitooling.New(aitooling.Options{HomeDir: rc.HomeDir, ExplicitHome: rc.ExplicitHome || filepath.Clean(home) != filepath.Clean(rc.HomeDir), DryRun: rc.DryRun, Out: rc.out()})
}

func toolingStatusSatisfied(item aitooling.ItemResult) bool {
	switch item.Status {
	case "installed", "ready", "in-sync", "up-to-date", "pinned", "updated":
		return true
	case "update-available":
		return item.Installed != ""
	}
	return false
}

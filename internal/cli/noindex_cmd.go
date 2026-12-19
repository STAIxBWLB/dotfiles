package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/noindex"
	"github.com/STAIxBWLB/dotfiles/internal/ui"
)

// noindexLabel names the LaunchAgent that older releases installed to re-run the
// marker sweep. The sweep is gone (#622); the label stays so uninstall and the
// report can still find a job left behind.
const noindexLabel = "com.dotfiles.noindex"

func newNoindexCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "noindex [path...]",
		Short: "Report build dirs and worktrees Spotlight can index",
		Long: `Report regenerable directories and linked git worktrees that sit where
macOS Spotlight indexes them. Nothing is written.

Spotlight skips any path with a dot-prefixed component and any directory
whose name ends in .noindex, judged on the real path. The
.metadata_never_index marker, chflags hidden and tmutil addexclusion no
longer keep it out (macOS 27), so the fix is where the directory lives:

  - move it under a dot-prefixed directory (a repo's .worktrees/, ~/.cache);
    move a linked worktree with git worktree move, or run git worktree
    repair after a plain mv, so Git keeps track of it, or
  - keep the real directory dot-prefixed or *.noindex and leave a visible
    symlink where an app expects a fixed path:
      mv ~/orca/workspaces ~/orca/.workspaces
      ln -s .workspaces ~/orca/workspaces

System Settings > Spotlight > Search Privacy also excludes a path in place.
It has to be added by hand there; sudo mdutil -P /System/Volumes/Data
shows the list.

With no arguments this scans the default roots: project trees
(~/workspace, ~/Sites, ~/orca, ...) are walked for node_modules, target,
dist, venv, __pycache__ and linked worktrees, and cache trees
(~/node_modules_store, ~/Library/Caches) are judged at the top. Pass
paths to walk those instead. build/ and out/ are not reported: that is
where finished deliverables land, and they should stay findable.`,
		Args:         cobra.ArbitraryArgs,
		SilenceUsage: true,
		RunE:         runNoindex,
	}
	cmd.Flags().BoolP("verbose", "v", false, "list every directory found")
	cmd.AddCommand(newNoindexSetupCmd(), newNoindexUninstallCmd())
	return cmd
}

func runNoindex(cmd *cobra.Command, args []string) error {
	home := homeFromCmd(cmd)
	verbose, _ := cmd.Flags().GetBool("verbose")
	p := printerFrom(cmd)

	var opts noindex.Options
	if len(args) > 0 {
		for _, a := range args {
			// absPath expands ~ against the invoking user; under --home the
			// effective home is the one that matters.
			if strings.HasPrefix(a, "~/") {
				a = filepath.Join(home, a[2:])
			}
			path := absPath(a)
			if _, err := os.Stat(path); err != nil {
				return fmt.Errorf("path does not exist: %s", path)
			}
			opts.WalkRoots = append(opts.WalkRoots, path)
		}
	} else {
		opts.WalkRoots = noindex.DefaultWalkRoots(home)
		opts.CacheRoots = noindex.DefaultCacheRoots(home)
	}

	if _, err := os.Stat(noindexPlistPath(home)); err == nil {
		p.Warn("the retired noindex LaunchAgent is still installed; remove it with `%s`", noindexCommand(cmd, "uninstall"))
	}

	res := noindex.Scan(opts)
	found := res.Findings
	if n := len(res.Unreadable); n > 0 {
		p.Warn("%d directories could not be read, so the report is incomplete: %s", n, strings.Join(res.Unreadable, ", "))
	}
	if len(found) == 0 {
		if len(res.Unreadable) == 0 {
			p.Success("nothing found outside a path Spotlight skips")
		}
		return nil
	}

	p.Line("%d directories sit where Spotlight can index them", len(found))
	if verbose {
		for _, f := range found {
			p.Bullet(ui.StyleWarning.Render(ui.MarkWarn), fmt.Sprintf("%-12s %s", f.Kind, f.Path))
		}
	} else {
		counts := map[string]int{}
		var kinds []string
		for _, f := range found {
			if counts[f.Kind] == 0 {
				kinds = append(kinds, f.Kind)
			}
			counts[f.Kind]++
		}
		for _, k := range kinds {
			p.Bullet(ui.StyleWarning.Render(ui.MarkWarn), fmt.Sprintf("%-12s %d", k, counts[k]))
		}
	}
	p.Next("move them under a dot-prefixed or *.noindex directory, or add them in System Settings > Spotlight > Search Privacy (dot noindex --help)")
	if !verbose {
		p.Next("re-run with -v to list every path")
	}
	return nil
}

// noindexCommand spells a noindex subcommand for the home this run used, so
// a hint printed under --home does not send the user to their own home.
func noindexCommand(cmd *cobra.Command, sub string) string {
	line := strings.TrimSpace("dot noindex " + sub)
	if over, _ := cmd.Flags().GetString("home"); over != "" {
		line += " --home " + shellQuote(over)
	}
	return line
}

// newNoindexSetupCmd keeps the old subcommand name answering with the reason
// instead of falling through to the parent, which would read "setup" as a
// path that does not exist.
func newNoindexSetupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:          "setup",
		Short:        "Retired: the periodic marker sweep",
		Hidden:       true,
		Args:         cobra.ArbitraryArgs,
		SilenceUsage: true,
		RunE: func(c *cobra.Command, _ []string) error {
			return fmt.Errorf("noindex setup is retired: .metadata_never_index no longer keeps Spotlight out on macOS 27, so there is nothing to schedule; run `%s` for a report and `%s` to remove an installed job",
				noindexCommand(c, ""), noindexCommand(c, "uninstall"))
		},
	}
	// Accepted and ignored, so `setup --interval 6h` from older docs reaches
	// the retirement message instead of an unknown-flag error.
	cmd.Flags().String("interval", "", "ignored: the sweep is retired")
	_ = cmd.Flags().MarkHidden("interval")
	return cmd
}

func newNoindexUninstallCmd() *cobra.Command {
	return &cobra.Command{
		Use:          "uninstall",
		Short:        "Remove the LaunchAgent older releases installed",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(c *cobra.Command, _ []string) error {
			p := printerFrom(c)
			home := homeFromCmd(c)
			plist := noindexPlistPath(home)
			dryRun, _ := c.Flags().GetBool("dry-run")
			if dryRun {
				p.DryRun("remove %s", plist)
				return nil
			}
			if sameUserHome(c) {
				if err := bootoutNoindex(c.Context()); err != nil {
					return err
				}
			}
			if err := os.Remove(plist); err != nil && !os.IsNotExist(err) {
				return err
			}
			if !sameUserHome(c) {
				p.Success("removed %s", plist)
				p.Next("a job already loaded for that user keeps running until they log out or run `launchctl bootout gui/<their uid>/%s`", noindexLabel)
				return nil
			}
			p.Success("noindex LaunchAgent removed (existing .metadata_never_index files are inert and left in place)")
			return nil
		},
	}
}

// bootoutNoindex unloads the job from the invoking user's GUI domain and
// waits until launchd no longer knows it. A job that was never loaded passes:
// bootout fails and print already fails. One that stays loaded is an error,
// and the plist is kept so the report keeps naming it.
func bootoutNoindex(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	run := guardRunner(false)
	target := guiTarget() + "/" + noindexLabel
	// bootout can fail while the job is still exiting; whether it left the
	// domain is what decides.
	_, _ = run.Run(ctx, "launchctl", "bootout", target)
	for range 50 {
		if _, err := run.Run(ctx, "launchctl", "print", target); err != nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("%s is still loaded after launchctl bootout; run `launchctl bootout %s` and then `dot noindex uninstall` again", noindexLabel, target)
}

func noindexPlistPath(home string) string {
	return filepath.Join(home, "Library", "LaunchAgents", noindexLabel+".plist")
}

func guiTarget() string {
	return "gui/" + strconv.Itoa(os.Getuid())
}

// sameUserHome reports whether the effective home belongs to the invoking user.
// launchctl can only address gui/<our uid>, so under --home every launchctl
// call would hit the wrong domain with paths from another home.
func sameUserHome(cmd *cobra.Command) bool {
	over, _ := cmd.Flags().GetString("home")
	return over == ""
}

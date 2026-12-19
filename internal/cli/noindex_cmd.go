package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	osexec "os/exec"
	"path/filepath"
	"runtime"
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

  - move it under a dot-prefixed directory (a repo's .worktrees/, ~/.cache),
    using git worktree move for a linked worktree so Git keeps track of it;
    recreate a Python virtualenv as .venv instead, since its scripts keep
    the old path, or
  - keep the real directory dot-prefixed or *.noindex and leave a visible
    symlink at the old path where an app expects a fixed one.

System Settings > Spotlight > Search Privacy also excludes a path in
place, added by hand. The Cleanup and indexing section of the dotfiles
maintenance guide gives the commands for each way, including the repair
step after a plain mv.

With no arguments this scans the default roots: project trees
(~/workspace, ~/Sites, ~/orca, ...) are walked for node_modules, target,
dist, venv, ` + "`__pycache__`" + ` and linked worktrees, and cache trees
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
	home, err := noindexHome(cmd)
	if err != nil {
		return err
	}
	verbose, _ := cmd.Flags().GetBool("verbose")
	p := printerFrom(cmd)

	var opts noindex.Options
	if len(args) > 0 {
		for _, a := range args {
			// absPath expands ~ against the invoking user; under --home the
			// effective home is the one that matters.
			if strings.HasPrefix(a, "~/") {
				// Concatenate: Join would clean ~/link/.. to ~ before the
				// link is resolved.
				a = strings.TrimSuffix(home, "/") + "/" + a[2:]
			}
			path, err := noindex.Resolve(a)
			if errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("path does not exist: %q; check each component of it with ls -ld, then pass an existing directory, or omit the paths to scan the default roots", a)
			}
			if err != nil {
				return fmt.Errorf("cannot check %s: %w; check access with ls -ld on it and its parents, then re-run as a user who can read it", a, err)
			}
			opts.WalkRoots = append(opts.WalkRoots, path)
		}
	} else {
		opts.WalkRoots = noindex.DefaultWalkRoots(home)
		opts.CacheRoots = noindex.DefaultCacheRoots(home)
	}

	if _, err := os.Stat(noindexPlistPath(home)); err == nil {
		p.Warn("the retired noindex LaunchAgent is still installed; remove it with:")
		writeNoindexCommand(p.Err, noindexCommand(cmd, "uninstall"))
	}

	res := noindex.Scan(opts)
	found := res.Findings
	if n := len(res.Unreadable); n > 0 {
		p.Warn("%d directories could not be read, so the report is incomplete:", n)
		for _, err := range res.Unreadable {
			p.Bullet(ui.StyleWarning.Render(ui.MarkWarn), err.Error())
		}
		p.Next("check access with ls -ld on those paths, then re-run as the user who owns them")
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
// a hint printed under --home does not send the user to their own home. The
// home comes first: if a pasted line is ever cut, what runs on its own is
// the read-only report, never an unscoped uninstall.
func noindexCommand(cmd *cobra.Command, sub string) string {
	line := "dot"
	if over, _ := cmd.Flags().GetString("home"); over != "" {
		line += " --home " + shellQuote(over)
	}
	return strings.TrimSpace(line + " noindex " + sub)
}

// writeNoindexCommand prints a command the user is meant to paste on a line
// of its own and never wraps it: a home path can make it wider than the
// terminal, and a wrapped command pastes as two.
func writeNoindexCommand(w io.Writer, command string) {
	_, _ = fmt.Fprintln(ui.Output(w), "  "+ui.StyleAccent.Render(ui.MarkNext+" "+command))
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
			p := printerFrom(c)
			p.Warn("for a report, and to remove a job an older release installed, run:")
			writeNoindexCommand(p.Err, noindexCommand(c, ""))
			writeNoindexCommand(p.Err, noindexCommand(c, "uninstall"))
			return errors.New("noindex setup is retired: .metadata_never_index no longer keeps Spotlight out on macOS 27, so there is nothing to schedule; the commands above report and clean up")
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
			home, err := noindexHome(c)
			if err != nil {
				return err
			}
			plist := noindexPlistPath(home)
			dryRun, _ := c.Flags().GetBool("dry-run")
			if dryRun {
				p.DryRun("remove %s", plist)
				return nil
			}
			if sameUserHome(c) && noindexLaunchd {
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

// noindexLaunchd is whether there is a launchd to ask; on Linux an older
// release never installed the job.
var noindexLaunchd = runtime.GOOS == "darwin"

// launchctl print's exit statuses that mean the job is not loaded: the GUI
// domain has no such service, or there is no GUI domain at all (the user is
// not logged in to the desktop, for example over SSH), and a GUI-only job
// cannot be running without one.
const (
	launchctlNoSuchDomain  = 112
	launchctlNoSuchService = 113
)

// noindexLaunchctl runs launchctl and returns its exit status. err is set only
// when there is no status: launchctl did not start, or ctx ended.
var noindexLaunchctl = func(ctx context.Context, args ...string) (int, error) {
	err := osexec.CommandContext(ctx, "launchctl", args...).Run() // #nosec G204 -- fixed binary, fixed verbs
	var exitErr *osexec.ExitError
	if errors.As(err, &exitErr) && ctx.Err() == nil {
		return exitErr.ExitCode(), nil
	}
	if err != nil {
		return 0, err
	}
	return 0, nil
}

var noindexPollInterval = 100 * time.Millisecond

// bootoutNoindex unloads the job from the invoking user's GUI domain and waits
// until launchctl print says the domain no longer has it. Only that answer
// counts as gone: a job still loaded, or a probe that gives no answer, is an
// error, and the caller keeps the plist so the report keeps naming the job.
func bootoutNoindex(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	target := guiTarget() + "/" + noindexLabel
	retry := fmt.Sprintf("the plist is kept; run `launchctl bootout %s`, then `dot noindex uninstall` again", target)
	// bootout fails for a job that is not loaded and can fail while one is
	// still exiting; the print below decides.
	_, _ = noindexLaunchctl(ctx, "bootout", target)
	for range 50 {
		code, err := noindexLaunchctl(ctx, "print", target)
		switch {
		case err != nil:
			return fmt.Errorf("could not check whether %s is still loaded (launchctl print: %v); %s", noindexLabel, err, retry)
		case code == launchctlNoSuchService, code == launchctlNoSuchDomain:
			return nil
		case code != 0:
			return fmt.Errorf("launchctl print %s exited %d, so whether the job is gone is unknown; %s", target, code, retry)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("stopped before %s left launchd: %v; %s", noindexLabel, ctx.Err(), retry)
		case <-time.After(noindexPollInterval):
		}
	}
	return fmt.Errorf("%s is still loaded after launchctl bootout; %s", noindexLabel, retry)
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
// noindexHome is the selected home as the kernel resolves it, so every path
// built from it (default roots, the plist) is in that home: --home a/link/..
// is the parent of the link's target, where Join would make it a.
func noindexHome(cmd *cobra.Command) (string, error) {
	home := homeFromCmd(cmd)
	resolved, err := noindex.Resolve(home)
	if err != nil {
		return "", fmt.Errorf("cannot use home %s: %w; check it and its parents with ls -ld, then pass an existing home you can read with --home", home, err)
	}
	return resolved, nil
}

func sameUserHome(cmd *cobra.Command) bool {
	over, _ := cmd.Flags().GetString("home")
	return over == ""
}

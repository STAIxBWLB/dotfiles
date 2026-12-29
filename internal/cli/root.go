package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/remote"
	"github.com/STAIxBWLB/dotfiles/internal/ui"
)

// ErrUnknownCommand is returned by Execute when argv names no registered
// subcommand. Its message is never printed: unknownCommandGate has already
// written the user-facing guidance before this error reaches main.
var ErrUnknownCommand = errors.New("unknown command")

// NewRootCmd creates the root command with all subcommands.
func NewRootCmd(version, commit string) *cobra.Command {
	root := &cobra.Command{
		Use:   "dot",
		Short: "User environment & workspace management tool",
		Long: `dotfiles: Declarative user environment configuration with modular profiles.

Run without arguments to see a getting-started guide.
Run 'dot usecase' for detailed workflow examples.
Also available as 'dotfiles' for back-compat.`,
		Aliases:       []string{"dotfiles"},
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// No subcommand → show friendly welcome screen
			printWelcome(cmd, version, commit)
			return nil
		},
	}
	resolvedVer, resolvedCommit := ResolveVersion(version, commit)
	root.Version = resolvedVer + " (" + resolvedCommit + ")"

	// Persistent flags for all subcommands
	root.PersistentFlags().Bool("yes", false, "unattended mode (skip all prompts)")
	root.PersistentFlags().Bool("dry-run", false, "show what would be done without executing")
	root.PersistentFlags().String("config", "", "path to custom config YAML")
	root.PersistentFlags().String("home", "", "override home directory (for admin setup of other users)")

	// Existing commands
	root.AddCommand(newApplyCmd())
	root.AddCommand(newStatusCmd())
	root.AddCommand(newInitCmd())
	root.AddCommand(newDiffCmd())
	root.AddCommand(newSecretsCmd())
	root.AddCommand(newUpgradeCmd(version))
	root.AddCommand(newRollbackCmd())
	root.AddCommand(newReconfigureCmd())
	root.AddCommand(newVersionCmd(version, commit))
	root.AddCommand(newConfigCmd())
	root.AddCommand(newUsecaseCmd())
	root.AddCommand(newAICmd())

	// Shared `container` command (apple/container, docker or podman)
	root.AddCommand(newContainerCmd())

	// Workspace cleanup
	root.AddCommand(newCleanCmd())

	// Spotlight exclusion markers for build/cache dirs
	root.AddCommand(newNoindexCmd())

	// Sync (rsync workspace mirror: local cloud folder or SSH remote)
	root.AddCommand(newSyncCmd())
	root.AddCommand(newPeerCmd())

	// Cloudflare Tunnel SSH access
	root.AddCommand(newTunnelCmd())

	// Watchdog (runaway-process reaper, alerts)
	root.AddCommand(newWatchdogCmd())

	// GitHub transport fallback (ssh or https) for git remotes (#467)
	root.AddCommand(newGitCmd())

	// Resource admission (per-repo heavy-job slots + host-pressure gate)
	root.AddCommand(newAdmitCmd())

	// Remote hosts: heavy work in a container on another machine (#421)
	root.AddCommand(newRemoteCmd())

	// Claude Code safety hooks (careful + freeze)
	root.AddCommand(newGuardCmd())

	// Workspace commands
	root.AddCommand(newOpenCmd())
	root.AddCommand(newHubCmd())
	root.AddCommand(newStopCmd())
	root.AddCommand(newListCmd())
	root.AddCommand(newRegisterCmd())
	root.AddCommand(newUnregisterCmd())
	root.AddCommand(newLayoutsCmd())
	scopeProfileFlags(root)

	// macOS apps + settings backup/restore
	root.AddCommand(newAppsCmd())

	// One-stop interactive backup/restore wizards
	root.AddCommand(newBackupCmd())
	root.AddCommand(newRestoreCmd())

	// Profile snapshots (config + app lists + optional secrets)
	root.AddCommand(newProfileCmd())

	// Dual-workspace ops
	root.AddCommand(newWorkspaceDualCmd())

	configurePresentation(root)
	configureUsage(root)
	configureRootGroups(root)
	applyHelpMetadata(root)
	return root
}

func flagHomeOverride(cmd *cobra.Command) string {
	if cmd == nil {
		return ""
	}
	override, _ := cmd.Flags().GetString("home")
	return override
}

// homeOverrideFrom returns the raw home override for this run: the --home flag
// the root command registers above, falling back to $DOTFILES_HOME. Empty
// means "the process home", which is what every caller's own fallback then
// resolves.
//
// It is the first two steps of the shape apply.go, check.go and diff.go
// spell out inline; commands that also load state keep that spelling so the
// state fork stays visible beside them.
func homeOverrideFrom(cmd *cobra.Command) string {
	override := flagHomeOverride(cmd)
	if override == "" {
		override = os.Getenv("DOTFILES_HOME")
	}
	return override
}

// homeFor resolves the home a command operates on: the override when there is
// one, the process home otherwise. Commands that also load state keep the
// fork visible at their own call site and use homeOverrideFrom instead.
func homeFor(cmd *cobra.Command) string {
	home := homeOverrideFrom(cmd)
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return home
}

// knownSubcommands is the set of all registered subcommand names + built-ins.
// Used by Execute to decide whether to inject "open" for implicit project routing.
func knownSubcommands(cmd *cobra.Command) map[string]bool {
	names := map[string]bool{
		"help":       true,
		"completion": true,
	}
	for _, sub := range cmd.Commands() {
		names[sub.Name()] = true
		for _, alias := range sub.Aliases {
			names[alias] = true
		}
	}
	return names
}

// unknownCommandGate inspects argv and decides whether the first argument
// names a registered subcommand. On an unrecognized argument it writes the
// usage-error guidance to stderr and wraps ErrUnknownCommand as usage; otherwise it
// returns nil. It never terminates the process, so every deferred function
// registered by a caller between main and Execute still runs.
//
// The gate skips cobra's hidden runtime hooks (__complete, __completeNoDesc).
// Cobra registers them inside cmd.Execute() via InitDefaultCompletionCmd, so
// they're not yet present in knownSubcommands at gate time. User-facing
// commands never start with "__".
func unknownCommandGate(cmd *cobra.Command, args []string, stderr io.Writer) error {
	if len(args) <= 1 {
		return nil
	}
	first := args[1]
	if first == "" || first[0] == '-' || strings.HasPrefix(first, "__") {
		return nil
	}
	if knownSubcommands(cmd)[first] {
		return nil
	}
	catchClosedPipe() // no command runs after this, as in ReportError
	PrintError(stderr, usageError(cmd, fmt.Errorf("unknown command %q", first)))
	ui.WriteReportLine(stderr, "If you meant to launch a workspace:")
	ui.WriteNext(stderr, "dot open "+first)
	return usageError(cmd, ErrUnknownCommand)
}

// Execute runs the root command.
func Execute(version, commit string) error {
	cmd := NewRootCmd(version, commit)

	// If the first arg is not a known subcommand or flag, show an error
	// guiding the user to `dot open <project>` (explicit is safer than
	// implicit routing which could mask typos as project launches). The
	// decision is returned, not acted on here, so deferred cleanup
	// registered by any caller runs on this path.
	if err := unknownCommandGate(cmd, os.Args, cmd.ErrOrStderr()); err != nil {
		return err
	}

	return executeWithSignals(cmd)
}

// executeWithSignals lets owned child process groups finish cancellation and
// cleanup before main exits and releases the host-wide admission lock.
func executeWithSignals(cmd *cobra.Command) error {
	parent := cmd.Context()
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	go func() {
		select {
		case received := <-signals:
			if sig, ok := received.(syscall.Signal); ok {
				cancel(remote.Interrupt(sig))
			}
		case <-ctx.Done():
		}
	}()
	return cmd.ExecuteContext(ctx)
}

// scopeProfileFlags registers --profile and --module only on the commands that
// read them; as root persistent flags they appeared on every command, where
// they meant nothing (#380). init takes --profile as the profile to preselect.
func scopeProfileFlags(root *cobra.Command) {
	readers := map[string]bool{
		"apply": true, "diff": true, "config": true, "status": true, "init": true,
		"watchdog setup": true, "watchdog notify": true, "container setup": true,
	}
	var walk func(c *cobra.Command, path string)
	walk = func(c *cobra.Command, path string) {
		for _, sub := range c.Commands() {
			name := strings.TrimSpace(path + " " + sub.Name())
			if readers[name] {
				sub.Flags().String("profile", "", "profile name (minimal, full, server)")
				switch name {
				case "apply", "diff":
					sub.Flags().StringSlice("module", nil, "run specific modules only")
				}
			}
			walk(sub, name)
		}
	}
	walk(root, "")
}

// configurePresentation registers invocation-wide policy before binding the
// handlers. Local verbose flags keep their existing names and meanings.
func configurePresentation(root *cobra.Command) {
	mode := ui.ColorAuto
	root.PersistentFlags().Bool("ascii", false, "use ASCII markers regardless of locale")
	root.PersistentFlags().Var(&mode, "color", "color output: auto, always or never")
	root.PersistentFlags().Bool("verbose", false, "show library and debug logs on stderr")
	bindPresentation(root)
	configureHelp(root)
}

// bindPresentation scopes the registered handlers rather than relying on a
// post-run hook, which cobra skips when a handler returns an error.
func bindPresentation(cmd *cobra.Command) {
	if run := cmd.RunE; run != nil {
		cmd.RunE = func(c *cobra.Command, args []string) error {
			return withPresentation(c, func() error { return run(c, args) })
		}
	} else if run := cmd.Run; run != nil {
		// Adapt Run into RunE so a future wrapper error cannot be discarded.
		cmd.Run = nil
		cmd.RunE = func(c *cobra.Command, args []string) error {
			return withPresentation(c, func() error { run(c, args); return nil })
		}
	}
	for _, child := range cmd.Commands() {
		bindPresentation(child)
	}
}

type presentationWarningKey struct{}

// withPresentation scopes the process logger and native UI policy even on
// failure. Printer binds each human-output stream independently. Raw child
// process payloads keep their original writers. The CLI runs one command per process.
func withPresentation(cmd *cobra.Command, run func() error) error {
	mode := ui.ColorAuto
	if value, err := cmd.Flags().GetString("color"); err == nil {
		mode = ui.ColorMode(value)
	}
	json, _ := cmd.Flags().GetBool("json")
	ascii, _ := cmd.Flags().GetBool("ascii")
	restorePresentation, warning := ui.SetPresentation(os.Getenv, ascii)
	defer restorePresentation()
	if warning != "" {
		previousContext := cmd.Context()
		ctx := previousContext
		if ctx == nil {
			ctx = context.Background()
		}
		warned, _ := ctx.Value(presentationWarningKey{}).(bool)
		if !warned {
			ui.WriteWarning(ui.NewColorWriter(cmd.ErrOrStderr(), mode, json), warning)
			cmd.SetContext(context.WithValue(ctx, presentationWarningKey{}, true))
			defer cmd.SetContext(previousContext)
		}
	}
	restoreColor := ui.SetColorPolicy(mode, json)
	defer restoreColor()
	previous := slog.Default()
	// slog.SetDefault also redirects the standard log package. Restore that
	// bridge too; restoring only the slog pointer can leave a stale sink.
	logWriter, logFlags, logPrefix := log.Writer(), log.Flags(), log.Prefix()
	slog.SetDefault(commandLogger(cmd))
	defer func() {
		slog.SetDefault(previous)
		log.SetOutput(logWriter)
		log.SetFlags(logFlags)
		log.SetPrefix(logPrefix)
	}()
	return run()
}

// commandLogger hides library execution details by default, while preserving
// warnings and errors. Dry-run keeps INFO previews visible. User-facing
// progress remains on the Printer path.
func commandLogger(cmd *cobra.Command) *slog.Logger {
	verbose, _ := cmd.Flags().GetBool("verbose")
	level := slog.LevelWarn
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	if dryRun {
		level = slog.LevelInfo
	}
	if verbose {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), &slog.HandlerOptions{Level: level}))
}

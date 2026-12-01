package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	osexec "os/exec"
	"strings"
	"syscall"

	"github.com/STAIxBWLB/dotfiles/internal/aitooling"
	"github.com/STAIxBWLB/dotfiles/internal/config"
	"github.com/STAIxBWLB/dotfiles/internal/resourceguard"
	"github.com/spf13/cobra"
)

func newAIFamilyCmd() *cobra.Command {
	c := &cobra.Command{Use: "family", Short: "Manage agent family tools through asuite", Long: `Delegate agent family operations to asuite. Changes use maintenance admission.
Status and dry runs do not acquire the maintenance slot.
Install the suite manager first with 'dot ai suite install'.
To adopt tools previously installed by dot, run:
  dot ai family install <ids> --adopt
Adoption replaces existing ~/.local/bin/<bin> entries, including regular files.`}
	install := &cobra.Command{Use: "install <id>... | --all", Short: "Install and activate family tools", RunE: func(cmd *cobra.Command, args []string) error {
		all, _ := cmd.Flags().GetBool("all")
		version, _ := cmd.Flags().GetString("version")
		adopt, _ := cmd.Flags().GetBool("adopt")
		if all && adopt {
			return usageError(cmd, errors.New("--adopt cannot be combined with --all; name the tool IDs to adopt"))
		}
		if all == (len(args) > 0) {
			return usageError(cmd, errors.New("name one or more tool IDs, or pass --all"))
		}
		if version != "" && len(args) != 1 {
			return usageError(cmd, errors.New("--version needs exactly one id"))
		}
		argv := append([]string{"install"}, args...)
		if all {
			argv = append(argv, "--all")
		}
		if version != "" {
			argv = append(argv, "--version", strings.TrimPrefix(version, "v"))
		}
		if adopt {
			argv = append(argv, "--adopt")
		}
		return runFamilyMutation(cmd, argv)
	}}
	install.Flags().String("version", "", "exact X.Y.Z version to install, with one id")
	install.Flags().Bool("all", false, "install every tool in the asuite catalog")
	install.Flags().Bool("adopt", false, "replace existing ~/.local/bin entries for the selected tools")
	update := &cobra.Command{Use: "update [id...]", Short: "Update selected or active family tools", RunE: func(cmd *cobra.Command, args []string) error {
		return runFamilyMutation(cmd, append([]string{"update"}, args...))
	}}
	status := &cobra.Command{Use: "status", Short: "Show each family tool's current and previous versions", Args: cobra.NoArgs, RunE: runFamilyStatus}
	rollback := &cobra.Command{Use: "rollback <id>", Short: "Activate the previous family tool version", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		return runFamilyMutation(cmd, append([]string{"rollback"}, args...))
	}}
	c.AddCommand(install, update, status, rollback)
	return c
}

func newAISuiteCmd() *cobra.Command {
	c := &cobra.Command{Use: "suite", Short: "Manage the asuite binary"}
	install := &cobra.Command{Use: "install", Short: "Install or update asuite from a verified release", Example: "  dot ai suite install", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		minimum, err := suiteMinimumForCmd(cmd)
		if err != nil {
			return err
		}
		version, _ := cmd.Flags().GetString("version")
		detail, err := familyEngine(cmd).InstallSuite(cmd.Context(), minimum, version)
		if err != nil {
			return suiteExit(err)
		}
		printerFrom(cmd).Line("%s", detail)
		return nil
	}}
	install.Flags().String("version", "", "release version to install (defaults to the configured minimum)")
	c.AddCommand(install)
	return c
}

func suiteMinimumForCmd(cmd *cobra.Command) (string, error) {
	path, _ := cmd.Flags().GetString("config")
	if path != "" {
		cfg, err := config.Load("", path, nil)
		if err != nil {
			return "", err
		}
		return cfg.Modules.AI.SuiteMinVersion, nil
	}
	var state *config.UserState
	var err error
	if home := homeOverrideFrom(cmd); home != "" {
		state, err = config.LoadStateForHome(home)
	} else {
		state, err = config.LoadState()
	}
	if err != nil {
		return "", err
	}
	return state.Modules.AI.SuiteMinVersion, nil
}

func familyEngine(cmd *cobra.Command) *aitooling.Engine {
	dry, _ := cmd.Flags().GetBool("dry-run")
	return aitooling.New(aitooling.Options{HomeDir: homeFor(cmd), ExplicitHome: homeOverrideFrom(cmd) != "", DryRun: dry, Out: cmd.ErrOrStderr()})
}

func runFamilyMutation(cmd *cobra.Command, args []string) error {
	if dry, _ := cmd.Flags().GetBool("dry-run"); dry {
		args = append(args, "--dry-run")
	}
	return runFamilySuite(cmd, cmd.OutOrStdout(), args...)
}

func runFamilySuite(cmd *cobra.Command, out io.Writer, args ...string) error {
	minimum, err := suiteMinimumForCmd(cmd)
	if err != nil {
		return err
	}
	return suiteExit(familyEngine(cmd).RunSuite(cmd.Context(), minimum, cmd.InOrStdin(), out, cmd.ErrOrStderr(), args...))
}

func suiteExit(err error) error {
	var deferred *resourceguard.DeferredError
	if errors.As(err, &deferred) {
		return &ExitCodeError{Code: ExitDeferred, Err: err}
	}
	var exited *osexec.ExitError
	if errors.As(err, &exited) {
		code := exited.ExitCode()
		if status, ok := exited.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			code = 128 + int(status.Signal())
		}
		return &ExitCodeError{Code: code, Err: err}
	}
	return err
}

func runFamilyStatus(cmd *cobra.Command, _ []string) error {
	var stdout bytes.Buffer
	if err := runFamilySuite(cmd, &stdout, "list", "--json"); err != nil {
		if stdout.Len() != 0 {
			_, _ = stdout.WriteTo(cmd.OutOrStdout())
		}
		return err
	}
	var report struct {
		Tools []struct {
			ID        string   `json:"id"`
			Current   string   `json:"current"`
			Previous  string   `json:"previous"`
			Installed []string `json:"installed"`
		} `json:"tools"`
		InspectionWarning string `json:"inspection_warning"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil || report.Tools == nil {
		return errors.New("asuite list returned an incompatible report; run dot ai suite install")
	}
	p := printerFrom(cmd)
	for _, tool := range report.Tools {
		line := tool.ID + ": not-installed"
		if tool.Current != "" {
			line = tool.ID + ": active current " + tool.Current
		}
		if tool.Previous != "" {
			line += ", previous " + tool.Previous
		}
		if len(tool.Installed) > 0 {
			line += " (installed: " + strings.Join(tool.Installed, ", ") + ")"
		}
		p.Line("%s", line)
	}
	if report.InspectionWarning != "" {
		p.Warn("%s", report.InspectionWarning)
	}
	return nil
}

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/STAIxBWLB/dotfiles/internal/aisettings"
	"github.com/STAIxBWLB/dotfiles/internal/aitooling"
	"github.com/STAIxBWLB/dotfiles/internal/config"
	"github.com/STAIxBWLB/dotfiles/internal/resourceguard"
	"github.com/STAIxBWLB/dotfiles/internal/ui"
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
		if version != "" && !aitooling.StableVersion(version) {
			return usageError(cmd, fmt.Errorf("--version %q is not a stable X.Y.Z release; pass a version such as 1.2.3", version))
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
		return runFamilyMutation(cmd, args, argv)
	}}
	install.Flags().String("version", "", "exact X.Y.Z version to install, with one id")
	install.Flags().Bool("all", false, "install every tool in the asuite catalog")
	install.Flags().Bool("adopt", false, "replace existing ~/.local/bin entries for the selected tools")
	update := &cobra.Command{Use: "update [id...]", Short: "Update selected or active family tools", RunE: func(cmd *cobra.Command, args []string) error {
		return runFamilyMutation(cmd, args, append([]string{"update"}, args...))
	}}
	status := &cobra.Command{Use: "status", Short: "Show each family tool's current and previous versions", Args: cobra.NoArgs, RunE: runFamilyStatus}
	rollback := &cobra.Command{Use: "rollback <id>", Short: "Activate the previous family tool version", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		return runFamilyMutation(cmd, args, append([]string{"rollback"}, args...))
	}}
	c.AddCommand(install, update, status, rollback)
	return c
}

func newAISuiteCmd() *cobra.Command {
	c := &cobra.Command{Use: "suite", Short: "Manage the asuite binary"}
	install := &cobra.Command{Use: "install", Short: "Install or update asuite from a verified release", Long: "Install or update the verified asuite binary and link asuite and ast in\n~/.local/bin.", Example: "  dot ai suite install", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		minimum, err := suiteMinimumForCmd(cmd)
		if err != nil {
			return err
		}
		version, _ := cmd.Flags().GetString("version")
		allowDowngrade, _ := cmd.Flags().GetBool("allow-downgrade")
		result, err := familyEngine(cmd).InstallSuite(cmd.Context(), minimum, version, allowDowngrade)
		if err != nil {
			return suiteExit(err)
		}
		if result.Path != "" {
			auditSuiteEventBestEffort(cmd, "ai.suite.install", map[string]any{"version": result.Version, "path": result.Path})
		}
		p := printerFrom(cmd)
		p.Line("%s", result.Detail)
		for _, warning := range result.Warnings {
			p.Warn("%s", warning)
		}
		return nil
	}}
	install.Flags().String("version", "", "release version to install (defaults to the configured minimum)")
	install.Flags().Bool("allow-downgrade", false, "replace a newer installed asuite with --version")
	doctor := &cobra.Command{
		Use:   "doctor",
		Short: "Check asuite and leftovers from the legacy family store",
		Long: `Check that asuite is installed at the configured minimum version, list family
tools still served from ~/.local/share/dotfiles/tools/, and list host config
entries that still name a path inside that legacy store. Read-only: nothing is
written and no admission slot is taken. Exit 1 when asuite is missing or too
old; legacy leftovers are warnings.`,
		Example: "  dot ai suite doctor\n  dot ai suite doctor --json",
		Args:    cobra.NoArgs,
		RunE:    runSuiteDoctor,
	}
	doctor.Flags().Bool("json", false, "print JSON")
	c.AddCommand(install, doctor)
	return c
}

func runSuiteDoctor(cmd *cobra.Command, _ []string) error {
	var minimum string
	if filepath.IsAbs(homeFor(cmd)) {
		var err error
		minimum, err = suiteMinimumForCmd(cmd)
		if err != nil {
			return err
		}
	}
	report := familyEngine(cmd).SuiteDoctor(cmd.Context(), minimum)
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return err
		}
	} else {
		p := printerFrom(cmd)
		p.Header("Suite Doctor")
		var summary ui.CheckSummary
		for _, f := range report.Findings {
			text := f.Detail
			if f.Path != "" {
				loc := f.Path
				if f.Line > 0 {
					loc = fmt.Sprintf("%s:%d", f.Path, f.Line)
				}
				text += " " + ui.StyleHint.Render(loc)
			}
			switch f.State {
			case aitooling.SuiteFindingOK:
				summary.OK++
				p.Bullet(ui.StyleSuccess.Render(ui.MarkPresent), text)
			case aitooling.SuiteFindingWarn:
				summary.Warnings++
				p.Bullet(ui.StyleHint.Render(ui.MarkPartial), text)
			default:
				summary.Failed++
				p.Bullet(ui.StyleError.Render(ui.MarkFail), text)
			}
			if f.Next != "" {
				p.NextNested("%s", f.Next)
			}
		}
		p.Summary(summary)
	}
	if report.Failed() {
		return &ExitCodeError{Code: 1, Err: suiteDoctorFailure(report)}
	}
	return nil
}

// suiteDoctorFailure names the first failing finding's cause and next step.
func suiteDoctorFailure(report aitooling.SuiteDoctorReport) error {
	for _, f := range report.Findings {
		if f.State != aitooling.SuiteFindingFail {
			continue
		}
		if f.Next != "" {
			return fmt.Errorf("%s; next: %s", f.Detail, f.Next)
		}
		return errors.New(f.Detail)
	}
	return errors.New("asuite is not ready")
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

func runFamilyMutation(cmd *cobra.Command, ids, args []string) error {
	for _, id := range ids {
		if strings.HasPrefix(id, "-") {
			return usageError(cmd, fmt.Errorf("tool ID %q begins with a dash; use a tool ID from dot ai family status", id))
		}
	}
	dry, _ := cmd.Flags().GetBool("dry-run")
	if dry {
		args = append(args, "--dry-run")
	}
	if err := runFamilySuite(cmd, cmd.OutOrStdout(), args...); err != nil {
		return err
	}
	if !dry {
		auditSuiteEventBestEffort(cmd, "ai.family."+args[0], map[string]any{
			"subcommand": args[0],
			"ids":        append([]string{}, ids...),
			"exit_code":  0,
		})
	}
	return nil
}

func auditSuiteEventBestEffort(cmd *cobra.Command, event string, payload map[string]any) {
	if _, err := aisettings.AppendAIEvent(homeFor(cmd), event, payload); err != nil {
		printerFrom(cmd).Warn("audit log write failed: %v", err)
	}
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
		return &ExitCodeError{Code: code, Err: fmt.Errorf("asuite exited with status %d; its output above names the cause; check the installation with dot ai suite doctor", code)}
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

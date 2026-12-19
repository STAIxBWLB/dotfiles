package cli

import (
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/spf13/pflag"
)

func newAIFamilyCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "family",
		Hidden: true,
		// Even --help must reach the refusal. Keep the old flags out of completion.
		DisableFlagParsing: true,
		RunE:               retiredFamilyError,
	}
}

func retiredFamilyError(cmd *cobra.Command, args []string) error {
	flags := pflag.NewFlagSet("family", pflag.ContinueOnError)
	flags.AddFlagSet(cmd.InheritedFlags())
	flags.BoolP("help", "h", false, "")
	all := flags.Bool("all", false, "")
	adopt := flags.Bool("adopt", false, "")
	version := flags.String("version", "", "")
	parseErr := flags.Parse(args)

	engine := familyEngine(cmd)
	dry, _ := flags.GetBool("dry-run")
	prefix := engine.SuiteCommandPrefix()
	status := prefix + "asuite status"
	change := engine.SuiteMutationHint
	if dry {
		// Do not probe the version. Older status commands can recover pending
		// secrets writes, so keep the original list query as the fallback.
		status = prefix + "asuite list --json for tool versions. On asuite 0.1.26 or later, use " + status + " --read-only"
		change = func(action string) string {
			return prefix + "asuite " + action + " --dry-run"
		}
	}
	refuse := func(hint string) error {
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("dot ai family has been retired. Use %s", hint)}
	}
	if parseErr != nil {
		return refuse(status + " to check the available tools")
	}
	if flags.NArg() == 0 {
		return refuse(strings.Join([]string{change("install <id>"), change("update"), change("rollback <id>"), status}, "\n  "))
	}

	// Never turn arbitrary input or a flag after -- into a suggested shell command.
	ids := flags.Args()[1:]
	for _, id := range ids {
		if !aitooling.ValidSuiteToolID(id) {
			return refuse(status + " to find a tool ID")
		}
	}
	switch flags.Arg(0) {
	case "install":
		if *all && (len(ids) != 0 || *adopt || *version != "") {
			return refuse(status + " to choose individual tools for installation")
		}
		if *all {
			return refuse(change("install --all"))
		}
		if len(ids) == 0 {
			ids = []string{"<id>"}
		}
		action := "install " + strings.Join(ids, " ")
		if *version != "" {
			if len(ids) != 1 || !aitooling.StableVersion(*version) {
				return refuse(change("install <id> --version X.Y.Z"))
			}
			action += " --version " + strings.TrimPrefix(*version, "v")
		}
		if *adopt {
			action += " --adopt"
		}
		return refuse(change(action))
	case "update":
		return refuse(change(strings.Join(flags.Args(), " ")))
	case "rollback":
		if len(ids) != 1 {
			return refuse(change("rollback <id>"))
		}
		return refuse(change("rollback " + ids[0]))
	default:
		return refuse(status)
	}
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

func auditSuiteEventBestEffort(cmd *cobra.Command, event string, payload map[string]any) {
	if _, err := aisettings.AppendAIEvent(homeFor(cmd), event, payload); err != nil {
		printerFrom(cmd).Warn("audit log write failed: %v", err)
	}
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

package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/aimodels"
	"github.com/STAIxBWLB/dotfiles/internal/config"
	"github.com/STAIxBWLB/dotfiles/internal/ui"
)

func newAIModelsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "models",
		Short: "Compare configured models with the last observed backends",
		Long: `Show configured model IDs, labels and the most recent observations for
Qwen, pi, jcode and OpenCode. By default this command reads local files only.

To label a location, add a provider ID, resolved model ID or configured
server (for example https://llm.example) under locations in
~/.config/dotfiles/ai-locations.yaml. The first matching key in that order wins.

--probe sends one chat completion with max_tokens set to 1 for each distinct
endpoint, model, key and header set. This can incur charges. The request
carries the provider headers OpenCode's config sets (options.headers), and a
pi key written as !command is read by running that command, only with --probe
and never with --dry-run. Header values, the command and its output are never
printed or saved. Successful observations and
the last 50 changes are kept locally. --dry-run skips probes and writes.`,
		Args: cobra.NoArgs,
		RunE: runAIModels,
	}
	cmd.Flags().Bool("probe", false, "send a potentially billable request to each configured route")
	cmd.Flags().Duration("timeout", aimodels.DefaultTimeout, "time limit per probe")
	cmd.Flags().Bool("history", false, "include the last 50 recorded changes")
	cmd.Flags().Bool("json", false, "emit a dot.ai.models/v1 JSON report")
	cmd.AddCommand(newLabelsCmd(), newAIModelsNamesCmd(), newAIModelsProvidersCmd(), newAIModelProfilesCmd(), newAIRecommendCmd())
	return cmd
}

func runAIModels(cmd *cobra.Command, _ []string) error {
	flags := cmd.Flags()
	timeout, _ := flags.GetDuration("timeout")
	if timeout <= 0 {
		return fmt.Errorf("invalid probe duration. Set --timeout to a positive duration such as 20s")
	}
	probe, _ := flags.GetBool("probe")
	dry, _ := flags.GetBool("dry-run")
	history, _ := flags.GetBool("history")
	asJSON, _ := flags.GetBool("json")
	opts, targets, warnings := aiModelInputs(cmd)
	opts.Probe, opts.Timeout, opts.History = probe && !dry, timeout, history
	p := printerFrom(cmd)
	for _, warning := range warnings {
		p.Warn("%s. Check the agent config file and retry", modelCell(warning.Error()))
	}
	report, err := aimodels.Inspect(cmd.Context(), targets, opts)
	if err != nil {
		return err
	}
	if report.Warning != "" {
		p.Warn("%s", modelCell(report.Warning))
	}
	if asJSON {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
	}
	printAIModels(p, report, history)
	return nil
}

func aiModelInputs(cmd *cobra.Command) (aimodels.Options, []aimodels.Target, []error) {
	opts, getenv := aiModelOptions(cmd)
	targets, warnings := aimodels.Discover(opts.Home, getenv)
	return opts, targets, warnings
}

func aiModelOptions(cmd *cobra.Command) (aimodels.Options, func(string) string) {
	home := homeFromCmd(cmd)
	explicit := homeOverrideFrom(cmd) != ""
	getenv := os.Getenv
	if explicit {
		// Pinned homes ignore the caller's agent and XDG directories.
		getenv = func(string) string { return "" }
	}
	return aimodels.Options{
		Home: home, ExplicitHome: explicit,
		LocationFile: filepath.Join(config.ConfigHome(home, explicit), "dotfiles", "ai-locations.yaml"),
	}, getenv
}

func newAIModelsNamesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use: "names", Short: "Compare or apply configured display names",
		Example: `dot ai models names --check
  dot ai models names --apply --dry-run`,
		Args: cobra.NoArgs, RunE: runAIModelNames,
	}
	cmd.Flags().Bool("check", false, "exit 1 when a managed name is missing or differs")
	cmd.Flags().Bool("json", false, "emit a dot.ai.models.names/v1 report")
	cmd.Flags().Bool("apply", false, "update managed names in existing agent config entries")
	cmd.MarkFlagsMutuallyExclusive("apply", "check")
	cmd.MarkFlagsMutuallyExclusive("apply", "json")
	return cmd
}

func runAIModelNames(cmd *cobra.Command, _ []string) error {
	flags := cmd.Flags()
	apply, _ := flags.GetBool("apply")
	dry, _ := flags.GetBool("dry-run")
	opts, getenv := aiModelOptions(cmd)
	p := printerFrom(cmd)
	if apply {
		result, err := aimodels.ApplyNames(cmd.Context(), opts, getenv, dry)
		for _, refusal := range result.Refusals {
			p.Warn("%s", modelCell(refusal.Error()))
		}
		if err != nil {
			return fmt.Errorf("%s", modelCell(err.Error()))
		}
		for _, file := range result.Files {
			for _, row := range file.Rows {
				p.Line("%s %s: %s -> %s", modelCell(file.File), modelCell(row.SourceField), modelCell(row.Current), modelCell(row.Wanted))
			}
			if !dry {
				p.Line("Updated %s (backup %s).", modelCell(file.File), modelCell(file.Backup))
			}
		}
		switch {
		case len(result.Files) == 0:
			p.Line("No config files changed.")
		case dry:
			p.Line("Would update %d config file(s).", len(result.Files))
		default:
			p.Line("Updated %d config file(s). Agents show the new names after their next launch.", len(result.Files))
		}
		if len(result.Refusals) > 0 {
			return fmt.Errorf("some agent configs were refused. Address the reported errors and retry")
		}
		return nil
	}

	report, err := aimodels.ModelNames(opts, getenv)
	for _, warning := range report.Warnings {
		p.Warn("%s", modelCell(warning.Error()))
	}
	if err != nil {
		return fmt.Errorf("%s", modelCell(err.Error()))
	}
	if asJSON, _ := flags.GetBool("json"); asJSON {
		err = json.NewEncoder(cmd.OutOrStdout()).Encode(report)
	} else {
		table := tabwriter.NewWriter(p.Out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(table, "AGENT	SCOPE	CONFIGURED	CURRENT NAME	WANTED NAME	STATUS")
		for _, row := range report.Rows {
			fmt.Fprintf(table, "%s	%s	%s	%s	%s	%s\n", modelCell(row.Agent), row.Scope, modelCell(row.Configured),
				modelCell(row.Current), modelCell(row.Wanted), row.Status)
		}
		err = table.Flush()
	}
	if err != nil {
		return fmt.Errorf("cannot write names report: %w. Check the output destination and retry", err)
	}
	if check, _ := flags.GetBool("check"); check {
		for _, row := range report.Rows {
			if row.NeedsChange() {
				return fmt.Errorf("managed display names differ. Review the report and run dot ai models names --apply to update them")
			}
		}
	}
	return nil
}

func newAIModelsProvidersCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "providers", Short: "Inspect and rename configured OpenCode providers"}
	show := &cobra.Command{
		Use: "show opencode [<provider>]", Short: "Show provider details and references",
		Example: "dot ai models providers show opencode --json",
		Args:    openCodeProviderArgs(cobra.RangeArgs(1, 2)), RunE: runAIModelProvidersShow,
	}
	show.Flags().Bool("json", false, "emit a dot.ai.models.providers/v1 report")
	rename := &cobra.Command{
		Use: "rename opencode <old> <new>", Short: "Rename an OpenCode V1 provider and its references",
		Example: "dot ai models providers rename opencode old-provider new-provider --dry-run",
		Args:    openCodeProviderArgs(cobra.ExactArgs(3)), RunE: runAIModelProvidersRename,
	}
	rename.Flags().String("name", "", "set the renamed provider's display name")
	cmd.AddCommand(show, rename)
	return cmd
}

func openCodeProviderArgs(count cobra.PositionalArgs) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) > 0 && args[0] != "opencode" {
			return fmt.Errorf("provider commands support OpenCode only. Pass opencode as the first argument")
		}
		return count(cmd, args)
	}
}

func runAIModelProvidersShow(cmd *cobra.Command, args []string) error {
	opts, getenv := aiModelOptions(cmd)
	id := ""
	if len(args) == 2 {
		id = args[1]
	}
	report, err := aimodels.ShowOpenCodeProviders(opts, getenv, id)
	if err != nil {
		return fmt.Errorf("%s", modelCell(err.Error()))
	}
	p := printerFrom(cmd)
	for _, warning := range report.Warnings {
		p.Warn("%s", modelCell(warning.Error()))
	}
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
	}
	if len(report.Providers) == 0 {
		p.Line("No configured OpenCode providers found.")
	}
	for _, row := range report.Providers {
		p.Line("%s  %s  %s", modelCell(row.ID), modelCell(row.Name), modelCell(row.Server))
		for _, file := range row.Files {
			p.Line("  Definition: %s", modelCell(file))
		}
		for _, model := range row.Models {
			p.Line("  Model: %s  %s", modelCell(model.ID), modelCell(model.Name))
		}
		for _, ref := range row.References {
			p.Line("  Reference: %s %s  %s", modelCell(ref.File), modelCell(ref.Field), modelCell(ref.Value))
		}
		if row.LocationKey != "" {
			p.Line("  Location: %s  %s", modelCell(row.LocationKey), modelCell(row.Location))
		}
		printProviderManualReferences(p, "Plugins", row.Plugins, nil)
		printProviderManualReferences(p, "Markdown references", nil, row.Markdown)
	}
	return nil
}

func runAIModelProvidersRename(cmd *cobra.Command, args []string) error {
	opts, getenv := aiModelOptions(cmd)
	edit := aimodels.ProviderRename{Old: args[1], New: args[2]}
	edit.DryRun, _ = cmd.Flags().GetBool("dry-run")
	if cmd.Flags().Changed("name") {
		name, _ := cmd.Flags().GetString("name")
		edit.Name = &name
	}
	result, err := aimodels.RenameOpenCodeProvider(cmd.Context(), opts, getenv, edit)
	if err != nil {
		return fmt.Errorf("%s", modelCell(err.Error()))
	}
	p := printerFrom(cmd)
	for _, warning := range result.Warnings {
		p.Warn("%s", modelCell(warning.Error()))
	}
	if result.AlreadyRenamed {
		p.Line("OpenCode provider %s is absent and %s exists. No files changed.", modelCell(edit.Old), modelCell(edit.New))
	} else if edit.DryRun {
		for _, change := range result.Changes {
			p.Line("%s %s: %s -> %s", modelCell(change.File), modelCell(change.Field), modelCell(change.Value), modelCell(change.After))
		}
		p.Line("Dry run. No files changed.")
	} else {
		for _, file := range result.Files {
			p.Line("Updated %s (backup %s).", modelCell(file.File), modelCell(file.Backup))
		}
		p.Line("OpenCode uses the new provider ID after its next launch. The next probe uses the same configured model and server.")
	}
	printProviderManualReferences(p, "Update by hand", result.Plugins, result.Markdown)
	return nil
}

func printProviderManualReferences(p *Printer, title string, plugins []aimodels.ProviderPluginMatch, markdown []aimodels.ProviderMarkdownMatch) {
	if len(plugins) == 0 && len(markdown) == 0 {
		return
	}
	p.Section(title)
	for _, match := range plugins {
		if match.UnscannedSymlink {
			p.Line("  %s: symlink, not scanned. Check it by hand.", modelCell(match.File))
			continue
		}
		lines := make([]string, len(match.Lines))
		for i, line := range match.Lines {
			lines[i] = strconv.Itoa(line)
		}
		p.Line("  %s (lines %s)", modelCell(match.File), strings.Join(lines, ", "))
	}
	for _, match := range markdown {
		if match.UnscannedSymlink {
			p.Line("  %s: symlink, not scanned. Check it by hand.", modelCell(match.File))
		} else {
			p.Line("  %s (%s)", modelCell(match.File), modelCell(match.Field))
		}
	}
}

func newLabelsCmd() *cobra.Command {
	labels := &cobra.Command{Use: "labels", Short: "Read or edit offline model labels"}
	list := &cobra.Command{
		Use: "list", Short: "List map entries and the agents they label", Args: cobra.NoArgs, RunE: runAIModelLabels,
		Example: "dot ai models labels list --json",
	}
	list.Flags().Bool("json", false, "emit a dot.ai.models.labels/v1 report")
	adopt := &cobra.Command{
		Use: "adopt", Short: "Copy observed server labels to provider IDs", Args: cobra.NoArgs, RunE: runAIModelLabels,
		Example: "dot ai models labels adopt --dry-run",
	}
	labels.AddCommand(list, newLabelEditCmd(false), newLabelEditCmd(true), adopt)
	return labels
}

func newLabelEditCmd(unset bool) *cobra.Command {
	cmd := &cobra.Command{
		Use: "set <key>", Short: "Set selected fields on a map entry", Args: cobra.ExactArgs(1), RunE: runAIModelLabels,
		Example: `dot ai models labels set vendor/model --location "Shared lab"`,
	}
	if unset {
		cmd.Use, cmd.Short = "unset <key>", "Remove selected fields or the entire entry"
		cmd.Example = "dot ai models labels unset vendor/model --location"
	}
	for _, f := range []struct{ flag, label string }{
		{"location", "location label"}, {"name", "model display name"}, {"provider-name", "provider display name"},
	} {
		if unset {
			cmd.Flags().Bool(f.flag, false, "remove the "+f.label)
		} else {
			cmd.Flags().String(f.flag, "", "set the "+f.label)
		}
	}
	return cmd
}

func runAIModelLabels(cmd *cobra.Command, args []string) error {
	edit := aimodels.LabelEdit{Action: cmd.Name(), Fields: map[string]string{}}
	edit.DryRun, _ = cmd.Flags().GetBool("dry-run")
	if len(args) > 0 {
		edit.Key = args[0]
		for _, flag := range []string{"location", "name", "provider-name"} {
			field := strings.ReplaceAll(flag, "-", "_")
			if edit.Action == "set" && cmd.Flags().Changed(flag) {
				edit.Fields[field], _ = cmd.Flags().GetString(flag)
			} else if edit.Action == "unset" && cmd.Flags().Changed(flag) {
				if selected, _ := cmd.Flags().GetBool(flag); !selected {
					return fmt.Errorf("--%s is disabled. Pass --%s without =false to remove that field", flag, flag)
				}
				edit.Fields[field] = ""
			}
		}
	}
	opts, targets, warnings := aiModelInputs(cmd)
	p := printerFrom(cmd)
	for _, warning := range warnings {
		p.Warn("%s. Check the agent config file and retry", modelCell(warning.Error()))
	}
	report, err := aimodels.Inspect(cmd.Context(), targets, opts)
	if err != nil {
		return err
	}
	result, err := aimodels.ManageLabels(cmd.Context(), opts, report.Agents, edit)
	if err != nil {
		return fmt.Errorf("%s", modelCell(err.Error()))
	}
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
		return labelOutputError(json.NewEncoder(cmd.OutOrStdout()).Encode(result))
	}
	if edit.Action == "list" {
		table := tabwriter.NewWriter(p.Out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(table, "KEY\tLOCATION\tNAME\tPROVIDER NAME\tAGENTS")
		for _, row := range result.Rows {
			agents := strings.Join(row.Agents, ", ")
			if row.Unused {
				agents = "unused"
			}
			fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", modelCell(row.Key), modelCell(row.Location),
				modelCell(row.Name), modelCell(row.ProviderName), modelCell(agents))
		}
		if err := table.Flush(); err != nil {
			return labelOutputError(err)
		}
		p.Line("Unlabelled agents: %d", result.Unlabelled)
	}
	for _, change := range result.Changes {
		if change.Key == "" {
			p.Line("%s: skipped (%s)", modelCell(change.Agent), change.Status)
		} else {
			p.Line("%s: %s %s", modelCell(change.Agent), change.Status, modelCell(change.Key))
		}
	}
	return nil
}

func labelOutputError(err error) error {
	if err != nil {
		return fmt.Errorf("cannot write labels output: %w. Check the output destination and retry", err)
	}
	return nil
}

// Gateway and config fields must not add rows or terminal escape sequences.
func modelCell(value string) string {
	if value == "" {
		return "-"
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			return ' '
		}
		return r
	}, value)
}

func printAIModels(p *Printer, report aimodels.Report, history bool) {
	if len(report.Agents) == 0 {
		p.Line("No configured models found for Qwen, pi, jcode or OpenCode.")
	} else {
		table := tabwriter.NewWriter(p.Out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(table, "AGENT\tCONFIGURED\tRESOLVED\tSERVER\tLOCATION\tSTATUS")
		for _, a := range report.Agents {
			status := a.Status
			if a.HTTPStatus != 0 {
				status += fmt.Sprintf(" (HTTP %d)", a.HTTPStatus)
			}
			if a.LabelMismatch && status != "label-mismatch" {
				status += ", label-mismatch"
			}
			fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\n", modelCell(a.Agent), modelCell(a.ConfiguredModel),
				modelCell(a.ResolvedModel), modelCell(a.Endpoint), modelCell(a.Location), modelCell(status))
		}
		_ = table.Flush()
		started := false
		for _, a := range report.Agents {
			name := modelCell(a.Agent)
			for _, line := range modelDetails(a) {
				if !started {
					p.Blank()
					started = true
				}
				p.Line("%-8s  %s", name, line)
				name = ""
			}
		}
	}
	if len(report.Changes) > 0 {
		p.Section("Changes since the last probe")
		for _, change := range report.Changes {
			p.Line("  %s", modelChangeText(change))
		}
	}
	if history {
		p.Section("Recorded changes")
		if len(report.History) == 0 {
			p.Line("  No changes recorded.")
		}
		for _, change := range report.History {
			p.Line("  %s  %s", change.At.Format(time.RFC3339), modelChangeText(change))
		}
	}
	if report.MissingLocationFile != "" {
		p.Next("Create %s to label server locations.", modelCell(report.MissingLocationFile))
	}
}

func modelAge(seconds int64) string {
	if seconds < 60 {
		return "just now"
	}
	d := time.Duration(seconds) * time.Second
	unit := time.Minute
	switch {
	case d >= 24*time.Hour:
		unit = 24 * time.Hour
	case d >= time.Hour:
		unit = time.Hour
	}
	return humanDuration(d.Round(unit)) + " ago"
}

func modelDetails(a aimodels.Agent) []string {
	var lines []string
	if a.Label != "" {
		label := fmt.Sprintf("label %q", modelCell(a.Label))
		if a.LabelMismatch {
			label += " does not name " + modelCell(a.ResolvedModel)
		}
		lines = append(lines, label)
	}
	if !a.ObservedAt.IsZero() {
		lines = append(lines, fmt.Sprintf("observed %s, %s", a.ObservedAt.Local().Format("2006-01-02 15:04 MST"), modelAge(a.AgeSeconds)))
	}
	if a.ObservedEndpoint != "" && a.ObservedEndpoint != a.Endpoint {
		lines = append(lines, "observed server "+modelCell(a.ObservedEndpoint))
	}
	if a.GatewayModel != "" && a.GatewayModel != a.ResolvedModel {
		lines = append(lines, "gateway model "+modelCell(a.GatewayModel))
	}
	var hint string
	switch a.Status {
	case "key-command":
		hint = "pi reads this key by running a command, which dot runs only with --probe."
	case "auth-missing":
		hint = a.KeyHint
	case "auth-rejected":
		hint = "Check that the configured key can access this endpoint."
	case "model-unknown":
		hint = "Check which model IDs the configured endpoint serves."
	case "unreachable":
		hint = "Check the endpoint and connectivity, then retry with --probe or increase --timeout."
	}
	if hint != "" {
		lines = append(lines, ui.RenderMarker(ui.MarkNext)+" "+modelCell(hint))
	}
	return lines
}

func modelChangeText(change aimodels.Change) string {
	agent := modelCell(change.Agent)
	if change.Field == "provider" {
		return agent + "  gateway provider changed"
	}
	return fmt.Sprintf("%s  %s was %s, now %s", agent, modelCell(change.Field), modelCell(change.Was), modelCell(change.Now))
}

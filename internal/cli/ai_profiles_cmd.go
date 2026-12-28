package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
)

func newAIModelProfilesCmd() *cobra.Command {
	group := &cobra.Command{
		Use:   "profiles",
		Short: "Import, set, convert, list, show and export model profiles",
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			switch cmd.Name() {
			case "import", "set", "convert":
				catchClosedPipe() // before the home is refused
			}
			return resolveAIStoreHome(cmd, args)
		},
		Long: `Model profiles record what was known about a model on a variant:
routes, roles, declared capabilities, judgments, observations and limitations.
They say nothing about current health. All profile commands are
offline and read no agent configuration.`,
	}
	importCmd := &cobra.Command{
		Use:     "import <file>",
		Short:   "Import a dot.ai.profiles/v1 JSON file",
		Example: "dot ai models profiles import profiles.json --dry-run",
		Args:    cobra.ExactArgs(1),
		RunE:    runAIModelProfileImport,
	}
	importCmd.Flags().Bool("json", false, "emit a dot.ai.profiles.import/v1 JSON report")
	importCmd.Flags().Bool("dry-run", false, "report the outcome without writing the catalog")

	list := &cobra.Command{
		Use:     "list",
		Short:   "List catalog profiles in ID order",
		Example: "dot ai models profiles list --json",
		Args:    cobra.NoArgs,
		RunE:    runAIModelProfileList,
	}
	list.Flags().Bool("json", false, "emit a dot.ai.models.profiles/v1 JSON report")

	show := &cobra.Command{
		Use:     "show <profile-id>",
		Short:   "Show one catalog profile",
		Example: "dot ai models profiles show lab-model-a",
		Args:    cobra.ExactArgs(1),
		RunE:    runAIModelProfileShow,
	}
	show.Flags().Bool("json", false, "emit a dot.ai.models.profiles/v1 JSON report")

	export := &cobra.Command{
		Use:     "export [<profile-id>...]",
		Short:   "Export deterministic dot.ai.profiles/v1 JSON",
		Example: "dot ai models profiles export --output profiles.json",
		RunE:    runAIModelProfileExport,
	}
	export.Flags().String("output", "", "write a new owner-only file instead of stdout")
	group.AddCommand(importCmd, newAIProfilesSetCmd(), newAIProfilesConvertCmd(), list, show, export)
	return group
}

func newAIProfilesSetCmd() *cobra.Command {
	var opts aiprofiles.SetOptions
	var judgment, reason string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "set <profile-id> --new-id <new-id>",
		Short: "Store a changed copy that supersedes a current profile",
		Long: `Copy a current profile under a new ID. Replace all routes, update roles
by task or append a judgment dated today in UTC. The original remains
available. For model IDs containing commas use export and import.`,
		Example: "dot ai models profiles set lab-a --new-id lab-a-v2 --role task=coding,role=primary",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("judgment") {
				opts.Judgment = &judgment
			}
			if cmd.Flags().Changed("reason") {
				opts.Reason = &reason
			}
			result, err := aiModelProfileCatalog(cmd).Set(args[0], opts)
			w := cmd.OutOrStdout()
			var writeErr error
			switch {
			case asJSON:
				writeErr = json.NewEncoder(w).Encode(result)
			case err != nil:
				_, writeErr = fmt.Fprintf(w, "refused: %s\n", evalCell(result.Reason))
			case opts.DryRun:
				_, writeErr = fmt.Fprintf(w, "Dry run: would store %s superseding %s. Catalog unchanged.\n", result.ID, result.Supersedes)
			default:
				_, writeErr = fmt.Fprintf(w, "Stored %s superseding %s.\n", result.ID, result.Supersedes)
			}
			if writeErr != nil {
				if err == nil && !opts.DryRun {
					err = fmt.Errorf("stored %s", result.ID)
				}
				return errors.Join(err, errors.New("cannot write the model profile set report. Check the output destination"))
			}
			return err
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.NewID, "new-id", "", "required ID of 1-64 characters from a-z, 0-9, dot, underscore and hyphen, starting with a letter or digit")
	f.StringArrayVar(&opts.Routes, "route", nil, "replace routes with gateway=NAME,model=ID[,fallback=none|local|any][,restricted=true|false] (repeatable)")
	f.StringArrayVar(&opts.Roles, "role", nil, "set task=TASK,role=primary or task=TASK,role=fallback,order=N (repeatable)")
	f.BoolVar(&opts.ClearRoutes, "clear-routes", false, "remove all routes")
	f.BoolVar(&opts.ClearRoles, "clear-roles", false, "remove all roles")
	f.StringVar(&judgment, "judgment", "", "append task=TASK,fit=FIT with --reason")
	f.StringVar(&reason, "reason", "", "reason for the new judgment")
	f.BoolVar(&opts.DryRun, "dry-run", false, "report the outcome without writing the catalog")
	f.BoolVar(&asJSON, "json", false, "emit a dot.ai.profiles.set/v1 JSON report")
	return cmd
}

func newAIProfilesConvertCmd() *cobra.Command {
	var suffix, output string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "convert <file> --id-suffix <suffix>",
		Short: "Convert a judgments CSV into a dot.ai.profiles/v1 file",
		Long: `Turn a CSV table of judgments into a dot.ai.profiles/v1 file that
profiles import takes. The catalog is read but never written, so this is
the dry run of the migration: read the report, then run import --dry-run
and import. With --output, the document is written only to a new file,
and only when no row is unresolved. --dry-run leaves that file unwritten.`,
		Example: "dot ai models profiles convert judgments.csv --id-suffix -converted --output converted.json",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dryRun, _ := cmd.Flags().GetBool("dry-run")
			var result aiprofiles.ConvertReport
			var err error
			if cmd.Flags().Changed("output") && output == "" {
				err = errors.New("converted profiles output path is empty. Name a new file with --output or omit the flag for the report alone")
				result = aiprofiles.RefuseConvert(args[0], err)
			} else {
				result, err = aiModelProfileCatalog(cmd).Convert(args[0], suffix, output, dryRun)
			}
			w := cmd.OutOrStdout()
			var writeErr error
			if asJSON {
				writeErr = json.NewEncoder(w).Encode(result)
			} else {
				writeErr = printAIModelProfileConvert(w, result)
			}
			if writeErr != nil {
				if err == nil && output != "" && !dryRun && result.Outcome == "converted" {
					err = errors.New("wrote the converted profiles")
				}
				return errors.Join(err, errors.New("cannot write the model profile convert report. Check the output destination"))
			}
			if err != nil {
				if result.Outcome == "unresolved" {
					return &ExitCodeError{Code: 1, Err: err}
				}
				return err
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&suffix, "id-suffix", "", "suffix appended to the current profile ID for each converted profile")
	f.StringVar(&output, "output", "", "also write the converted profiles to a new owner-only file")
	f.Bool("dry-run", false, "report the outcome without writing the --output file")
	f.BoolVar(&asJSON, "json", false, "emit a dot.ai.profiles.convert/v1 JSON report")
	return cmd
}

func printAIModelProfileConvert(w io.Writer, result aiprofiles.ConvertReport) error {
	if result.Reason != "" && result.Outcome == "refused" {
		_, err := fmt.Fprintf(w, "refused: %s\n", evalCell(result.Reason))
		return err
	}
	if _, err := fmt.Fprintf(w, "%s: %d row(s), %d converted, %d already-recorded, %d unresolved\n",
		evalCell(result.File), result.Rows, result.Converted, result.AlreadyRecorded, result.Unresolved); err != nil {
		return err
	}
	for _, p := range result.Profiles {
		if _, err := fmt.Fprintf(w, "profile %s supersedes %s, %d judgment(s) added\n", evalCell(p.ID), evalCell(p.Supersedes), p.Judgments); err != nil {
			return err
		}
	}
	if result.Reason != "" {
		if _, err := fmt.Fprintln(w, evalCell(strings.ReplaceAll(result.Reason, "\n", ". "))); err != nil {
			return err
		}
	}
	for _, d := range result.Details {
		line := fmt.Sprintf("row %d: %s %s", d.Row, d.Outcome, evalCell(d.Code))
		if d.Name != "" {
			line += " name " + evalCell(d.Name)
		}
		if d.Profile != "" {
			line += " profile " + evalCell(d.Profile)
		}
		if _, err := fmt.Fprintln(w, line); err != nil {
			return err
		}
	}
	return nil
}

// closedPipe takes the SIGPIPE after catchClosedPipe. Nobody reads it.
var closedPipe = make(chan os.Signal, 1)

// catchClosedPipe is for a command whose error says what became of a report
// that could not be written. Without it a write to a pipe whose reader has gone
// ends the process, also between two changes. Every other command keeps that
// default. Notify and not Ignore: a child process would inherit an ignored
// signal.
func catchClosedPipe() { signal.Notify(closedPipe, syscall.SIGPIPE) }

// resolveAIStoreHome runs before the commands that read or write the AI stores
// under the home. The stores clean the path as text, which for a/link/.. names
// another directory than the one the kernel opens.
func resolveAIStoreHome(cmd *cobra.Command, _ []string) error {
	if checkNoindexHomeFlag(cmd) != nil {
		return usageError(cmd, errors.New("--home is empty. Pass the absolute path of a home, or omit --home and unset DOTFILES_HOME to use your own home"))
	}
	home := homeFromCmd(cmd)
	// The stores refuse a relative home themselves.
	if !filepath.IsAbs(home) || !slices.Contains(strings.Split(filepath.ToSlash(home), "/"), "..") {
		return nil
	}
	resolved, err := noindexHome(cmd)
	if err != nil {
		return err
	}
	// Keep a spelling that already names this directory: a promotion journal
	// holds client paths as they were spelled, and rollback compares them.
	if aieval.SameDir(filepath.Clean(home), resolved) {
		return nil
	}
	if homeOverrideFrom(cmd) == "" {
		// Setting --home here would make the user's own home an explicit one.
		return fmt.Errorf("HOME is %s, which names another directory after its symbolic link is followed. Set HOME to %s and run the command again", escapeTerminalControls(home), escapeTerminalControls(resolved))
	}
	return cmd.Flags().Set("home", resolved)
}

// refuseHomeAs is resolveAIStoreHome for a command whose JSON report has a
// refused outcome: with --json a refused home is written as that report too.
// People save and share reports, so the report does not name the home: the
// paths are in the error text only.
func refuseHomeAs(report func(cmd *cobra.Command, reason string) any) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		err := resolveAIStoreHome(cmd, args)
		if asJSON, _ := cmd.Flags().GetBool("json"); err == nil || !asJSON {
			return err
		}
		reason := "the home cannot be used. Check that --home, DOTFILES_HOME or HOME names an existing directory and that the directories above it can be read. Standard error has the details"
		if checkNoindexHomeFlag(cmd) != nil {
			reason = err.Error() // An empty --home names no path.
		}
		if json.NewEncoder(cmd.OutOrStdout()).Encode(report(cmd, reason)) != nil {
			return errors.Join(err, errors.New("cannot write the refusal report. Check the output destination and retry"))
		}
		return err
	}
}

func aiModelProfileCatalog(cmd *cobra.Command) aiprofiles.Catalog {
	return aiprofiles.NewCatalog(homeFromCmd(cmd))
}

func runAIModelProfileImport(cmd *cobra.Command, args []string) error {
	asJSON, _ := cmd.Flags().GetBool("json")
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	result, err := aiModelProfileCatalog(cmd).Import(args[0], dryRun)
	w := cmd.OutOrStdout()
	var writeErr error
	if asJSON {
		writeErr = json.NewEncoder(w).Encode(result)
	} else {
		writeErr = printAIModelProfileImport(w, result)
	}
	if writeErr != nil {
		if err == nil && !dryRun {
			err = errors.New("the import is done")
		}
		if errors.Is(err, aiprofiles.ErrRefused) {
			// It points to the report for the cause, and that report is lost.
			err = errors.New(evalCell(result.Reason))
		}
		return errors.Join(err, errors.New("cannot write the model profile import report. Check the output destination"))
	}
	return err
}

func printAIModelProfileImport(w io.Writer, result aiprofiles.ImportResult) error {
	if result.Outcome == "applied" && len(result.Profiles) == 0 {
		_, err := fmt.Fprintln(w, "No profiles in the file. Model profile catalog unchanged.")
		return err
	}
	if result.DryRun {
		if _, err := fmt.Fprintln(w, "Dry run: model profile catalog was not written."); err != nil {
			return err
		}
	}
	if result.Outcome == "refused" && result.Reason != "" {
		if _, err := fmt.Fprintf(w, "refused: %s\n", evalCell(result.Reason)); err != nil {
			return err
		}
	}
	for _, p := range result.Profiles {
		line := fmt.Sprintf("%s: %s", evalCell(p.ID), p.Outcome)
		if p.Reason != "" {
			line += " (" + evalCell(p.Reason) + ")"
		}
		if _, err := fmt.Fprintln(w, line); err != nil {
			return err
		}
	}
	return nil
}

func runAIModelProfileList(cmd *cobra.Command, _ []string) error {
	asJSON, _ := cmd.Flags().GetBool("json")
	reported, err := aiModelProfileCatalog(cmd).ReportFor(nil)
	if err != nil {
		return err
	}
	if asJSON {
		return writeAIModelProfileJSON(cmd, reported)
	}
	return printAIModelProfileList(cmd.OutOrStdout(), reported)
}

func runAIModelProfileShow(cmd *cobra.Command, args []string) error {
	asJSON, _ := cmd.Flags().GetBool("json")
	reported, err := aiModelProfileCatalog(cmd).ReportFor([]string{args[0]})
	if err != nil {
		return err
	}
	if asJSON {
		return writeAIModelProfileJSON(cmd, reported)
	}
	return printAIModelProfileShow(cmd.OutOrStdout(), reported)
}

func writeAIModelProfileJSON(cmd *cobra.Command, reported []aiprofiles.ReportedProfile) error {
	report, err := aiModelProfileReport(cmd, reported)
	if err != nil {
		return err
	}
	if err := json.NewEncoder(cmd.OutOrStdout()).Encode(report); err != nil {
		return errors.New("cannot write the model profile report. Check the output destination")
	}
	return nil
}

func aiModelProfileReport(cmd *cobra.Command, reported []aiprofiles.ReportedProfile) (any, error) {
	return struct {
		Schema   string                     `json:"schema"`
		Profiles []aiprofiles.ProfileReport `json:"profiles"`
	}{Schema: "dot.ai.models.profiles/v1", Profiles: profilesWithEvidence(cmd, reported)}, nil
}

func profilesWithEvidence(cmd *cobra.Command, reported []aiprofiles.ReportedProfile) []aiprofiles.ProfileReport {
	needsEvidence := false
	for _, p := range reported {
		if hasRunEvidence(p.Profile) {
			needsEvidence = true
			break
		}
	}
	var checksums map[string]string
	readable := true
	if needsEvidence {
		var err error
		checksums, err = aieval.NewStore(homeFromCmd(cmd)).AcceptedChecksums()
		if err != nil {
			readable = false
		}
	}
	return aiprofiles.ReportWithEvidenceFrom(reported, checksums, readable)
}

func hasRunEvidence(p aiprofiles.Profile) bool {
	for _, j := range p.Judgments {
		for _, e := range j.Evidence {
			if e.Run != "" {
				return true
			}
		}
	}
	for _, o := range p.Observations {
		for _, e := range o.Evidence {
			if e.Run != "" {
				return true
			}
		}
	}
	for _, l := range p.Limitations {
		for _, e := range l.Evidence {
			if e.Run != "" {
				return true
			}
		}
	}
	return false
}

func runAIModelProfileExport(cmd *cobra.Command, args []string) error {
	return runExport(cmd, "model profile", func() ([]byte, error) { return aiModelProfileCatalog(cmd).Export(args) })
}

// checkAIOutput refuses an --output path in the AI state directory.
func checkAIOutput(cmd *cobra.Command, noun, output string) error {
	if output == "" {
		return nil
	}
	return aieval.NewStore(homeFromCmd(cmd)).CheckOutput(output, noun+" output")
}

// runExport writes what export returns to stdout, or to the new file that
// --output names.
func runExport(cmd *cobra.Command, noun string, export func() ([]byte, error)) error {
	output, _ := cmd.Flags().GetString("output")
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	if cmd.Flags().Changed("output") && output == "" {
		return errors.New(noun + " output path is empty. Name a new file with --output or omit the flag for stdout")
	}
	if err := checkAIOutput(cmd, noun, output); err != nil {
		return err
	}
	data, err := export()
	if err != nil {
		return err
	}
	artifact := noun + " export"
	if output == "" {
		if _, err := cmd.OutOrStdout().Write(data); err != nil {
			return errors.New("cannot write the " + artifact + ". Check the output destination")
		}
		return nil
	}
	if dryRun {
		if err := aieval.CheckExportPath(output, artifact); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Would write %ss to %s\n", noun, evalCell(output)); err != nil {
			return errors.New("cannot print the preview of the " + artifact + ". Check where stderr goes and retry")
		}
		return nil
	}
	return aieval.WriteExportAs(output, data, artifact)
}

func profileListText(values []string) string {
	if len(values) == 0 {
		return "missing"
	}
	cells := make([]string, len(values))
	for i, value := range values {
		cells[i] = evalCell(value)
	}
	return strings.Join(cells, ", ")
}

func profileRoutingText(p aiprofiles.Profile) string {
	var b strings.Builder
	for _, r := range p.Routes {
		fmt.Fprintf(&b, "  route: gateway %s, model %s, fallback %s, restricted %t\n", evalCell(r.Gateway), evalCell(r.Model), evalCell(r.Fallback), r.Restricted)
	}
	for _, r := range p.Roles {
		fmt.Fprintf(&b, "  role: %s %s", evalCell(r.Task), evalCell(r.Role))
		if r.Order != nil {
			fmt.Fprintf(&b, ", order %d", *r.Order)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func printAIModelProfileList(w io.Writer, reported []aiprofiles.ReportedProfile) error {
	if len(reported) == 0 {
		_, err := fmt.Fprintln(w, "No model profiles in the catalog.")
		return err
	}
	for _, p := range reported {
		status := "current"
		if !p.Current {
			status = "superseded"
		}
		if _, err := fmt.Fprintf(w, "%s\tmodel %s\taliases %s\t%s\t%d judgments, %d observations\n%s",
			evalCell(p.ID), evalCell(p.Model), profileListText(p.Aliases), status, len(p.Judgments), len(p.Observations), profileRoutingText(p.Profile)); err != nil {
			return err
		}
	}
	return nil
}

func printAIModelProfileShow(dst io.Writer, reported []aiprofiles.ReportedProfile) error {
	// Flush returns the first write error, including failures mid-report.
	w := bufio.NewWriter(dst)
	p := reported[0]
	status := "current"
	if !p.Current {
		status = "superseded by " + evalCell(p.SupersededBy)
	}
	fmt.Fprintf(w, "profile %s\n", evalCell(p.ID))
	fmt.Fprintf(w, "  model: %s\n", evalCell(p.Model))
	fmt.Fprintf(w, "  status: %s\n", status)
	fmt.Fprintf(w, "  aliases: %s\n", profileListText(p.Aliases))
	fmt.Fprintf(w, "  supersedes: %s\n", evalCell(p.Supersedes))
	if len(p.SupersedesUnresolved) > 0 {
		fmt.Fprintf(w, "  supersedes unresolved: %s\n", profileListText(p.SupersedesUnresolved))
	}
	variantLine := func() string {
		if p.Variant == nil {
			return "  variant: missing\n"
		}
		return fmt.Sprintf("  variant: revision %s, runtime %s, quantization %s, cache %s, tensor_parallel %s, devices %s, placement %s, context_tokens %s, draft %s, reasoning %s\n",
			evalCell(p.Variant.Revision), evalCell(p.Variant.RuntimeDigest), evalCell(p.Variant.Quantization),
			evalCell(p.Variant.CacheDtype), intPtrText(p.Variant.TensorParallel), profileListText(p.Variant.Devices),
			evalCell(p.Variant.Placement), intPtrText(p.Variant.ContextTokens), evalCell(p.Variant.DraftModel), evalCell(p.Variant.Reasoning))
	}
	declaredLine := func() string {
		if p.Declared == nil {
			return "  declared: missing\n"
		}
		return fmt.Sprintf("  declared: locality %s, input %s, output %s, tools %s, streaming %s, reasoning_controls %s, max_output_tokens %s\n",
			evalCell(p.Declared.Locality), profileListText(p.Declared.InputModalities),
			profileListText(p.Declared.OutputModalities), boolPtrText(p.Declared.Tools),
			boolPtrText(p.Declared.Streaming), profileListText(p.Declared.ReasoningControls),
			intPtrText(p.Declared.MaxOutputTokens))
	}
	fmt.Fprint(w, variantLine())
	fmt.Fprint(w, declaredLine(), profileRoutingText(p.Profile))
	if len(p.Judgments) == 0 {
		fmt.Fprintln(w, "judgments: missing")
	} else {
		fmt.Fprintln(w, "judgments:")
		for _, j := range p.Judgments {
			fmt.Fprintf(w, "  %s: %s (%s) %s\n", evalCell(j.Task), evalCell(j.Fit), evalCell(j.Date), evalCell(j.Reason))
			for _, e := range j.Evidence {
				fmt.Fprintf(w, "    evidence: %s\n", evidenceText(e))
			}
		}
	}
	if len(p.Observations) == 0 {
		fmt.Fprintln(w, "observations: missing")
	} else {
		fmt.Fprintln(w, "observations:")
		for _, o := range p.Observations {
			fmt.Fprintf(w, "  %s: %s state %s observed_at %s concurrency %s scope %s\n", evalCell(o.Metric), observationValue(o), evalCell(o.State), evalCell(o.ObservedAt), intPtrText(o.Concurrency), evalCell(o.Scope))
			for _, e := range o.Evidence {
				fmt.Fprintf(w, "    evidence: %s\n", evidenceText(e))
			}
		}
	}
	if len(p.Limitations) == 0 {
		fmt.Fprintln(w, "limitations: missing")
	} else {
		fmt.Fprintln(w, "limitations:")
		for _, l := range p.Limitations {
			fmt.Fprintf(w, "  %s (%s)\n", evalCell(l.Text), evalCell(l.Date))
			for _, e := range l.Evidence {
				fmt.Fprintf(w, "    evidence: %s\n", evidenceText(e))
			}
		}
	}
	if p.Provenance != nil {
		fmt.Fprintf(w, "  provenance: %s %s imported %s\n",
			evalCell(p.Provenance.SourceName), evalCell(p.Provenance.SourceSHA256), evalCell(p.Provenance.ImportedAt))
	}
	if err := w.Flush(); err != nil {
		return errors.New("cannot write the model profile report. Check the output destination")
	}
	return nil
}

func boolPtrText(v *bool) string {
	if v == nil {
		return "missing"
	}
	if *v {
		return "true"
	}
	return "false"
}

func observationValue(o aiprofiles.Observation) string {
	if o.Metric == "cases" {
		return fmt.Sprintf("%s of %s passed", intPtrText(o.Passed), intPtrText(o.Cases))
	}
	if o.Value == nil {
		return "missing"
	}
	value := fmt.Sprint(o.Value)
	if o.Cases != nil {
		value += " cases " + intPtrText(o.Cases)
	}
	if o.Passed != nil {
		value += " passed " + intPtrText(o.Passed)
	}
	return value
}

func evidenceText(e aiprofiles.Evidence) string {
	if e.Run != "" {
		return "run " + evalCell(e.Run) + " " + evalCell(e.Checksum)
	}
	return "reference " + evalCell(e.Reference)
}

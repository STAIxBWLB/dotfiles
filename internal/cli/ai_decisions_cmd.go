package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/aidecisions"
)

func addDecisionCommands(group *cobra.Command) {
	selectCmd := &cobra.Command{
		Use: "select <file>", Short: "Record an offline model selection for a whole scope",
		Long: `Record one dot.ai.decision/v1 file without changing any service.
You decide whether each run tested the chosen profile and whether its
results justify the choice. Keep private details out of reasons because
decisions show prints them.`,
		Example: "dot ai eval select decision.json --dry-run",
		Args:    cobra.ExactArgs(1), RunE: runSelectDecision,
	}
	selectCmd.Flags().Bool("historical", false, "record for lookup only, without filling references or making the decision current")
	selectCmd.Flags().Bool("dry-run", false, "check the decision without writing it")
	selectCmd.Flags().Bool("json", false, "emit a dot.ai.decision.select/v1 report")
	decisions := &cobra.Command{Use: "decisions", Short: "Inspect and move offline model selections"}
	list := &cobra.Command{Use: "list", Short: "List decisions by scope and ID without reasons", Example: "dot ai eval decisions list", Args: cobra.NoArgs, RunE: runDecisions}
	show := &cobra.Command{Use: "show <decision-id>", Short: "Show one decision with reasons and references", Example: "dot ai eval decisions show coding-v1", Args: cobra.ExactArgs(1), RunE: runDecisions}
	for _, cmd := range []*cobra.Command{list, show} {
		cmd.Flags().Bool("json", false, "emit a dot.ai.decisions/v1 report")
	}
	export := &cobra.Command{
		Use: "export", Short: "Export every decision as dot.ai.decisions.export/v1 JSON",
		Long: `Export every recorded decision, historical ones included, for another home.
The file contains all reasons as written. It is always the whole store, because
an import checks each decision against the ones it supersedes.`,
		Example: "dot ai eval decisions export --output decisions.json",
		Args:    cobra.NoArgs, RunE: runExportDecisions,
	}
	export.Flags().String("output", "", "write a new owner-only file instead of stdout")
	importCmd := &cobra.Command{
		Use: "import <file>", Short: "Add the decisions of an export file",
		Long: `Add the decisions of a dot.ai.decisions.export/v1 file, all of them or none.
Times and checksums stay as recorded, and a decision that is already here is
left alone. Import the evaluation runs and model profiles first: a decision
whose run or profile is missing here is still added, and the report names what
is missing.`,
		Example: "dot ai eval decisions import decisions.json --dry-run",
		Args:    cobra.ExactArgs(1), RunE: runImportDecisions,
		// Cobra runs only the nearest persistent hook, so this one replaces the
		// hook of the eval group.
		PersistentPreRunE: refuseHomeAs(func(cmd *cobra.Command, reason string) any {
			dry, _ := cmd.Flags().GetBool("dry-run")
			return aidecisions.ImportReport{Schema: "dot.ai.decisions.import/v1", DryRun: dry, Outcome: "refused", Reason: reason, Decisions: []aidecisions.ImportDecision{}}
		}),
	}
	importCmd.Flags().Bool("dry-run", false, "check the file without writing anything")
	importCmd.Flags().Bool("json", false, "emit a dot.ai.decisions.import/v1 report")
	decisions.AddCommand(list, show, export, importCmd)
	group.AddCommand(selectCmd, decisions)
}

var errDecisionOutput = errors.New("cannot write the decision report. Check the output destination and retry")

func runSelectDecision(cmd *cobra.Command, args []string) error {
	dry, _ := cmd.Flags().GetBool("dry-run")
	historical, _ := cmd.Flags().GetBool("historical")
	asJSON, _ := cmd.Flags().GetBool("json")
	r, err := (aidecisions.Store{Home: homeFromCmd(cmd)}).Select(args[0], historical, dry)
	w := cmd.OutOrStdout()
	if asJSON {
		if json.NewEncoder(w).Encode(r) != nil {
			return errDecisionOutput
		}
	} else {
		var b strings.Builder
		if dry {
			b.WriteString("Dry run. No decision was written.\n")
		}
		fmt.Fprintf(&b, "Decision %s (scope %s, historical %t): %s\n", evalCell(r.ID), evalCell(r.Scope), historical, r.Outcome)
		if r.Reason != "" {
			fmt.Fprintln(&b, evalCell(r.Reason))
		}
		if r.Checksum != "" {
			fmt.Fprintln(&b, "Checksum:", r.Checksum)
		}
		printReferences(&b, r.References)
		if _, writeErr := io.WriteString(w, b.String()); writeErr != nil {
			return errDecisionOutput
		}
	}
	return err
}

func runExportDecisions(cmd *cobra.Command, _ []string) error {
	return runExport(cmd, "decision", aidecisions.Store{Home: homeFromCmd(cmd)}.Export)
}

func runImportDecisions(cmd *cobra.Command, args []string) error {
	dry, _ := cmd.Flags().GetBool("dry-run")
	asJSON, _ := cmd.Flags().GetBool("json")
	r, err := (aidecisions.Store{Home: homeFromCmd(cmd)}).Import(args[0], dry)
	w := cmd.OutOrStdout()
	if asJSON {
		if json.NewEncoder(w).Encode(r) != nil {
			return errDecisionOutput
		}
		return err
	}
	var b strings.Builder
	if dry {
		b.WriteString("Dry run. No decision was written.\n")
	}
	if r.Reason != "" {
		fmt.Fprintln(&b, "refused:", evalCell(r.Reason))
	} else if len(r.Decisions) == 0 {
		b.WriteString("No decisions in the file. Nothing was changed.\n")
	}
	for _, d := range r.Decisions {
		fmt.Fprintf(&b, "%s (scope %s): %s\n", evalCell(d.ID), evalCell(d.Scope), d.Outcome)
		printReferences(&b, d.References)
	}
	if _, writeErr := io.WriteString(w, b.String()); writeErr != nil {
		return errDecisionOutput
	}
	return err
}

func printReferences(w io.Writer, refs []aidecisions.Reference) {
	for _, r := range refs {
		fmt.Fprintf(w, "  %s %s: %s\n", r.Type, evalCell(r.ID), r.Status)
	}
}

func runDecisions(cmd *cobra.Command, args []string) error {
	s := aidecisions.Store{Home: homeFromCmd(cmd)}
	var r aidecisions.Report
	var err error
	if len(args) == 0 {
		r, err = s.List()
	} else {
		r, err = s.Show(args[0])
	}
	if err != nil {
		return err
	}
	w := cmd.OutOrStdout()
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
		if err := json.NewEncoder(w).Encode(r); err != nil {
			return errDecisionOutput
		}
		return nil
	}
	var b strings.Builder
	b.WriteString("Nothing was checked against a running service.\n")
	for _, e := range r.Decisions {
		fmt.Fprintf(&b, "%s / %s (current %t, historical %t)\n  Decided %s, recorded %s\n  Checksum: %s\n  Supersedes: %s, superseded by: %s\n", e.Scope, e.ID, e.Current, e.Historical, e.DecidedAt, e.RecordedAt, e.Checksum, evalCell(e.Supersedes), evalCell(e.SupersededBy))
		for _, c := range e.Choices {
			fmt.Fprintf(&b, "  %s primary: %s, fallbacks: %s\n", c.Task, c.Primary, evalCell(strings.Join(c.Fallbacks, ", ")))
		}
		if e.Decision != nil {
			printDecision(&b, *e.Decision)
		}
		printReferences(&b, e.References)
	}
	if _, err := io.WriteString(w, b.String()); err != nil {
		return errDecisionOutput
	}
	return nil
}

func printDecision(w io.Writer, d aidecisions.Decision) {
	fmt.Fprintln(w, "  Reason:", evalCell(d.Reason))
	for _, c := range d.Choices {
		fmt.Fprintln(w, "  Task:", c.Task)
		printSelection(w, "primary", c.Primary)
		for _, v := range c.Fallbacks {
			printSelection(w, "fallback", v)
		}
		for _, r := range c.Rejected {
			fmt.Fprintf(w, "    rejected %s: %s\n", r.Profile, evalCell(r.Reason))
		}
		for _, e := range c.Exceptions {
			fmt.Fprintf(w, "    exception %s %s: %s\n", e.Profile, e.Code, evalCell(e.Reason))
		}
	}
}

func printSelection(w io.Writer, role string, v aidecisions.Selection) {
	fmt.Fprintf(w, "    %s %s: %s (%s)\n", role, v.Profile, evalCell(v.Model), evalCell(v.ProfileChecksum))
	if v.Variant != nil {
		data, _ := json.Marshal(v.Variant)
		fmt.Fprintln(w, "      variant:", evalCell(string(data)))
	}
	for _, r := range v.Routes {
		fmt.Fprintf(w, "      route: %s / %s\n", evalCell(r.Gateway), evalCell(r.Model))
	}
	for _, e := range v.Evidence {
		fmt.Fprintf(w, "      evidence: %s %s\n", e.Run, evalCell(e.Checksum))
	}
}

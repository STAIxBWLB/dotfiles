package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
)

func newAIEvalCmd() *cobra.Command {
	group := &cobra.Command{Use: "eval", Short: "Manage local AI evaluation records"}
	importCmd := &cobra.Command{
		Use: "import <file>...", Short: "Import dot.ai.eval/v1 JSON or CSV records",
		Example: "dot ai eval import history.json --dry-run",
		Args:    cobra.MinimumNArgs(1), RunE: runAIEvalImport,
	}
	importCmd.Flags().Bool("json", false, "emit a dot.ai.eval.import/v1 JSON report")

	show := &cobra.Command{
		Use: "show [<run-id>]", Short: "List evaluation runs or show a run's public observations",
		Example: "dot ai eval show lab-warm",
		Args:    cobra.MaximumNArgs(1), RunE: runAIEvalShow,
	}
	show.Flags().Bool("json", false, "emit a dot.ai.eval.show/v1 JSON report")
	show.Flags().Bool("quarantined", false, "select quarantined records instead of accepted records")

	export := &cobra.Command{
		Use: "export [<run-id>...]", Short: "Export deterministic dot.ai.eval/v1 JSON",
		Example: "dot ai eval export --output history.json",
		RunE:    runAIEvalExport,
	}
	export.Flags().Bool("quarantined", false, "select quarantined records instead of accepted records")
	export.Flags().Bool("include-private", false, "include private prompts, outputs and patches")
	export.Flags().String("output", "", "write a new owner-only file instead of stdout")
	group.AddCommand(importCmd, show, export)
	return group
}

func runAIEvalImport(cmd *cobra.Command, args []string) error {
	asJSON, _ := cmd.Flags().GetBool("json")
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	summary, importErr := aieval.NewStore(homeFromCmd(cmd)).Import(args, dryRun)
	w := cmd.OutOrStdout()
	var err error
	if asJSON {
		err = json.NewEncoder(w).Encode(summary)
	} else {
		err = printEvalImport(w, summary)
	}
	if err != nil {
		return errors.New("cannot write the evaluation import summary. Check the output destination")
	}
	return importErr
}

func printEvalImport(w io.Writer, summary aieval.ImportSummary) error {
	if summary.DryRun {
		if _, err := fmt.Fprintln(w, "Dry run: evaluation files were not written."); err != nil {
			return err
		}
	}
	for _, file := range summary.Files {
		if err := printEvalOutcome(w, evalCell(file.File), file.Outcome, file.Reason); err != nil {
			return err
		}
		for _, run := range file.Runs {
			if err := printEvalOutcome(w, "  "+run.ID, run.Outcome, run.Reason); err != nil {
				return err
			}
		}
	}
	return nil
}

func printEvalOutcome(w io.Writer, label, outcome, reason string) error {
	if reason != "" {
		outcome += " (" + evalCell(reason) + ")"
	}
	_, err := fmt.Fprintf(w, "%s: %s\n", label, outcome)
	return err
}

func evalCell(value string) string {
	if value == "" {
		return "missing"
	}
	if display := modelCell(value); display != value {
		return display + " [shown altered]"
	}
	return value
}

type evalRunReport struct {
	aieval.StoredRun
	Incomplete      bool           `json:"incomplete"`
	AggregateTotals []aieval.Total `json:"aggregate_totals,omitempty"`
}

func runAIEvalShow(cmd *cobra.Command, args []string) error {
	quarantined, _ := cmd.Flags().GetBool("quarantined")
	asJSON, _ := cmd.Flags().GetBool("json")
	var id string
	if len(args) > 0 {
		id = args[0]
		if id == "" {
			return errors.New("evaluation run ID is empty. Omit it to list runs or use an ID from dot ai eval show")
		}
	}
	runs, err := aieval.NewStore(homeFromCmd(cmd)).Show(id, quarantined)
	if err != nil {
		return err
	}
	report := struct {
		Schema string          `json:"schema"`
		Runs   []evalRunReport `json:"runs"`
	}{Schema: "dot.ai.eval.show/v1", Runs: make([]evalRunReport, 0, len(runs))}
	for _, run := range runs {
		row := evalRunReport{StoredRun: run, Incomplete: run.Incomplete()}
		for _, total := range run.Totals {
			if run.Aggregate(total) {
				row.AggregateTotals = append(row.AggregateTotals, total)
			}
		}
		report.Runs = append(report.Runs, row)
	}
	w := cmd.OutOrStdout()
	switch {
	case asJSON:
		err = json.NewEncoder(w).Encode(report)
	case id != "":
		encoder := json.NewEncoder(w)
		encoder.SetIndent("", "  ")
		err = encoder.Encode(report.Runs[0])
	default:
		err = printEvalRuns(w, report.Runs)
	}
	if err != nil {
		return errors.New("cannot write the evaluation report. Check the output destination")
	}
	return nil
}

func printEvalRuns(w io.Writer, runs []evalRunReport) error {
	if len(runs) == 0 {
		_, err := fmt.Fprintln(w, "No evaluation runs in the selected set.")
		return err
	}
	for _, run := range runs {
		model := ""
		if run.Config != nil {
			model = run.Config.RequestedModel
		}
		status := fmt.Sprintf("%d cases, %d aggregate totals", len(run.Cases), len(run.AggregateTotals))
		if run.Incomplete {
			status += ", incomplete"
		}
		if _, err := fmt.Fprintf(w, "%s\tmodel %s\tcache %s\t%s\n", run.ID, evalCell(model), evalCell(run.CacheState), status); err != nil {
			return err
		}
		for _, reason := range run.Reasons {
			if _, err := fmt.Fprintf(w, "  quarantine: %s\n", evalCell(reason)); err != nil {
				return err
			}
		}
	}
	return nil
}

func runAIEvalExport(cmd *cobra.Command, args []string) error {
	quarantined, _ := cmd.Flags().GetBool("quarantined")
	includePrivate, _ := cmd.Flags().GetBool("include-private")
	output, _ := cmd.Flags().GetString("output")
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	if cmd.Flags().Changed("output") && output == "" {
		return errors.New("evaluation output path is empty. Name a new file with --output or omit the flag for stdout")
	}
	data, omitted, err := aieval.NewStore(homeFromCmd(cmd)).Export(args, quarantined, includePrivate)
	if err != nil {
		return err
	}
	if output == "" {
		if _, err := cmd.OutOrStdout().Write(data); err != nil {
			return errors.New("cannot write the evaluation export. Check the output destination")
		}
	} else if !dryRun {
		if err := aieval.WriteExport(output, data); err != nil {
			return err
		}
	}
	if !includePrivate {
		if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Private content omitted from %d cases.\n", omitted); err != nil {
			return errors.New("cannot write the evaluation export notice. Check stderr")
		}
	}
	return nil
}

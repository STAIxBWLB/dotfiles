package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
)

func newAIEvalCmd() *cobra.Command {
	group := &cobra.Command{Use: "eval", Short: "Manage local AI evaluation records", PersistentPreRunE: resolveAIStoreHome}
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
	compare := &cobra.Command{
		Use: "compare <baseline-id> <candidate-id>", Short: "Compare two accepted evaluation runs",
		Example: "dot ai eval compare lab-cold lab-warm",
		Args:    cobra.ExactArgs(2), RunE: runAIEvalCompare,
	}
	compare.Flags().Bool("json", false, "emit a dot.ai.eval.compare/v1 JSON report")
	group.AddCommand(importCmd, show, export, compare)
	addAIEvalTrialCmds(group)
	addDecisionCommands(group)
	addAdoptionCommands(group)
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
	if output != "" {
		if err := checkAIOutput(cmd, "evaluation", output); err != nil {
			return err
		}
	}
	data, omitted, err := aieval.NewStore(homeFromCmd(cmd)).Export(args, quarantined, includePrivate)
	if err != nil {
		return err
	}
	if output == "" {
		if _, err := cmd.OutOrStdout().Write(data); err != nil {
			return errors.New("cannot write the evaluation export. Check the output destination")
		}
	} else if dryRun {
		if err := aieval.CheckExportPath(output, "evaluation output"); err != nil {
			return err
		}
	} else if err := aieval.WriteExport(output, data); err != nil {
		return err
	}
	if !includePrivate {
		if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Private content omitted from %d cases.\n", omitted); err != nil {
			return errors.New("cannot write the evaluation export notice. Check stderr")
		}
	}
	return nil
}

func runAIEvalCompare(cmd *cobra.Command, args []string) error {
	asJSON, _ := cmd.Flags().GetBool("json")
	report, err := aieval.NewStore(homeFromCmd(cmd)).Compare(args[0], args[1])
	if err != nil {
		return err
	}
	w := cmd.OutOrStdout()
	if asJSON {
		if err := json.NewEncoder(w).Encode(report); err != nil {
			return errors.New("cannot write the evaluation comparison. Check the output destination")
		}
		return nil
	}
	if err := printEvalCompare(w, report); err != nil {
		return errors.New("cannot write the evaluation comparison. Check the output destination")
	}
	return nil
}

func printEvalCompare(w io.Writer, report aieval.CompareReport) error {
	fmt.Fprintf(w, "compare %s vs %s\n", evalCell(report.Baseline.ID), evalCell(report.Candidate.ID))
	if _, err := fmt.Fprintf(w, "baseline: checksum %s, rerun_of %s, started_at %s, cache %s, incomplete %t\n",
		evalCell(report.Baseline.Checksum), evalCell(report.Baseline.RerunOf), evalCell(report.Baseline.StartedAt),
		evalCell(report.Baseline.CacheState), report.Baseline.Incomplete); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "candidate: checksum %s, rerun_of %s, started_at %s, cache %s, incomplete %t\n",
		evalCell(report.Candidate.Checksum), evalCell(report.Candidate.RerunOf), evalCell(report.Candidate.StartedAt),
		evalCell(report.Candidate.CacheState), report.Candidate.Incomplete); err != nil {
		return err
	}
	if len(report.Warnings) > 0 {
		if _, err := fmt.Fprintln(w, "warnings:"); err != nil {
			return err
		}
		for _, warning := range report.Warnings {
			if _, err := fmt.Fprintf(w, "  %s [%s]: %s\n", warning.Code, evalCell(warning.Run), evalCell(warning.Detail)); err != nil {
				return err
			}
		}
	}
	if len(report.Configuration) > 0 {
		if _, err := fmt.Fprintln(w, "configuration:"); err != nil {
			return err
		}
		for _, diff := range report.Configuration {
			line := fmt.Sprintf("  %s: %s", diff.Field, diff.State)
			if len(diff.Baseline) > 0 {
				line += " baseline " + evalValueText(diff.Baseline)
			}
			if len(diff.Candidate) > 0 {
				line += " candidate " + evalValueText(diff.Candidate)
			}
			if _, err := fmt.Fprintln(w, line); err != nil {
				return err
			}
		}
	}
	for _, kind := range report.Kinds {
		if _, err := fmt.Fprintf(w, "%s: baseline %d cases (%d pass, %d fail, %d error, %d skipped, %d missing), candidate %d cases (%d pass, %d fail, %d error, %d skipped, %d missing)\n",
			kind.Kind, kind.Baseline.Cases, kind.Baseline.Pass, kind.Baseline.Fail, kind.Baseline.Error, kind.Baseline.Skipped, kind.Baseline.Missing,
			kind.Candidate.Cases, kind.Candidate.Pass, kind.Candidate.Fail, kind.Candidate.Error, kind.Candidate.Skipped, kind.Candidate.Missing); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "  pairs %d, both pass %d, only baseline pass %v, only candidate pass %v, neither pass %d\n",
			kind.Pairs, kind.BothPass, kind.OnlyBaselinePass, kind.OnlyCandidatePass, kind.NeitherPass); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "  requests baseline %s (%d rows missing), candidate %s (%d rows missing)\n",
			intPtrText(kind.Baseline.Requests), kind.Baseline.RequestsMissing,
			intPtrText(kind.Candidate.Requests), kind.Candidate.RequestsMissing); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "  failed_requests baseline %s (%d rows missing), candidate %s (%d rows missing)\n",
			intPtrText(kind.Baseline.FailedRequests), kind.Baseline.FailedMissing,
			intPtrText(kind.Candidate.FailedRequests), kind.Candidate.FailedMissing); err != nil {
			return err
		}
		for _, u := range kind.Unpaired {
			if _, err := fmt.Fprintf(w, "  unpaired %s (%s): %s\n", evalCell(u.ID), evalCell(u.Run), u.Reason); err != nil {
				return err
			}
		}
		for _, group := range []struct {
			run    string
			totals []aieval.Total
		}{{"baseline", kind.BaselineAggregate}, {"candidate", kind.CandidateAggregate}} {
			for _, total := range group.totals {
				if _, err := fmt.Fprintf(w, "  aggregate history %s %s category %s cases %s passed %s median_wall_seconds %s\n",
					group.run, total.Kind, evalCell(total.Category), intPtrText(total.Cases),
					intPtrText(total.Passed), decimalPtrText(total.MedianWallSeconds)); err != nil {
					return err
				}
			}
		}
		for _, metric := range kind.Metrics {
			if _, err := fmt.Fprintf(w, "  %s: used %d, left out %d, median baseline %s, candidate %s\n",
				metric.Name, metric.Used, metric.LeftOut, evalCell(decimalText(metric.Baseline)), evalCell(decimalText(metric.Candidate))); err != nil {
				return err
			}
		}
		if len(kind.MetricsWithoutEvidence) > 0 {
			if _, err := fmt.Fprintf(w, "  metrics without evidence: %s\n", strings.Join(kind.MetricsWithoutEvidence, ", ")); err != nil {
				return err
			}
		}
	}
	return nil
}

func evalValueText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return evalCell(text)
	}
	var values []string
	if json.Unmarshal(raw, &values) == nil {
		for i, value := range values {
			values[i] = evalCell(value)
		}
		return "[" + strings.Join(values, ", ") + "]"
	}
	return strings.TrimSpace(string(raw))
}

func intPtrText(value *int64) string {
	if value == nil {
		return "missing"
	}
	return strconv.FormatInt(*value, 10)
}

func decimalPtrText(value *aieval.Decimal) string {
	if value == nil {
		return "missing"
	}
	return value.String()
}

func decimalText(value *aieval.Decimal) string {
	if value == nil {
		return ""
	}
	return value.String()
}

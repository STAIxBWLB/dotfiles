package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/aideploy"
	"github.com/STAIxBWLB/dotfiles/internal/aigateway"
)

func newAIPromotionsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "promotions [<id>]",
		Short:   "List confirmed promotions from the journal",
		Long:    "List the journal of confirmed promotions, newest first.\nIt works offline and writes nothing.",
		Example: "dot ai gateway promotions --json",
		Args:    cobra.MaximumNArgs(1),
		RunE:    runAIPromotions,
	}
	cmd.Flags().Bool("json", false, "emit a dot.ai.gateway.promotions/v1 report")
	return cmd
}

func runAIPromotions(cmd *cobra.Command, args []string) error {
	opts, getenv := aiModelOptions(cmd)
	settings, err := gatewaySettingsForCmd(cmd)
	if err != nil {
		return errors.New("cannot read gateway settings. Check --config and file permissions")
	}
	store := aideploy.Store{Home: opts.Home, Getenv: getenv, Gateways: settings,
		Manager: aigateway.New(opts.Home, runtime.GOOS, opts.ExplicitHome)}
	id := ""
	if len(args) > 0 {
		id = args[0]
	}
	rows, err := store.Promotions(id)
	if err != nil {
		return errors.New("cannot read the promotion journal. Check space and restore a valid owner-only promotions.json (0600)")
	}
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
		doc := struct {
			Schema     string               `json:"schema"`
			Promotions []aideploy.Promotion `json:"promotions"`
		}{Schema: "dot.ai.gateway.promotions/v1", Promotions: rows}
		if json.NewEncoder(cmd.OutOrStdout()).Encode(doc) != nil {
			return errors.New("cannot write promotion report. Check the output destination")
		}
		return nil
	}
	var text strings.Builder
	for _, p := range rows {
		fmt.Fprintf(&text, "%s %s %s", evalCell(p.ID), evalCell(p.State), evalCell(p.Decision))
		if p.Note != "" {
			fmt.Fprintf(&text, " %s", evalCell(p.Note))
		}
		text.WriteByte('\n')
		for _, op := range p.Operations {
			fmt.Fprintf(&text, "  %s %s %s %s", evalCell(op.Kind), evalCell(op.Gateway), evalCell(op.Object), evalCell(op.Status))
			if op.Seen != "" {
				fmt.Fprintf(&text, " seen %s", evalCell(op.Seen))
			}
			text.WriteByte('\n')
		}
	}
	if _, err := io.WriteString(cmd.OutOrStdout(), text.String()); err != nil {
		return errors.New("cannot write promotion report. Check the output destination")
	}
	return nil
}

func newAIRollbackCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "rollback <id>",
		Short:   "Undo the operations of one promotion",
		Long:    "Undo the operations of one promotion, in reverse order.\n--dry-run prints the checks and writes nothing;\n--confirm writes the undo steps. Exactly one is given.",
		Example: "dot ai gateway rollback <id> --dry-run",
		Args:    cobra.ExactArgs(1),
		RunE:    runAIRollback,
	}
	cmd.Flags().Bool("dry-run", false, "print the checks without writing")
	cmd.Flags().Bool("confirm", false, "write the undo steps")
	cmd.Flags().Bool("json", false, "emit a dot.ai.gateway.promotion/v1 report")
	return cmd
}

func runAIRollback(cmd *cobra.Command, args []string) error {
	dry, _ := cmd.Flags().GetBool("dry-run")
	confirm, _ := cmd.Flags().GetBool("confirm")
	if dry == confirm {
		return &ExitCodeError{Code: 1, Err: fmt.Errorf("exactly one of --dry-run and --confirm is required. Run rollback with --dry-run to see the checks, then with --confirm")}
	}
	opts, getenv := aiModelOptions(cmd)
	settings, err := gatewaySettingsForCmd(cmd)
	if err != nil {
		return errors.New("cannot read gateway settings. Check --config and file permissions")
	}
	store := aideploy.Store{Home: opts.Home, Getenv: getenv, Gateways: settings,
		Manager: aigateway.New(opts.Home, runtime.GOOS, opts.ExplicitHome)}
	report, err := store.RollbackPromotion(cmd.Context(), args[0], dry)
	if err != nil && report.Outcome == "" {
		return errors.New("cannot read the promotion journal. Check space and restore a valid owner-only promotions.json (0600)")
	}
	return writePromotionReport(cmd, report, err)
}

func writePromotionReport(cmd *cobra.Command, report aideploy.PromotionReport, err error) error {
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
		if json.NewEncoder(cmd.OutOrStdout()).Encode(report) != nil {
			return errors.New("cannot write promotion report. Check the output destination")
		}
	} else {
		var text strings.Builder
		if report.Promotion != nil {
			fmt.Fprintf(&text, "%s %s\n", evalCell(report.Outcome), evalCell(report.Promotion.ID))
			for _, op := range report.Promotion.Operations {
				fmt.Fprintf(&text, "%s %s %s %s", evalCell(op.Kind), evalCell(op.Gateway), evalCell(op.Object), evalCell(op.Status))
				if op.Seen != "" {
					fmt.Fprintf(&text, " seen %s", evalCell(op.Seen))
				}
				text.WriteByte('\n')
			}
		}
		if report.Reason != "" {
			fmt.Fprintf(&text, "%s\n", evalCell(report.Reason))
		}
		if _, err := io.WriteString(cmd.OutOrStdout(), text.String()); err != nil {
			return errors.New("cannot write promotion report. Check the output destination")
		}
	}
	if err != nil {
		var coded *ExitCodeError
		if errors.As(err, &coded) {
			return err
		}
		return &ExitCodeError{Code: 1, Err: err}
	}
	switch report.Outcome {
	case "applied", "verified", "rolled-back":
		return nil
	case "dry-run":
		return nil
	default:
		return &ExitCodeError{Code: 1, Err: fmt.Errorf("promotion is %s. Review the reason above", report.Outcome)}
	}
}

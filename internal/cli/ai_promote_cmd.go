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

func newAIPromoteCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "promote",
		Short: "Show what would have to change to match a decision",
		Long: `Show the operations that would make the configured gateways and
clients match a decision, in the order they would be applied. The plan
is read-only: gateways are read with GET only and no config file is
written. --dry-run shows the plan; --confirm applies the operations of
a ready plan whose fingerprint matches, and journals the run. Exactly
one of --dry-run and --confirm is given. A plan adds at most one model
per node, so use dot ai gateway model add first if a node needs more
and rerun the dry run. An equal fingerprint means an equal plan on
equal state and grants nothing.`,
		Example: "dot ai gateway promote --decision coding-v1 --deployment deployment.json --dry-run",
		Args:    cobra.NoArgs, RunE: runAIPromote,
	}
	cmd.Flags().String("decision", "", "decision ID (required)")
	cmd.Flags().String("deployment", "", "deployment JSON file (required)")
	cmd.Flags().Bool("dry-run", false, "plan without applying anything")
	cmd.Flags().String("confirm", "", "apply the ready plan with this fingerprint")
	cmd.Flags().Bool("json", false, "emit a dot.ai.gateway.promote/v1 report")
	_ = cmd.MarkFlagRequired("decision")
	_ = cmd.MarkFlagRequired("deployment")
	return cmd
}

func runAIPromote(cmd *cobra.Command, _ []string) error {
	dry, _ := cmd.Flags().GetBool("dry-run")
	confirm, _ := cmd.Flags().GetString("confirm")
	if dry == (confirm != "") {
		return &ExitCodeError{Code: 1, Err: fmt.Errorf("exactly one of --dry-run and --confirm is required. Run promote with --dry-run to see the plan, then with --confirm and its fingerprint")}
	}
	decision, _ := cmd.Flags().GetString("decision")
	opts, getenv := aiModelOptions(cmd)
	settings, err := gatewaySettingsForCmd(cmd)
	if err != nil {
		err = errors.New("cannot read gateway settings. Check --config and file permissions")
		if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
			if confirm != "" {
				report := aideploy.PromotionReport{Schema: "dot.ai.gateway.promotion/v1", Outcome: "refused", Reason: err.Error()}
				if json.NewEncoder(cmd.OutOrStdout()).Encode(report) != nil {
					return errors.New("cannot write promotion report. Check the output destination")
				}
				return &ExitCodeError{Code: 1, Err: err}
			}
			plan := aideploy.NewPromotionPlan(decision)
			plan.Result, plan.Reason = "refused", err.Error()
			if json.NewEncoder(cmd.OutOrStdout()).Encode(plan) != nil {
				return errors.New("cannot write promotion report. Check the output destination")
			}
			return &ExitCodeError{Code: 1, Err: err}
		}
		return err
	}
	store := aideploy.Store{Home: opts.Home, Getenv: getenv, Gateways: settings,
		Manager: aigateway.New(opts.Home, runtime.GOOS, opts.ExplicitHome)}
	deployment, _ := cmd.Flags().GetString("deployment")
	planOpts := aideploy.PlanOptions{Decision: decision, Deployment: deployment, Models: opts, Getenv: getenv}
	if confirm != "" {
		report, err := store.ApplyPromotion(cmd.Context(), planOpts, confirm)
		return writePromotionReport(cmd, report, err)
	}
	plan, err := store.PlanPromotion(cmd.Context(), planOpts)
	var text strings.Builder
	text.WriteString("Dry run. Nothing was written.\n")
	fmt.Fprintf(&text, "%s %s\n", plan.Result, evalCell(plan.Decision))
	if plan.Fingerprint != "" {
		fmt.Fprintf(&text, "Fingerprint %s\n", plan.Fingerprint)
		fmt.Fprintln(&text, plan.FingerprintNote)
	}
	for _, op := range plan.Operations {
		fmt.Fprintf(&text, "%s %s %s", op.Kind, evalCell(op.Gateway), evalCell(op.Object))
		if len(op.Before) > 0 || len(op.After) > 0 {
			fmt.Fprintf(&text, " [%s] -> [%s]", modelCell(strings.Join(op.Before, ", ")), modelCell(strings.Join(op.After, ", ")))
		}
		if len(op.Removed) > 0 {
			fmt.Fprintf(&text, " removed [%s]", modelCell(strings.Join(op.Removed, ", ")))
		}
		if op.Context > 0 {
			fmt.Fprintf(&text, " context %d", op.Context)
		}
		for _, file := range op.Files {
			fmt.Fprintf(&text, " %s", modelCell(file))
		}
		for _, field := range op.Fields {
			fmt.Fprintf(&text, " field %s", modelCell(field))
		}
		for _, skipped := range op.Skipped {
			fmt.Fprintf(&text, " skipped %s", modelCell(skipped))
		}
		text.WriteByte('\n')
	}
	for _, b := range plan.Blockers {
		if b.Gateway == "" && b.Object == "" {
			fmt.Fprintf(&text, "Blocked %s %s\n", evalCell(b.Code), evalCell(b.Message))
		} else {
			fmt.Fprintf(&text, "Blocked %s %s %s %s\n", evalCell(b.Code), evalCell(b.Gateway), evalCell(b.Object), evalCell(b.Message))
		}
	}
	fmt.Fprintf(&text, "Serving %s\n", evalCell(plan.Serving))
	if plan.Serving == "not-declared" {
		if len(plan.ServingChecksNotDone) > 0 {
			fmt.Fprintf(&text, "Serving checks not done (%s). No serving field in the deployment file.\n", strings.Join(plan.ServingChecksNotDone, ", "))
		}
	} else if plan.Serving == "unread" {
		if len(plan.ServingChecksNotDone) > 0 {
			fmt.Fprintf(&text, "Serving checks not done (%s). The deployment file was not read.\n", strings.Join(plan.ServingChecksNotDone, ", "))
		}
	} else if plan.ServingReport != nil {
		fmt.Fprintf(&text, "Serving transition %s (declared, not verified)\n", evalCell(plan.ServingReport.Transition))
		for _, check := range plan.ServingReport.Checks {
			fmt.Fprintf(&text, "Serving check %s %s", evalCell(check.Name), evalCell(check.Status))
			if len(check.Services) > 0 {
				fmt.Fprintf(&text, " [%s]", modelCell(strings.Join(check.Services, ", ")))
			}
			if check.Reason != "" {
				fmt.Fprintf(&text, " %s", evalCell(check.Reason))
			}
			text.WriteByte('\n')
		}
		for _, change := range plan.ServingReport.Changes {
			fmt.Fprintf(&text, "Serving change %s [%s] (declared, not verified)\n", evalCell(change.Service), modelCell(strings.Join(change.Fields, ", ")))
		}
	}
	for _, task := range plan.Unbound {
		fmt.Fprintf(&text, "Unbound %s\n", evalCell(task))
	}
	for _, item := range plan.Unmanaged {
		fmt.Fprintf(&text, "Unmanaged %s\n", evalCell(item))
	}
	if err != nil {
		fmt.Fprintf(&text, "%s\n", evalCell(plan.Reason))
	}
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
		if json.NewEncoder(cmd.OutOrStdout()).Encode(plan) != nil {
			return errors.New("cannot write promotion report. Check the output destination")
		}
	} else {
		if _, err := io.WriteString(cmd.OutOrStdout(), text.String()); err != nil {
			return errors.New("cannot write promotion report. Check the output destination")
		}
	}
	if err != nil {
		return err
	}
	switch plan.Result {
	case "ready", "nothing-to-do":
		return nil
	case "serving-change":
		return &ExitCodeError{Code: 1, Err: fmt.Errorf("promotion plan is serving-change. Carry out the listed serving changes, then set before and after equal in the deployment file and rerun the dry run")}
	default:
		return &ExitCodeError{Code: 1, Err: fmt.Errorf("promotion plan is %s. Review the blockers above", plan.Result)}
	}
}

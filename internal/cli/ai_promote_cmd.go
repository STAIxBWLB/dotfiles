package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/aideploy"
	"github.com/STAIxBWLB/dotfiles/internal/aigateway"
)

func newAIPromoteCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "promote",
		Short: "Preview or apply a confirmed gateway and client plan",
		PreRunE: func(cmd *cobra.Command, args []string) error {
			catchClosedPipe()
			// The mode selects the report of a refused home. Without a valid mode
			// there is no report, and the home is still refused first.
			if modeErr := checkPromotionMode(cmd); modeErr != nil {
				if err := resolveAIStoreHome(cmd, args); err != nil {
					return err
				}
				return modeErr
			}
			return refuseHomeAs(func(cmd *cobra.Command, reason string) any {
				if confirm, _ := cmd.Flags().GetString("confirm"); confirm != "" {
					return refusedPromotion(reason, false)
				}
				decision, _ := cmd.Flags().GetString("decision")
				return refusedPromotionPlan(decision, reason)
			})(cmd, args)
		},
		Long: `Use --dry-run to preview the ordered changes without writing.
Use --confirm FINGERPRINT to recheck and apply a ready plan under
the gateway change lock. Each change is recorded for rollback.
A plan adds at most one model per node. If a node needs more,
use dot ai gateway model add first and repeat the dry run.
A matching configuration does not verify a running model.

With --confirm --send, dot checks the deployment's requests and served
entries before applying changes. Once the configuration matches, it sends
one request per distinct bound combo and expected route on each gateway.
Requests can cost money. Each fallback gets a request too.`,
		Example: "dot ai gateway promote --decision coding-v1 --deployment deployment.json --dry-run",
		Args:    cobra.NoArgs, RunE: runAIPromote,
	}
	cmd.Flags().String("decision", "", "decision ID (required)")
	cmd.Flags().String("deployment", "", "deployment JSON file (required)")
	cmd.Flags().Bool("dry-run", false, "plan without applying anything")
	cmd.Flags().String("confirm", "", "apply the ready plan with this fingerprint")
	cmd.Flags().Bool("send", false, "verify served models after --confirm (requests can cost money)")
	cmd.Flags().Bool("json", false, "emit dot.ai.gateway.promote/v1 for preview or dot.ai.gateway.promotion/v1 for apply")
	_ = cmd.MarkFlagRequired("decision")
	_ = cmd.MarkFlagRequired("deployment")
	return cmd
}

// errPromotionWrite is joined to the error of the command itself: a report
// that cannot be written must not hide why the command was refused.
var errPromotionWrite = errors.New("cannot write promotion report. Check the output destination")

func checkPromotionMode(cmd *cobra.Command) error {
	dry, _ := cmd.Flags().GetBool("dry-run")
	confirm, _ := cmd.Flags().GetString("confirm")
	send, _ := cmd.Flags().GetBool("send")
	if send && (dry || confirm == "") {
		return &ExitCodeError{Code: 1, Err: errors.New("--send requires --confirm. Use --dry-run alone to preview the plan")}
	}
	if dry == (confirm != "") || cmd.Flags().Changed("dry-run") && cmd.Flags().Changed("confirm") {
		return &ExitCodeError{Code: 1, Err: errors.New("exactly one of --dry-run and --confirm is required. Run promote with --dry-run to see the plan, then with --confirm and its fingerprint")}
	}
	return nil
}

func refusedPromotion(reason string, dry bool) aideploy.PromotionReport {
	return aideploy.PromotionReport{Schema: "dot.ai.gateway.promotion/v1", DryRun: dry, Outcome: "refused", Reason: reason}
}

func refusedPromotionPlan(decision, reason string) aideploy.PromotionPlan {
	plan := aideploy.NewPromotionPlan(decision)
	plan.Result, plan.Reason = "refused", reason
	return plan
}

// checkPromotionHome refuses a relative home. Promote and rollback lock the
// home before they read the journal that refuses it.
func checkPromotionHome(home string) error {
	if filepath.IsAbs(home) {
		return nil
	}
	return errors.New("the home must be an absolute path. Pass it with --home or DOTFILES_HOME")
}

func runAIPromote(cmd *cobra.Command, _ []string) error {
	confirm, _ := cmd.Flags().GetString("confirm")
	send, _ := cmd.Flags().GetBool("send")
	decision, _ := cmd.Flags().GetString("decision")
	opts, getenv := aiModelOptions(cmd)
	settings, err := gatewaySettingsForCmd(cmd)
	if err != nil {
		err = errors.New("cannot read gateway settings. Check --config and file permissions")
	} else {
		err = checkPromotionHome(opts.Home)
	}
	if err != nil {
		if confirm != "" {
			return writePromotionReport(cmd, refusedPromotion(err.Error(), false), err)
		}
		if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
			if json.NewEncoder(cmd.OutOrStdout()).Encode(refusedPromotionPlan(decision, err.Error())) != nil {
				return errors.Join(err, errPromotionWrite)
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
		planOpts.Send = send
		var announceErr error
		planOpts.Announce = func(names []string) {
			var text strings.Builder
			fmt.Fprintf(&text, "Sending %d model requests:\n", len(names))
			for _, name := range names {
				fmt.Fprintln(&text, " ", evalCell(name))
			}
			_, announceErr = io.WriteString(cmd.ErrOrStderr(), text.String())
		}
		report, err := store.ApplyPromotion(cmd.Context(), planOpts, confirm)
		if announceErr != nil {
			// The changes are applied by then, so the report has to say it.
			report.Reason += ". The list of model requests could not be written to standard error. The checks of this promotion name each request, also in dot ai gateway promotions"
		}
		return writePromotionReport(cmd, report, err)
	}
	plan, err := store.PlanPromotion(cmd.Context(), planOpts)
	var text strings.Builder
	text.WriteString("Dry run. Nothing was written.\n")
	fmt.Fprintf(&text, "%s %s\n", plan.Result, evalCell(plan.Decision))
	for _, id := range plan.Pending {
		fmt.Fprintf(&text, "Promotion %s running or interrupted\n", id)
	}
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
	var writeErr error
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
		writeErr = json.NewEncoder(cmd.OutOrStdout()).Encode(plan)
	} else {
		_, writeErr = io.WriteString(cmd.OutOrStdout(), text.String())
	}
	if writeErr != nil {
		if err == nil {
			err = errors.New("promotion plan is " + plan.Result)
		}
		return errors.Join(err, errPromotionWrite, errors.New("then repeat --dry-run to see the details"))
	}
	if err != nil {
		return err
	}
	return promotionPlanError(plan.Result)
}

// promotionPlanError is nil when the plan can go on to a confirmation.
func promotionPlanError(result string) error {
	switch result {
	case "ready", "nothing-to-do":
		return nil
	case "serving-change":
		return &ExitCodeError{Code: 1, Err: fmt.Errorf("promotion plan is serving-change. Carry out the listed serving changes, then set before and after equal in the deployment file and rerun the dry run")}
	default:
		return &ExitCodeError{Code: 1, Err: fmt.Errorf("promotion plan is %s. Review the blockers above", result)}
	}
}

func newAIPromotionsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "promotions [<id>]",
		Short:   "List confirmed promotions from the journal",
		PreRunE: resolveAIStoreHome,
		Long:    "List the journal of confirmed promotions, newest first.\nIt works offline and writes nothing.",
		Example: "dot ai gateway promotions --json",
		Args:    cobra.MaximumNArgs(1),
		RunE:    runAIPromotions,
	}
	cmd.Flags().Bool("json", false, "emit a dot.ai.gateway.promotions/v1 report")
	return cmd
}

func runAIPromotions(cmd *cobra.Command, args []string) error {
	store := aideploy.Store{Home: homeFromCmd(cmd)}
	id := ""
	if len(args) > 0 {
		id = args[0]
	}
	rows, err := store.Promotions(id)
	if err != nil {
		return err
	}
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
		doc := struct {
			Schema     string               `json:"schema"`
			Promotions []aideploy.Promotion `json:"promotions"`
		}{Schema: "dot.ai.gateway.promotions/v1", Promotions: rows}
		if json.NewEncoder(cmd.OutOrStdout()).Encode(doc) != nil {
			return errPromotionWrite
		}
		return nil
	}
	var text strings.Builder
	for _, p := range rows {
		fmt.Fprintf(&text, "%s %s %s %s", p.ID, p.State, evalCell(p.Decision), p.Started)
		writePromotionOperations(&text, p)
	}
	if _, err := io.WriteString(cmd.OutOrStdout(), text.String()); err != nil {
		return errPromotionWrite
	}
	return nil
}

func newAIRollbackCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rollback <id>",
		Short: "Undo the operations of one promotion",
		PreRunE: func(cmd *cobra.Command, args []string) error {
			catchClosedPipe()
			return refuseHomeAs(func(cmd *cobra.Command, reason string) any {
				dry, _ := cmd.Flags().GetBool("dry-run")
				return refusedPromotion(reason, dry)
			})(cmd, args)
		},
		Long: `Use --dry-run to check all objects without writing. Use --confirm
to repeat the checks and restore client backups and combo snapshots
in reverse order. Added models stay listed. Undo newer changes first.
An interrupted rollback can be checked and run again.`,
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
	if dry == confirm || cmd.Flags().Changed("dry-run") && cmd.Flags().Changed("confirm") {
		return &ExitCodeError{Code: 1, Err: fmt.Errorf("exactly one of --dry-run and --confirm is required. Run rollback with --dry-run to see the checks, then with --confirm")}
	}
	opts, getenv := aiModelOptions(cmd)
	settings, err := gatewaySettingsForCmd(cmd)
	if err == nil {
		err = checkPromotionHome(opts.Home)
	}
	if err != nil {
		return writePromotionReport(cmd, refusedPromotion(err.Error(), dry), err)
	}
	store := aideploy.Store{Home: opts.Home, Getenv: getenv, Gateways: settings,
		Manager: aigateway.New(opts.Home, runtime.GOOS, opts.ExplicitHome)}
	report, err := store.RollbackPromotion(cmd.Context(), args[0], dry)
	return writePromotionReport(cmd, report, err)
}

func writePromotionReport(cmd *cobra.Command, report aideploy.PromotionReport, err error) error {
	// The change is made before its report, so a lost report must not hide it.
	confirmed := report.Promotion != nil && !report.DryRun
	lost := func() error {
		if confirmed {
			return errors.Join(fmt.Errorf("%s %s. %s", report.Outcome, report.Promotion.ID, report.Reason), errPromotionWrite,
				errors.New("run dot ai gateway promotions to see the recorded state before you retry, with the same --home or DOTFILES_HOME if you set one"))
		}
		if report.Promotion != nil {
			if err == nil {
				err = errors.New("rollback preview completed and changed nothing")
			}
			return errors.Join(err, errPromotionWrite, errors.New("then repeat rollback --dry-run to see the checks"))
		}
		return errors.Join(err, errPromotionWrite)
	}
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
		if json.NewEncoder(cmd.OutOrStdout()).Encode(report) != nil {
			return lost()
		}
	} else {
		var text strings.Builder
		if report.Promotion != nil {
			fmt.Fprintf(&text, "%s %s", report.Outcome, report.Promotion.ID)
			writePromotionOperations(&text, *report.Promotion)
		}
		if report.Reason != "" {
			fmt.Fprintf(&text, "%s\n", evalCell(report.Reason))
		}
		if _, writeErr := io.WriteString(cmd.OutOrStdout(), text.String()); writeErr != nil {
			return lost()
		}
	}
	if err != nil {
		return &ExitCodeError{Code: 1, Err: err}
	}
	return nil
}

func writePromotionOperations(text *strings.Builder, p aideploy.Promotion) {
	if p.Note != "" {
		fmt.Fprintf(text, " %s", evalCell(p.Note))
	}
	text.WriteByte('\n')
	for _, op := range p.Operations {
		fmt.Fprintf(text, "  %s %s %s %s", op.Kind, evalCell(op.Gateway), evalCell(op.Object), op.Status)
		if op.Seen != "" {
			fmt.Fprintf(text, " seen %s", op.Seen)
		}
		if op.Rollback != "" {
			fmt.Fprintf(text, " rollback %s", evalCell(op.Rollback))
		}
		if op.RollbackSeen != "" {
			fmt.Fprintf(text, " seen %s", op.RollbackSeen)
		}
		if op.Note != "" {
			fmt.Fprintf(text, " %s", evalCell(op.Note))
		}
		text.WriteByte('\n')
	}
	for _, c := range p.Checks {
		fmt.Fprintf(text, "  served %s %s %s", evalCell(c.Gateway), evalCell(c.Name), c.Status)
		if c.Code != "" {
			fmt.Fprintf(text, " %s", c.Code)
		}
		text.WriteByte('\n')
	}
}

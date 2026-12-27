package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
	"github.com/STAIxBWLB/dotfiles/internal/aigateway"
)

// addAIEvalTrialCmds registers the trial commands (plan, run, status)
// next to the record commands. Only run --send makes a request.
func addAIEvalTrialCmds(group *cobra.Command) {
	plan := &cobra.Command{
		Use:   "plan <trial-file>",
		Short: "Resolve a trial into a reviewed plan, sending nothing",
		Example: "dot ai eval plan trial.json --output trial.plan.json\n" +
			"dot ai eval plan trial.json --output trial.plan.json --json",
		Args: cobra.ExactArgs(1), RunE: runAIEvalPlan,
	}
	plan.Flags().String("output", "", "write the plan to a new owner-only file (required)")
	plan.Flags().Bool("json", false, "emit a dot.ai.eval.plan.summary/v1 JSON report")

	run := &cobra.Command{
		Use:   "run <plan-file>",
		Short: "Preview a plan, run controls, send requests or close a run",
		Long: "Without an action flag, run checks the plan and shows what it would do.\n\n" +
			"  --send      runs repository controls, sends requests and stores the run\n" +
			"  --controls  runs repository commands in disposable local containers\n" +
			"  --close     closes an interrupted run and forcibly removes any\n" +
			"              repository containers for this plan",
		Example: "dot ai eval run trial.plan.json\n" +
			"dot ai eval run trial.plan.json --controls\n" +
			"dot ai eval run trial.plan.json --send\n" +
			"dot ai eval run trial.plan.json --close",
		Args: cobra.ExactArgs(1), RunE: runAIEvalRun,
	}
	run.Flags().Bool("send", false, "run repository controls before sending the plan's requests")
	run.Flags().Bool("controls", false, "run the controls of the repository cases in disposable local docker containers, sending and storing nothing")
	run.Flags().Bool("keep-private", false, "store prompts, replies and patches privately, excluding load and warm-up replies")
	run.Flags().Bool("close", false, "close an interrupted run from its journal without sending; for repository cases, remove its containers")
	run.Flags().Bool("json", false, "emit a JSON report")

	status := &cobra.Command{
		Use:     "status [<run-id>]",
		Short:   "List interrupted or running trials from their journals",
		Example: "dot ai eval status",
		Args:    cobra.MaximumNArgs(1), RunE: runAIEvalStatus,
	}
	status.Flags().Bool("json", false, "emit a dot.ai.eval.status/v1 JSON report")
	group.AddCommand(plan, run, status)
}

func runAIEvalPlan(cmd *cobra.Command, args []string) error {
	if dry, _ := cmd.Flags().GetBool("dry-run"); dry {
		return errors.New("--dry-run does not apply to ai eval plan. Omit --dry-run to write the plan")
	}
	output, _ := cmd.Flags().GetString("output")
	if output == "" {
		return errors.New("plan output is required. Pass --output with a new file path")
	}
	home := homeFromCmd(cmd)
	if !filepath.IsAbs(home) {
		return errors.New("evaluation home must be absolute. Supply an absolute --home path")
	}
	if err := checkAIOutput(cmd, "plan", output); err != nil {
		return err
	}
	data, err := os.ReadFile(args[0])
	if err != nil {
		return errors.New("cannot read the trial file. Check its path and permissions")
	}
	trial, err := aieval.DecodeTrial(data)
	if err != nil {
		return err
	}
	if err := aieval.NewStore(home).RefuseDuplicate(trial.ID); err != nil {
		return err
	}
	settings, err := gatewaySettingsForCmd(cmd)
	if err != nil {
		return err
	}
	m := aigateway.New(home, runtime.GOOS, homeOverrideFrom(cmd) != "")
	resolved, err := aieval.ResolveTrial(trial, func(name string) (string, error) {
		target, err := m.ResolveGateway(settings, name)
		if err != nil {
			return "", err
		}
		return aieval.URLFromConfig(target.Entry.URL), nil
	})
	if err != nil {
		return err
	}
	plan, err := aieval.NewPlanContext(cmd.Context(), resolved, harnessVersion(cmd))
	if err != nil {
		return err
	}
	if err := aieval.NewStore(home).WritePlan(output, plan); err != nil {
		return err
	}
	keySet := plan.KeyEnv != "" && os.Getenv(plan.KeyEnv) != ""
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(plan.Summary(keySet))
	}
	w := cmd.OutOrStdout()
	if _, err := fmt.Fprintf(w, "plan %s (%s): %d requests, %d output tokens maximum, checksum %s\n",
		plan.Trial.ID, plan.Schema, plan.Requests, plan.TokenBudget, plan.Checksum); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "  route %s url %s model %s harness %s random prefix %s\n",
		plan.Route, evalCell(plan.URL), evalCell(plan.Trial.Model), plan.Harness, plan.RandomToken); err != nil {
		return err
	}
	if plan.KeyEnv != "" {
		if _, err := fmt.Fprintf(w, "  key variable %s: %s\n", plan.KeyEnv, setText(keySet)); err != nil {
			return err
		}
	}
	return aieval.PrintRepositories(w, plan, evalCell)
}

func setText(set bool) string {
	if set {
		return "set"
	}
	return "not set"
}

// runAIEvalRun handles run and its --send, --controls and --close. Without a
// flag it checks the plan and prints what it would send. Only --send makes
// requests, and both --send and --controls can start containers.
func runAIEvalRun(cmd *cobra.Command, args []string) error {
	send, _ := cmd.Flags().GetBool("send")
	controls, _ := cmd.Flags().GetBool("controls")
	closeRun, _ := cmd.Flags().GetBool("close")
	if dry, _ := cmd.Flags().GetBool("dry-run"); dry && (send || controls || closeRun) {
		return errors.New("--dry-run does not apply to ai eval run --send, --controls or --close. Omit --dry-run")
	}
	if send && closeRun || send && controls || controls && closeRun {
		return errors.New("--send, --controls and --close are mutually exclusive. Use one")
	}
	home := homeFromCmd(cmd)
	if !filepath.IsAbs(home) {
		return errors.New("evaluation home must be absolute. Supply an absolute --home path")
	}
	plan, err := aieval.ReadPlan(args[0])
	if err != nil {
		return err
	}
	if closeRun {
		if err := aieval.NewStore(home).CloseRun(plan); err != nil {
			return err
		}
		if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{
				"schema": "dot.ai.eval.run/v1", "id": plan.Trial.ID, "closed": true,
			})
		}
		text := "closed run %s from its journal\n"
		if len(plan.Images) > 0 {
			text = "removed containers for run %s and closed any pending journal\n"
		}
		_, err := fmt.Fprintf(cmd.OutOrStdout(), text, plan.Trial.ID)
		return err
	}
	if controls {
		return aieval.RunControls(cmd.Context(), home, plan, runOptions(cmd))
	}
	if !send {
		if err := aieval.CheckPlanEligible(home, plan, runOptions(cmd)); err != nil {
			return err
		}
		if plan.Repositories, err = aieval.VerifyRepositories(cmd.Context(), plan); err != nil {
			return err
		}
		return aieval.Preview(plan, runOptions(cmd))
	}
	return aieval.RunPlan(cmd.Context(), home, plan, runOptions(cmd))
}

func runOptions(cmd *cobra.Command) aieval.RunOptions {
	keepPrivate, _ := cmd.Flags().GetBool("keep-private")
	asJSON, _ := cmd.Flags().GetBool("json")
	opts := aieval.RunOptions{
		KeepPrivate: keepPrivate,
		JSON:        asJSON,
		Out:         cmd.OutOrStdout(),
		Version:     harnessVersion(cmd),
		Show:        evalCell,
	}
	// Re-resolve the gateway name at run time so a moved URL refuses.
	opts.Resolve = func(name string) (string, error) {
		settings, err := gatewaySettingsForCmd(cmd)
		if err != nil {
			return "", err
		}
		m := aigateway.New(homeFromCmd(cmd), runtime.GOOS, homeOverrideFrom(cmd) != "")
		target, err := m.ResolveGateway(settings, name)
		if err != nil {
			return "", err
		}
		return aieval.URLFromConfig(target.Entry.URL), nil
	}
	return opts
}

func runAIEvalStatus(cmd *cobra.Command, args []string) error {
	home := homeFromCmd(cmd)
	if !filepath.IsAbs(home) {
		return errors.New("evaluation home must be absolute. Supply an absolute --home path")
	}
	var id string
	if len(args) == 1 {
		if id = args[0]; !aieval.ValidRunID(id) {
			return errors.New("invalid evaluation run ID. Use the ID shown by dot ai eval status")
		}
	}
	entries, err := aieval.NewStore(home).Status(id)
	if err != nil {
		return err
	}
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(aieval.StatusReport{Schema: "dot.ai.eval.status/v1", Entries: entries})
	}
	w := cmd.OutOrStdout()
	if len(entries) == 0 {
		_, err := fmt.Fprintln(w, "no interrupted or running trials")
		return err
	}
	for _, e := range entries {
		if _, err := fmt.Fprintf(w, "%s %s %d/%d cases, started %s\n", e.ID, e.State, e.Finished, e.Total, e.StartedAt); err != nil {
			return err
		}
	}
	return nil
}

// harnessVersion is the dot version the plan binds to. Tests build the
// root with version "dev", so plans built in tests carry "dev".
func harnessVersion(cmd *cobra.Command) string {
	if cmd.Root() == nil || cmd.Root().Version == "" {
		return "dev"
	}
	return cmd.Root().Version
}

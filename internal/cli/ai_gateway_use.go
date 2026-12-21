package cli

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/aigateway"
	"github.com/STAIxBWLB/dotfiles/internal/aimodels"
)

func addAIGatewayUseCmds(group *cobra.Command) {
	use := &cobra.Command{Use: "use <gateway>", Short: "Switch this host's agents to a configured gateway",
		Example: "dot ai gateway use local --dry-run", Args: cobra.ExactArgs(1), RunE: runAIGatewayUse}
	use.Flags().Bool("force", false, "switch without requiring a successful gateway health check")
	use.Flags().Bool("json", false, "emit a dot.ai.gateway.use/v1 report")
	endpoint := &cobra.Command{Use: "endpoint", Short: "Show the machine gateway endpoint record",
		Example: "dot ai gateway endpoint --json", Args: cobra.NoArgs, RunE: runAIGatewayEndpoint}
	endpoint.Flags().Bool("write", false, "publish the current machine selection from config and host state")
	endpoint.Flags().Bool("json", false, "emit the dot.ai.gateway.endpoint/v1 record")
	group.AddCommand(use, endpoint)
}

func runAIGatewayEndpoint(cmd *cobra.Command, _ []string) error {
	if cmd.Flags().Changed("gateway") {
		return errors.New("endpoint uses the machine gateway choice. Remove --gateway or change the selection with dot ai gateway use")
	}
	home := homeFromCmd(cmd)
	if !filepath.IsAbs(home) {
		return errors.New("gateway home must be absolute. Supply an absolute --home path")
	}
	manager := aigateway.New(home, runtime.GOOS, homeOverrideFrom(cmd) != "")
	var record aigateway.EndpointRecord
	var err error
	if write, _ := cmd.Flags().GetBool("write"); write {
		if dry, _ := cmd.Flags().GetBool("dry-run"); dry {
			return errors.New("--write and --dry-run cannot be combined. Remove one flag")
		}
		settings, err := gatewaySettingsForCmd(cmd)
		if err != nil {
			return err
		}
		record, err = manager.RefreshEndpoint(cmd.Context(), settings)
		if err != nil {
			return err
		}
	} else {
		record, err = manager.ReadEndpoint()
		if err != nil {
			return err
		}
	}
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(record)
	}
	p := printerFrom(cmd)
	p.Line("Gateway %s", modelCell(record.Gateway))
	for _, value := range record.URLs {
		p.Line("  %s", modelCell(value))
	}
	return nil
}

type gatewayUseReport struct {
	Schema string `json:"schema"`
	DryRun bool   `json:"dry_run"`
	aigateway.UsePlan
	aigateway.UseResult
	Mismatches []string `json:"probe_mismatches,omitempty"`
}

func runAIGatewayUse(cmd *cobra.Command, args []string) error {
	requested, _ := cmd.Flags().GetString("gateway")
	if requested != "" && requested != args[0] {
		return errors.New("--gateway differs from the use argument. Select one configured gateway")
	}
	if err := cmd.Flags().Set("gateway", args[0]); err != nil {
		return err
	}
	manager, target, settings, err := gatewayTargetForCmd(cmd)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	opts, getenv := aiModelOptions(cmd)
	force, _ := cmd.Flags().GetBool("force")
	plan, err := manager.PlanUse(ctx, settings, target.Name, opts, getenv, force)
	if err != nil {
		return err
	}
	dry, _ := cmd.Flags().GetBool("dry-run")
	asJSON, _ := cmd.Flags().GetBool("json")
	report := gatewayUseReport{Schema: "dot.ai.gateway.use/v1", DryRun: dry, UsePlan: plan}
	if !asJSON {
		printGatewayUsePlan(cmd, plan)
	}
	if dry {
		if asJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
		}
		printerFrom(cmd).Line("Dry run complete.")
		return nil
	}

	report.UseResult, err = manager.ApplyUse(ctx, plan)
	if err == nil {
		report.Mismatches, err = probeGatewayUse(cmd, plan, opts, getenv)
	}
	if asJSON {
		return errors.Join(err, json.NewEncoder(cmd.OutOrStdout()).Encode(report))
	}
	p := printerFrom(cmd)
	if report.Record != "" {
		p.Line("Change record %s", modelCell(report.Record))
	}
	for _, backup := range report.Backups {
		p.Line("Backup %s", modelCell(backup))
	}
	for _, agent := range report.Mismatches {
		p.Line("Probe did not confirm the selected gateway for %s. Check dot ai models --probe", modelCell(agent))
	}
	return err
}

func printGatewayUsePlan(cmd *cobra.Command, plan aigateway.UsePlan) {
	p := printerFrom(cmd)
	p.Line("Use gateway %s on this host", modelCell(plan.Gateway))
	for _, edit := range plan.Edits {
		p.Line("Edit %s %s from %s to %s", modelCell(edit.File), modelCell(edit.Field), modelCell(edit.Old), modelCell(edit.New))
	}
	for _, field := range plan.Unknown {
		p.Line("Skip %s %s %s (URL matches no defined gateway)", field.Agent, modelCell(field.File), modelCell(field.Field))
	}
	for _, field := range plan.KeyReferences {
		p.Line("Check key reference %s %s", modelCell(field.File), modelCell(field.Field))
	}
}

func probeGatewayUse(cmd *cobra.Command, plan aigateway.UsePlan, opts aimodels.Options, getenv func(string) string) ([]string, error) {
	targets, warnings := aimodels.Discover(opts.Home, getenv)
	if len(warnings) != 0 {
		return nil, errors.New("could not read every agent configuration after switching. Check dot ai models")
	}
	opts.Probe = true
	report, err := aimodels.Inspect(cmd.Context(), targets, opts)
	if err != nil {
		return nil, err
	}
	var mismatches []string
	for _, row := range report.Agents {
		fresh := slices.Contains([]string{"ok", "changed", "label-mismatch"}, row.Status)
		if !fresh || !plan.MatchesEndpoint(row.ObservedEndpoint) {
			mismatches = append(mismatches, row.Agent)
		}
	}
	return mismatches, nil
}

package cli

import (
	"errors"
	"net/url"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/aigateway"
	"github.com/STAIxBWLB/dotfiles/internal/aimodels"
)

func addAIGatewayReplacementCmds(group *cobra.Command) {
	server := &cobra.Command{Use: "replace-server <node>", Short: "Change a node URL or drop its targets from combos",
		Example: "dot ai gateway replace-server gpu1 --url https://standby.example/v1 --dry-run",
		Args:    cobra.ExactArgs(1), RunE: runAIGatewayReplacement}
	server.Flags().String("url", "", "replacement node URL")
	server.Flags().String("location", "", "new label for the node's existing location entries")
	server.Flags().Bool("drop-from-combos", false, "remove the node from combos instead of changing its URL")
	server.MarkFlagsMutuallyExclusive("url", "drop-from-combos")
	model := &cobra.Command{Use: "replace-model <old-model-id> <new-model-id>", Short: "Replace a model in combos and agent configs",
		Example: "dot ai gateway replace-model g1/old g1/new --dry-run",
		Args:    cobra.ExactArgs(2), RunE: runAIGatewayReplacement}
	model.Flags().String("name", "", "display name for the replacement model")
	move := &cobra.Command{Use: "move <gateway>", Short: "Move a gateway URL and its client references",
		Example: "dot ai gateway move lab --url https://gateway.example/v1 --dry-run",
		Args:    cobra.ExactArgs(1), RunE: runAIGatewayReplacement}
	move.Flags().String("url", "", "new gateway URL")
	for _, command := range []*cobra.Command{server, model, move} {
		command.Flags().Bool("dry-run", false, "show the complete plan without writing or probing")
	}
	group.AddCommand(server, model, move)
}

func runAIGatewayReplacement(cmd *cobra.Command, args []string) error {
	action := cmd.Name()
	if action == "move" {
		requested, _ := cmd.Flags().GetString("gateway")
		if requested != "" && requested != args[0] {
			return errors.New("--gateway differs from the move argument. Select one configured gateway")
		}
		if err := cmd.Flags().Set("gateway", args[0]); err != nil {
			return err
		}
	}
	m, gateway, settings, err := gatewayTargetForCmd(cmd)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	request := aigateway.ReplacementRequest{Action: action, Old: args[0]}
	edit := aimodels.GatewayEditRequest{Action: action, Old: args[0], Gateway: gateway.Name}
	publishEndpoint := false
	switch action {
	case "replace-server":
		request.New, _ = cmd.Flags().GetString("url")
		request.DropFromCombos, _ = cmd.Flags().GetBool("drop-from-combos")
		edit.Location, _ = cmd.Flags().GetString("location")
		if request.New == "" && !request.DropFromCombos {
			return errors.New("replace-server needs a new URL. Pass --url or --drop-from-combos")
		}
		if cmd.Flags().Changed("location") && strings.TrimSpace(edit.Location) == "" {
			return errors.New("replacement location is empty. Pass a nonempty label")
		}
	case "replace-model":
		request.New, edit.New = args[1], args[1]
		edit.GatewayURL = gateway.Entry.URL
		edit.Name, _ = cmd.Flags().GetString("name")
		if cmd.Flags().Changed("name") && strings.TrimSpace(edit.Name) == "" {
			return errors.New("replacement name is empty. Pass a nonempty display name")
		}
	case "move":
		edit.Old = gateway.Entry.URL
		edit.New, _ = cmd.Flags().GetString("url")
		entry := gateway.Entry
		entry.URL = edit.New
		settings.Entries[gateway.Name] = entry
		if _, _, err := settings.Resolve(gateway.Name); err != nil {
			return err
		}
		if edit.Old == edit.New {
			return errors.New("gateway already uses that URL. Pass a different URL")
		}
		edit.GatewayFile, _ = cmd.Flags().GetString("config")
		if edit.GatewayFile == "" {
			edit.GatewayFile = statePathFor(aiStateHomeOverride(cmd))
		}
		endpoint, err := m.PlanEndpointRefresh(settings, true)
		if err != nil {
			return err
		}
		publishEndpoint = endpoint.Gateway != "" &&
			(endpoint.Gateway == gateway.Name || slices.Contains(settings.Fallback, gateway.Name))
	}

	plan, err := m.PlanReplacement(ctx, gateway, request)
	if err != nil {
		return err
	}
	edit.LocationKeys = plan.LocationKeys
	opts, getenv := aiModelOptions(cmd)
	clientPlan, err := aimodels.PlanGatewayEdits(ctx, opts, getenv, edit)
	if err != nil {
		return err
	}
	p := printerFrom(cmd)
	switch action {
	case "replace-model", "move":
		p.Line("%s: %s -> %s", action, modelCell(edit.Old), modelCell(edit.New))
	case "replace-server":
		if request.DropFromCombos {
			p.Line("Remove targets on %s from combos", modelCell(request.Old))
		}
		if edit.Location != "" {
			p.Line("Set matching location labels to %s", modelCell(edit.Location))
		}
	}
	for _, write := range plan.Operations {
		for _, step := range write.Plan {
			p.Line("Gateway %s", modelCell(step))
		}
		for _, connection := range write.Connections {
			p.Line("  attached connection %s", modelCell(connection))
		}
	}
	for _, field := range clientPlan.Fields {
		if field.KeyReference {
			p.Line("Check key reference %s %s", modelCell(field.File), modelCell(field.Field))
		} else {
			p.Line("Edit %s %s", modelCell(field.File), modelCell(field.Field))
		}
	}
	for _, field := range clientPlan.Skipped {
		p.Line("Skip %s %s %s (does not use the selected gateway)", field.Agent, modelCell(field.File), modelCell(field.Field))
	}
	if dry, _ := cmd.Flags().GetBool("dry-run"); dry {
		p.Line("Dry run complete.")
		return nil
	}
	before, warnings := aimodels.Discover(opts.Home, getenv)
	if len(warnings) > 0 {
		return errors.New("cannot read all agent routes before applying the plan. Check agent configs with dot ai models")
	}
	baseline, err := aimodels.Inspect(ctx, before, opts)
	if err != nil {
		return err
	}
	writes, err := m.ApplyReplacement(ctx, plan)
	backups := []string{}
	for _, write := range writes.Writes {
		if write.Snapshot != "" {
			backups = append(backups, write.Snapshot)
		}
		for _, note := range write.Notes {
			p.Line("%s", modelCell(note))
		}
	}
	if err == nil {
		var files []aimodels.GatewayFileChange
		files, err = aimodels.ApplyGatewayEdits(ctx, clientPlan)
		for _, file := range files {
			if file.Backup != "" {
				backups = append(backups, file.Backup)
			}
		}
	}
	if err == nil && publishEndpoint {
		_, err = m.RefreshEndpoint(ctx, settings)
	}
	if err == nil || len(backups) > 0 {
		record, recordErr := m.RecordReplacement(plan, backups, err == nil)
		if recordErr == nil {
			p.Line("Change record %s", modelCell(record))
		} else {
			for _, backup := range backups {
				p.Line("Backup %s", modelCell(backup))
			}
			err = errors.Join(err, recordErr)
		}
	}
	if err != nil {
		return err
	}
	after, warnings := aimodels.Discover(opts.Home, getenv)
	if len(warnings) > 0 {
		return errors.New("cannot re-read every agent route after applying the plan. Check dot ai models")
	}
	opts.Probe = true
	report, err := aimodels.Inspect(ctx, after, opts)
	if err != nil {
		return err
	}
	for _, agent := range gatewayProbeMismatches(edit, clientPlan.ModelLocation, before, baseline.Agents, report.Agents) {
		p.Line("Probe differs from plan or could not verify it for %s. Check dot ai models --probe", modelCell(agent))
	}
	return nil
}

func gatewayProbeMismatches(edit aimodels.GatewayEditRequest, modelLocation string, targets []aimodels.Target, before, after []aimodels.Agent) []string {
	actual := make(map[string]aimodels.Agent, len(after))
	for _, row := range after {
		actual[row.Agent] = row
	}
	var mismatches []string
	for i, row := range before {
		model, location := row.ConfiguredModel, row.Location
		switch edit.Action {
		case "replace-model":
			if model == edit.Old && targets[i].BaseURL == edit.GatewayURL {
				model = edit.New
				if modelLocation != "" && (row.LocationKey == "" || row.LocationKey == edit.Old) {
					location = modelLocation
				}
			}
		case "replace-server":
			if edit.Location != "" && slices.Contains(edit.LocationKeys, row.LocationKey) {
				location = edit.Location
			}
		case "move":
			// The label stays the same when its endpoint key moves.
		}
		got, ok := actual[row.Agent]
		observed := got.GatewayModel
		if observed == "" {
			observed = got.ResolvedModel
		}
		fresh := slices.Contains([]string{"ok", "changed", "label-mismatch"}, got.Status)
		modelDiffers := observed != model && observed != row.ResolvedModel && observed != row.GatewayModel
		if model != row.ConfiguredModel {
			modelDiffers = observed != model && (observed == "" || !strings.HasSuffix(model, "/"+observed))
		}
		if !ok || !fresh || got.ConfiguredModel != model || got.Location != location || modelDiffers {
			mismatches = append(mismatches, row.Agent)
			continue
		}
		if edit.Action == "move" && targets[i].BaseURL == edit.Old {
			newURL, err := url.Parse(edit.New)
			if err != nil || got.ObservedEndpoint != newURL.Scheme+"://"+newURL.Host {
				mismatches = append(mismatches, row.Agent)
			}
		}
	}
	return mismatches
}

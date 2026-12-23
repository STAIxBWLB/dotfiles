package cli

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/aigateway"
	"github.com/STAIxBWLB/dotfiles/internal/aimodels"
)

func addAIGatewayProviderCmds(group *cobra.Command) {
	provider := &cobra.Command{Use: "provider", Short: "Manage cloud API-key providers on a gateway",
		Long:    "Manage cloud API-key providers on a gateway.\n\nEntries live under ai.gateways.<name>.providers and name a key source, never\na key. dot sends the key only in the body of the management request. These\ncommands need a token with the admin scope.",
		Example: "dot ai gateway provider add claude-credits --dry-run", RunE: runAIGroupHelp}
	add := &cobra.Command{Use: "add <name>", Short: "Register a configured provider and test its key",
		Long:    "Register a configured provider on the gateway and test its key.\n\nThe gateway runs the test. For Anthropic it sends a one-token message billed\nto the key. For OpenAI it lists models, so it cannot see an empty balance.\nOmniRoute also tests a new connection by itself, so an Anthropic key may be\nbilled for two such messages.\n\nadd refuses a key that another connection of the provider seems to hold,\nbecause OmniRoute would reset the settings of that connection.",
		Example: "dot ai gateway provider add claude-credits --gateway personal", Args: cobra.ExactArgs(1), RunE: runAIGatewayProvider}
	rotate := &cobra.Command{Use: "rotate <name>", Short: "Replace a provider key on the gateway and test it",
		Example: "dot ai gateway provider rotate claude-credits", Args: cobra.ExactArgs(1), RunE: runAIGatewayProvider}
	remove := &cobra.Command{Long: `Delete one Anthropic or OpenAI API-key connection. The key stays valid at
the provider. The gateway renumbers sibling priorities, prunes combo lists
when another ID remains, keeps pins and route IDs, deletes proxy assignments
and quota history and attempts to delete stored model data. Review the
effects with --dry-run. The snapshot contains metadata only.

For other IDs in affected steps, dot shows the connection name, provider,
on/off state and stored test status when available. It does not check
whether these connections can serve the step.`, Use: "remove <name>", Short: "Delete a provider connection from the gateway",
		Example: "dot ai gateway provider remove claude-credits --dry-run", Args: cobra.ExactArgs(1), RunE: runAIGatewayProvider}
	for _, c := range []*cobra.Command{add, rotate, remove} {
		c.Flags().Bool("dry-run", false, "show the change without reading the key or writing")
	}
	provider.AddCommand(add, rotate, remove)
	group.AddCommand(provider)
}

func runAIGatewayProvider(cmd *cobra.Command, args []string) error {
	m, target, _, err := gatewayTargetForCmd(cmd)
	if err != nil {
		return err
	}
	ctx, name := cmd.Context(), args[0]
	dry, _ := cmd.Flags().GetBool("dry-run")
	entry := target.Entry.Providers[name]
	opts, _ := aiModelOptions(cmd)
	key := aigateway.ProviderLabelKey(entry.Provider)
	labeled := cmd.Name() == "add" && entry.Location != "" && key != ""
	status := func() (aigateway.Report, error) { return m.Status(ctx, target.Name, target.Entry) }
	var result aigateway.WriteResult
	p := printerFrom(cmd)
	switch cmd.Name() {
	case "add":
		if labeled {
			if err := checkProviderLabel(ctx, opts, key, entry.Location); err != nil {
				return err
			}
		}
		result, err = m.ProviderAdd(ctx, target, name, status, dry)
	case "rotate":
		result, err = m.ProviderRotate(ctx, target, name, status, dry)
	case "remove":
		result, err = m.ProviderRemove(ctx, target, name, dry, func(line string) { p.Line("%s", modelCell(line)) })
	}
	if result.LastProvider != "" {
		labelKey := aigateway.ProviderLabelKey(result.LastProvider)
		if location, readErr := providerLocation(ctx, opts, labelKey); readErr != nil {
			p.Warn("Could not check the shared location label. Check the location map before editing it.")
		} else if location != "" {
			p.Warn("The last connection of %s is gone. Check the shared location label with dot ai models labels.", result.LastProvider)
		}
	}
	for _, note := range result.Notes {
		p.Warn("%s", modelCell(note))
	}
	if err != nil {
		if cmd.Name() == "remove" {
			return fmt.Errorf("%s", modelCell(err.Error()))
		}
		if labeled && result.After != nil {
			p.Warn("The location label was not set. After the connection works, set it for key %s with dot ai models labels set --location", key)
		}
		return err
	}
	if dry {
		for _, step := range result.Plan {
			if cmd.Name() == "remove" {
				p.Line("Dry run. %s", modelCell(step))
				continue
			}
			p.Line("Dry run. Would run %s", modelCell(step))
		}
		if labeled {
			p.Line("Dry run. Would set location label %s for key %s", modelCell(entry.Location), key)
		}
		return nil
	}
	p.Line("Applied %s. Snapshot: %s", modelCell(result.Change), result.Snapshot)
	if result.Test != "" {
		p.Line("Connection test: %s", result.Test)
	}
	if !labeled {
		return nil
	}
	if result.Unsettled {
		p.Warn("The location label was not set, because the key is untested. After the connection works, set it for key %s with dot ai models labels set --location", key)
		return nil
	}
	// Another run may have set the label since the first check; KeepLocation
	// checks again under the label lock.
	if _, err := aimodels.ManageLabels(ctx, opts, nil, aimodels.LabelEdit{Action: "set", Key: key, Fields: map[string]string{"location": entry.Location}, KeepLocation: true}); err != nil {
		return fmt.Errorf("the provider was added, but its location label was not set: %s", modelCell(err.Error()))
	}
	p.Line("Location label for %s: %s", key, modelCell(entry.Location))
	return nil
}

// checkProviderLabel refuses to replace a different label under the key.
func checkProviderLabel(ctx context.Context, opts aimodels.Options, key, location string) error {
	current, err := providerLocation(ctx, opts, key)
	if err != nil {
		return err
	}
	if current != "" && current != location {
		return fmt.Errorf("the location map already labels key %s as %q, and this entry sets %q. Change the map with dot ai models labels set, or use the same location in the entry", key, current, location)
	}
	return nil
}

func providerLocation(ctx context.Context, opts aimodels.Options, key string) (string, error) {
	labels, err := aimodels.ManageLabels(ctx, opts, nil, aimodels.LabelEdit{Action: "list"})
	if err != nil {
		return "", fmt.Errorf("the location map could not be read: %s", modelCell(err.Error()))
	}
	for _, row := range labels.Rows {
		if row.Key == key {
			return row.Location, nil
		}
	}
	return "", nil
}

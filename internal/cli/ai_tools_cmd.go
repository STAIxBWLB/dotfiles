package cli

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/STAIxBWLB/dotfiles/internal/aisettings"
	"github.com/STAIxBWLB/dotfiles/internal/aitooling"
	"github.com/STAIxBWLB/dotfiles/internal/config"
	"github.com/spf13/cobra"
)

func newAIToolsCmd() *cobra.Command {
	c := &cobra.Command{Use: "tools", Short: "Inspect or reconcile selected development tooling"}
	list := &cobra.Command{Use: "list", Short: "List selectable tooling or inspect installed CLIs", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		asJSON, _ := cmd.Flags().GetBool("json")
		details, _ := cmd.Flags().GetBool("details")
		includeAuth, _ := cmd.Flags().GetBool("include-auth")
		if details || includeAuth {
			if asJSON {
				return usageError(cmd, fmt.Errorf("--details and --include-auth produce a human inventory, not catalog JSON; omit those flags for --json or omit --json for the inventory"))
			}
			return runAIList(cmd, nil)
		}
		if asJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
				Items []aitooling.Entry `json:"items"`
			}{Items: aitooling.Catalog()})
		}
		p := printerFrom(cmd)
		// Tab-separated rows read by scripts keep their columns: Raw skips the
		// report-width wrap Line applies.
		for _, e := range aitooling.Catalog() {
			p.Raw("%s\t%s\t%s\n", e.Kind, e.ID, e.Name)
		}
		return nil
	}}
	list.Flags().Bool("json", false, "print the selectable catalog as JSON")
	list.Flags().Bool("details", false, "show detected CLIs, portable settings and app casks instead of the catalog")
	list.Flags().Bool("include-auth", false, "show auth/local-secret paths in the detailed inventory")
	c.AddCommand(list)
	for _, spec := range []struct {
		name, short string
		op          aitooling.Operation
	}{{"status", "Show the saved tooling selection and where installs drifted", aitooling.Inspect}, {"apply", "Install or repair the saved tooling selection", aitooling.Ensure}} {
		op := spec.op
		child := &cobra.Command{Use: spec.name, Short: spec.short, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			selection, err := effectiveToolingForCmd(cmd)
			if err != nil {
				return err
			}
			if selection == nil {
				return fmt.Errorf("no tooling selection configured; run dot ai setup")
			}
			return runToolingSelection(cmd, *selection, op)
		}}
		child.Flags().Bool("json", false, "print JSON")
		c.AddCommand(child)
	}
	return c
}

func runToolingSelection(cmd *cobra.Command, selection config.AIToolingConfig, op aitooling.Operation) error {
	p := printerFrom(cmd)
	dry, _ := cmd.Flags().GetBool("dry-run")
	over := homeOverrideFrom(cmd)
	engine := aitooling.New(aitooling.Options{HomeDir: homeFromCmd(cmd), ExplicitHome: over != "", DryRun: dry, Out: cmd.ErrOrStderr()})
	if err := aitooling.ValidateSelection(selection); err != nil {
		return err
	}
	report, runErr := engine.Run(cmd.Context(), selection, op)
	if runErr != nil && len(report.Items) == 0 {
		return runErr
	}
	if op == aitooling.Ensure && cmd.Context().Err() == nil && !toolingAdmissionBlocked(report) && len(selection.Agents) > 0 {
		mgr := newAgentsManagerFromCmd(cmd)
		mgr.SelectedTools = append([]string{}, selection.Agents...)
		if _, err := mgr.Init(aisettings.InitOptions{}); err != nil {
			return err
		}
		if _, err := mgr.EnsureContinuityPolicy(); err != nil {
			return err
		}
		if !dry {
			if tools := registeredInstructionTools(mgr, selection.Agents); len(tools) > 0 {
				result, err := mgr.Apply(aisettings.ApplyOptions{Tools: tools})
				if result != nil {
					for _, warning := range result.Warnings {
						p.Warn("%s", warning)
					}
				}
				if err != nil {
					return err
				}
			}
		}
	}
	if len(selection.Agents) > 0 {
		mgr := newAgentsManagerFromCmd(cmd)
		needed, err := mgr.ContinuityPolicyNeeded()
		if err != nil {
			return err
		}
		if needed {
			report.Items = append(report.Items, aitooling.ItemResult{ID: "shared-context", Kind: "instructions", Status: "policy-missing", Detail: "run dot ai tools apply to install shared-context guidance"})
		}
		statuses, err := mgr.Status()
		if err != nil {
			return err
		}
		selected := map[string]bool{}
		for _, id := range registeredInstructionTools(mgr, selection.Agents) {
			selected[id] = true
		}
		for _, st := range statuses {
			if selected[st.Tool.ID] {
				detail := st.TargetPath + "; runtime discovery requires agent verification"
				if st.Detail != "" {
					detail = st.Detail
				}
				report.Items = append(report.Items, aitooling.ItemResult{ID: st.Tool.ID, Kind: "instructions", Status: st.Drift, Detail: detail})
			}
		}
	}
	asJSON, _ := cmd.Flags().GetBool("json")
	if asJSON {
		if err := json.NewEncoder(cmd.OutOrStdout()).Encode(report); err != nil {
			return err
		}
	} else {
		for _, item := range report.Items {
			p.Line("%s %s: %s %s", item.Kind, item.ID, item.Status, item.Detail)
		}
	}
	if runErr != nil {
		return runErr
	}
	if report.Failed > 0 || report.Deferred > 0 {
		return fmt.Errorf("tooling incomplete: %d failed, %d deferred", report.Failed, report.Deferred)
	}
	return nil
}

func toolingAdmissionBlocked(report aitooling.Report) bool {
	for _, item := range report.Items {
		if item.Kind == "resource" || item.ID == "admission" {
			return true
		}
	}
	return false
}

// Preserve the selected order and aliases for both writes and reports.
// A tooling selection includes Grok's Claude input, unlike --tool grok.
func registeredInstructionTools(mgr *aisettings.AgentsManager, agents []string) []string {
	var out []string
	for _, id := range agents {
		tool, ok := mgr.Tool(id)
		if !ok {
			continue
		}
		if tool.ID == "grok" && !slices.Contains(agents, "claude") {
			out = append(out, "claude")
		}
		out = append(out, id)
	}
	return out
}

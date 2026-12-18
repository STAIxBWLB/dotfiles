package cli

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/aitooling"
	"github.com/STAIxBWLB/dotfiles/internal/config"
	"github.com/STAIxBWLB/dotfiles/internal/ui"
	"github.com/spf13/cobra"
)

func newAISetupCmd() *cobra.Command {
	c := &cobra.Command{Use: "setup", Short: "Select agent CLIs, add-ons, instructions and skills", Args: cobra.NoArgs, RunE: runAISetup}
	c.Flags().String("agents", "", "selected agent IDs, comma separated (empty selects none)")
	c.Flags().String("tools", "", "selected add-on IDs: ripwire,ocr,gsd")
	c.Flags().String("skills", "", "selected askill skill names, comma separated")
	c.Flags().Bool("non-interactive", false, "require explicit or saved selections without prompting")
	return c
}

func runAISetup(cmd *cobra.Command, _ []string) error {
	// Named IDs are checked before any saved selection or prompt, so a retired
	// or unknown one is refused with its reason on every path.
	if err := checkNamedSetupIDs(cmd); err != nil {
		return err
	}
	state, err := loadStateForCmd(cmd)
	if err != nil {
		return err
	}
	selection, err := effectiveToolingForCmd(cmd)
	if err != nil {
		return err
	}
	yes, _ := cmd.Flags().GetBool("yes")
	noninteractive, _ := cmd.Flags().GetBool("non-interactive")
	unattended := yes || noninteractive
	if selection == nil {
		if unattended && !cmd.Flags().Changed("agents") {
			return usageError(cmd, fmt.Errorf("first noninteractive setup requires --agents; use --agents= for an empty selection"))
		}
		selection = &config.AIToolingConfig{Agents: []string{}}
		if !unattended {
			selection.Agents = detectedSetupAgents(cmd)
		}
	}
	for _, field := range []string{"agents", "tools", "skills"} {
		var values *[]string
		switch field {
		case "agents":
			values = &selection.Agents
		case "tools":
			values = &selection.Tools
		case "skills":
			values = &selection.Skills
		}
		if cmd.Flags().Changed(field) {
			raw, _ := cmd.Flags().GetString(field)
			*values = parseAgentToolIDs(raw)
			if field == "skills" {
				*values = []string{}
				for _, part := range strings.Split(raw, ",") {
					if name := strings.TrimSpace(part); name != "" {
						*values = append(*values, name)
					}
				}
			}
			continue
		}
		if unattended {
			continue
		}
		var options []string
		if field == "skills" {
			options, err = askillSkillChoices(cmd)
			if err != nil {
				printerFrom(cmd).Warn("shared skill selection unavailable: %v; preserving current choices", err)
				continue
			}
		} else {
			kind := "tool"
			if field == "agents" {
				kind = "agent"
			}
			for _, e := range aitooling.Catalog() {
				if e.Kind == kind {
					options = append(options, e.ID)
				}
			}
		}
		if len(options) == 0 {
			continue
		}
		*values, err = ui.MultiSelect("Select "+field, options, *values, false)
		if err != nil {
			return err
		}
	}
	selectedIDs := map[string]bool{}
	for _, id := range append(append([]string{}, selection.Agents...), selection.Tools...) {
		selectedIDs[id] = true
	}
	if selectedIDs["gsd"] {
		selectedIDs["gsd-pi"] = true
	}
	for id := range selection.Pins {
		if !selectedIDs[id] {
			delete(selection.Pins, id)
		}
	}
	if err := config.ValidateAITooling(selection); err != nil {
		return err
	}
	if err := aitooling.ValidateSelection(*selection); err != nil {
		return err
	}
	p := printerFrom(cmd)
	p.KV("Agents", strings.Join(selection.Agents, ", "))
	p.KV("Add-ons", strings.Join(selection.Tools, ", "))
	p.KV("Shared skills", strings.Join(selection.Skills, ", "))
	dry, _ := cmd.Flags().GetBool("dry-run")
	if !unattended && !dry {
		ok, err := ui.ConfirmBool("Apply this selection?", false, false)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
	}
	if !dry {
		state.Modules.AI.Enabled = true
		state.Modules.AI.AgentsSSOT = true
		state.Modules.AI.Tooling = selection
		if err := saveStateForCmd(cmd, state); err != nil {
			return err
		}
	}
	return runToolingSelection(cmd, *selection, aitooling.Ensure)
}

func checkNamedSetupIDs(cmd *cobra.Command) error {
	named := config.AIToolingConfig{}
	if cmd.Flags().Changed("agents") {
		raw, _ := cmd.Flags().GetString("agents")
		named.Agents = parseAgentToolIDs(raw)
	}
	if cmd.Flags().Changed("tools") {
		raw, _ := cmd.Flags().GetString("tools")
		named.Tools = parseAgentToolIDs(raw)
	}
	if err := aitooling.ValidateSelection(named); err != nil {
		return usageError(cmd, err)
	}
	return nil
}

func askillSkillChoices(cmd *cobra.Command) ([]string, error) {
	ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Second)
	defer cancel()
	return familyEngine(cmd).SkillChoices(ctx)
}

func detectedSetupAgents(cmd *cobra.Command) []string {
	override := homeOverrideFrom(cmd)
	engine := aitooling.New(aitooling.Options{HomeDir: homeFor(cmd), ExplicitHome: override != ""})
	agents := []string{}
	for _, entry := range aitooling.Catalog() {
		if entry.Kind != "agent" {
			continue
		}
		if override != "" {
			if engine.FindExecutable(entry.Binary) != "" {
				agents = append(agents, entry.ID)
			}
		} else if _, err := exec.LookPath(entry.Binary); err == nil {
			agents = append(agents, entry.ID)
		}
	}
	return agents
}

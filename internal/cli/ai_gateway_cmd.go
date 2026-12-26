package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/aigateway"
	"github.com/STAIxBWLB/dotfiles/internal/aimodels"
	"github.com/STAIxBWLB/dotfiles/internal/config"
)

func newAIGatewayCmd() *cobra.Command {
	group := &cobra.Command{Use: "gateway", Short: "Manage an OmniRoute gateway", Example: "dot ai gateway status", RunE: runAIGroupHelp}
	group.PersistentFlags().String("gateway", "", "gateway name (service commands prefer local enrollment; other commands prefer the host choice)")
	setup := &cobra.Command{Use: "setup", Short: "Enroll this host and start OmniRoute", Example: "dot ai gateway setup --listen 127.0.0.1", Args: cobra.NoArgs, RunE: runAIGateway}
	setup.Flags().String("listen", "", "address for the service bind (IPv4 or IPv6)")
	setup.Flags().Bool("allow-downgrade", false, "allow installation of an older release")
	install := &cobra.Command{Use: "install", Short: "Install or upgrade the selected OmniRoute release", Example: "dot ai gateway install --version 3.8.53", Args: cobra.NoArgs, RunE: runAIGateway}
	install.Flags().String("version", "", "install this stable X.Y.Z release")
	install.Flags().Bool("allow-downgrade", false, "allow installation of an older release")
	status := &cobra.Command{Use: "status", Short: "Show the version pin, service bind and health", Example: "dot ai gateway status --json", Args: cobra.NoArgs, RunE: runAIGateway}
	status.Flags().Bool("json", false, "emit a dot.ai.gateway.status/v1 report")
	group.AddCommand(setup, install, status)
	for _, item := range []struct{ action, help string }{
		{"start", "Start the enrolled gateway service"},
		{"stop", "Stop the enrolled gateway service"},
		{"restart", "Restart the enrolled gateway service"},
		{"logs", "Show gateway lifecycle events and raw log locations"},
	} {
		group.AddCommand(&cobra.Command{Use: item.action, Short: item.help, Example: "dot ai gateway " + item.action, Args: cobra.NoArgs, RunE: runAIGateway})
	}
	addAIGatewayRouteCmds(group)
	addAIGatewayProviderCmds(group)
	addAIGatewayReplacementCmds(group)
	addAIGatewayUseCmds(group)
	group.AddCommand(newAIPromoteCmd())
	group.AddCommand(newAIPromotionsCmd())
	group.AddCommand(newAIRollbackCmd())
	return group
}

func gatewaySettingsForCmd(cmd *cobra.Command) (config.GatewaysConfig, error) {
	if path, _ := cmd.Flags().GetString("config"); path != "" {
		cfg, err := config.Load("", path, nil)
		if err != nil {
			return config.GatewaysConfig{}, errors.New("cannot read the selected configuration. Check the YAML and permissions, then retry")
		}
		return cfg.AI.Gateways, nil
	}
	state, err := loadStateForCmd(cmd)
	if err != nil {
		return config.GatewaysConfig{}, errors.New("cannot read dotfiles config.yaml. Check the YAML and permissions, then retry")
	}
	return state.AI.Gateways, nil
}

func runAIGateway(cmd *cobra.Command, _ []string) error {
	home := homeFromCmd(cmd)
	if !filepath.IsAbs(home) {
		return errors.New("gateway home must be absolute. Supply an absolute --home path")
	}
	action := cmd.Name()
	m := aigateway.New(home, runtime.GOOS, homeOverrideFrom(cmd) != "")
	requested, _ := cmd.Flags().GetString("gateway")
	var (
		name     string
		entry    config.GatewayConfig
		err      error
		settings config.GatewaysConfig
	)
	switch action {
	case "start", "stop", "restart", "logs":
		name, err = m.EnrolledGateway(requested)
	default:
		settings, err = gatewaySettingsForCmd(cmd)
		if err == nil {
			resolve := m.ResolveGateway
			if action == "setup" || action == "install" {
				resolve = m.ResolveServiceGateway
			}
			var target aigateway.Target
			target, err = resolve(settings, requested)
			name, entry = target.Name, target.Entry
		}
	}
	if err != nil {
		return err
	}
	p := printerFrom(cmd)
	listen, _ := cmd.Flags().GetString("listen")
	version, _ := cmd.Flags().GetString("version")
	if cmd.Flags().Changed("listen") && listen == "" {
		return errors.New("gateway bind address is empty. Pass --listen with an IPv4 or IPv6 address")
	}
	if cmd.Flags().Changed("version") {
		if err := aigateway.ValidateVersion(version); err != nil {
			return err
		}
	}
	if dry, _ := cmd.Flags().GetBool("dry-run"); dry && action != "status" && action != "logs" {
		if action == "setup" {
			if err := m.ValidateSetup(name, listen); err != nil {
				return err
			}
		}
		if action == "setup" || action == "install" {
			if version == "" {
				version = entry.Version
			}
			allowDowngrade, _ := cmd.Flags().GetBool("allow-downgrade")
			var downgrade bool
			if action == "install" {
				downgrade, err = m.PreviewInstall(cmd.Context(), name, version, allowDowngrade)
			} else {
				downgrade, err = m.PreviewVersionTransition(cmd.Context(), version, allowDowngrade)
			}
			if err != nil {
				return err
			}
			if downgrade {
				p.Line("Dry run. Would downgrade OmniRoute to %s for gateway %s.", version, name)
				return nil
			}
		}
		p.Line("Dry run. Would %s gateway %s.", action, name)
		return nil
	}
	ctx := cmd.Context()
	switch action {
	case "status":
		report, err := m.Status(ctx, name, entry)
		if err != nil {
			return err
		}
		// The snapshot that resolved the target, never a second read.
		input := gatewayDoctorInput(cmd, settings)
		input.Status = &report
		report.Checks = m.Checks(ctx, aigateway.Target{Name: name, Entry: entry}, input)
		if report.Checks == nil {
			report.Checks = []aigateway.Finding{}
		}
		if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
		}
		printGatewayStatus(p, report)
	case "setup":
		downgrade, _ := cmd.Flags().GetBool("allow-downgrade")
		note, err := m.SetupWithEndpoint(ctx, settings, aigateway.Target{Name: name, Entry: entry}, listen, downgrade)
		if note != "" {
			p.Line("%s", note)
		}
		if err != nil {
			return err
		}
		p.Line("Gateway %s is enrolled and healthy.", name)
	case "install":
		downgrade, _ := cmd.Flags().GetBool("allow-downgrade")
		result, err := m.Install(ctx, name, entry, version, downgrade)
		if result.Detail != "" {
			p.Line("%s", result.Detail)
		}
		if err != nil {
			return err
		}
		p.Line("OmniRoute %s (%s).", result.Installed, result.Status)
	case "logs":
		events, sources, err := m.Logs(name)
		if err != nil {
			return err
		}
		for _, event := range events {
			p.Line("%s  %s  %s  exit %d", event.Time.Format(time.RFC3339), event.Action, event.State, event.ExitStatus)
		}
		if len(events) == 0 {
			p.Line("No gateway lifecycle events recorded.")
		}
		for _, source := range sources {
			if filepath.IsAbs(source) {
				source = "tail -n 100 " + shellQuote(source)
			}
			p.Line("Raw logs: %s", modelCell(source))
		}
	default:
		if err := m.Control(ctx, name, action); err != nil {
			return err
		}
		p.Line("Gateway %s service action %s completed.", name, action)
	}
	return nil
}

func addAIGatewayRouteCmds(group *cobra.Command) {
	routes := &cobra.Command{Use: "routes", Short: "List gateway nodes, combos and listed models", Example: "dot ai gateway routes --json", Args: cobra.NoArgs, RunE: runAIGatewayRoutes}
	routes.Flags().Bool("json", false, "emit a dot.ai.gateway.routes/v1 report")
	node := &cobra.Command{Use: "node", Short: "Change a gateway provider node", Example: "dot ai gateway node set-url gpu1 http://10.0.0.5:8000/v1 --dry-run", RunE: runAIGroupHelp}
	setURL := &cobra.Command{Use: "set-url <node> <url>", Short: "Point a node at a new base URL", Example: "dot ai gateway node set-url gpu1 http://10.0.0.5:8000/v1", Args: cobra.ExactArgs(2), RunE: runAIGatewayWrite}
	node.AddCommand(setURL)
	combo := &cobra.Command{Use: "combo", Short: "Change a gateway combo", Example: "dot ai gateway combo set coding gpu1/qwen3 gpu2/qwen3", RunE: runAIGroupHelp}
	comboSet := &cobra.Command{Use: "set <combo> <target>...", Short: "Replace a combo's ordered targets", Example: "dot ai gateway combo set coding gpu2/qwen3 gpu1/qwen3 --dry-run", Args: cobra.MinimumNArgs(2), RunE: runAIGatewayWrite}
	combo.AddCommand(comboSet)
	model := &cobra.Command{Use: "model", Short: "Change gateway models", Example: "dot ai gateway model add gpu1 qwen3-coder --context 131072", RunE: runAIGroupHelp}
	modelAdd := &cobra.Command{Use: "add <node> <model-id>", Short: "Add a manual model to a node", Example: "dot ai gateway model add gpu1 qwen3-coder --context 131072", Args: cobra.ExactArgs(2), RunE: runAIGatewayWrite}
	modelAdd.Flags().Int("context", 0, "context window in tokens")
	model.AddCommand(modelAdd)
	for _, c := range []*cobra.Command{setURL, comboSet, modelAdd} {
		c.Flags().Bool("dry-run", false, "show the change without applying it")
		c.Flags().Bool("json", false, "emit the write result as JSON")
	}
	doctor := &cobra.Command{Use: "doctor", Short: "Check gateway routes, bridges and agent configs",
		Long: `Check gateway connections, bridges and agent configs.

Doctor shows each connection's stored status and last test time. A failing
or inactive connection fails doctor even if a combo can use another one.

For a fresh text chat request, doctor checks the first target of a priority
combo. On the pinned release with hiddenMembers, doctor follows composite
tiers only if the fallback chain covers every tier and step exactly once.
It then skips steps marked hidden for chat.

In flatten mode doctor can follow one level of nested priority combos
on that release. Both combos must list hiddenMembers and have no tiers.
Each child contributes its own visible model steps. A hidden reference,
execute mode or deeper nesting leaves the verdict undetermined.

On that release with hiddenMembers, a connectionId pin or a nonempty
allowedConnectionIds list limits the first visible step to those connections.
The combo passes this check if at least one allowed connection exists under
the target provider and is neither failing nor inactive. Connections outside
the restriction cannot satisfy it. With both restrictions set, or with a
restriction on another release or without hiddenMembers, the verdict is
undetermined.

An unrestricted first step fails if its provider has no connections or any
connection is failing or inactive. Unsupported shapes are undetermined and
do not fail doctor.

By default doctor sends no writes. With --test it first tests every active
connection and OmniRoute stores each result. Only --test reports a test
as passed or failed.`,
		Example: "dot ai gateway doctor\n  dot ai gateway doctor --test", Args: cobra.NoArgs, RunE: runAIGatewayDoctor}
	doctor.Flags().Bool("json", false, "emit the findings as JSON")
	doctor.Flags().Bool("test", false, "first run a connection test on every active connection; OmniRoute writes each test result on the gateway, and a test can change routing (a failure can start a cooldown, a pass can clear one)")
	group.AddCommand(routes, node, combo, model, doctor)
}

func gatewayTargetForCmd(cmd *cobra.Command) (*aigateway.Manager, aigateway.Target, config.GatewaysConfig, error) {
	home := homeFromCmd(cmd)
	if !filepath.IsAbs(home) {
		return nil, aigateway.Target{}, config.GatewaysConfig{}, errors.New("gateway home must be absolute. Supply an absolute --home path")
	}
	settings, err := gatewaySettingsForCmd(cmd)
	if err != nil {
		return nil, aigateway.Target{}, settings, err
	}
	requested, _ := cmd.Flags().GetString("gateway")
	m := aigateway.New(home, runtime.GOOS, homeOverrideFrom(cmd) != "")
	target, err := m.ResolveGateway(settings, requested)
	if err != nil {
		return nil, aigateway.Target{}, settings, err
	}
	return m, target, settings, nil
}

func runAIGatewayRoutes(cmd *cobra.Command, _ []string) error {
	m, target, _, err := gatewayTargetForCmd(cmd)
	if err != nil {
		return err
	}
	routes, err := m.Routes(cmd.Context(), target)
	if err != nil {
		return err
	}
	// Reporting such a node as inactive would state a routing fact the
	// gateway did not give; doctor names the same rows as unknown.
	if ids := routes.UnknownActivation(); len(ids) > 0 {
		return fmt.Errorf("gateway %s returned connections with a non-boolean isActive for node %s, so whether it routes is unknown. Check the connections in OmniRoute, then rerun this command; dot ai gateway doctor lists the rows", target.Name, strings.Join(ids, ", "))
	}
	if names := routes.UnknownProviders(); len(names) > 0 {
		return fmt.Errorf("gateway %s returned a non-boolean isActive for provider connection %s, so whether it routes is unknown. Check the connections in OmniRoute, then rerun this command", target.Name, modelCell(strings.Join(names, ", ")))
	}
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(routes)
	}
	p := printerFrom(cmd)
	p.Line("Gateway %s", routes.Gateway)
	p.Line("Nodes:")
	for _, n := range routes.Nodes {
		active := "active"
		if !n.Active {
			active = "inactive"
		}
		tested := "unknown"
		if n.LastTestedAt != "" {
			tested = n.LastTestedAt
		}
		if n.HealthCheckedAt != "" {
			tested += " (a health check ran after that test)"
		}
		p.Line("  %s  prefix %s  %s  %s  status %s, last tested %s", n.ID, modelCell(n.Prefix), modelCell(n.BaseURL), active, modelCell(n.LastTest), tested)
	}
	if len(routes.Providers) > 0 {
		p.Line("Providers:")
	}
	for _, c := range routes.Providers {
		active, key, tested := "inactive", "no key", "unknown"
		if c.Active {
			active = "active"
		}
		if c.KeyPresent {
			key = "key present"
		}
		if c.LastTestedAt != "" {
			tested = c.LastTestedAt
		}
		p.Line("  %s  %s  %s  %s  %s  status %s, last tested %s", modelCell(c.Name), modelCell(c.Provider), modelCell(c.AuthType), active, key, modelCell(c.LastTest), modelCell(tested))
	}
	p.Line("Combos:")
	for _, c := range routes.Combos {
		p.Line("  %s  %s", modelCell(c.Name), modelCell(strings.Join(c.Targets, " > ")))
	}
	p.Line("Listed models (configured catalog, not a live check):")
	for _, id := range routes.Models {
		p.Line("  %s", modelCell(id))
	}
	return nil
}

func runAIGatewayWrite(cmd *cobra.Command, args []string) error {
	m, target, _, err := gatewayTargetForCmd(cmd)
	if err != nil {
		return err
	}
	dry, _ := cmd.Flags().GetBool("dry-run")
	ctx := cmd.Context()
	var result aigateway.WriteResult
	switch cmd.Name() {
	case "set-url":
		result, err = m.NodeSetURL(ctx, target, args[0], args[1], dry)
	case "set":
		result, err = m.ComboSet(ctx, target, args[0], args[1:], dry)
	case "add":
		window, _ := cmd.Flags().GetInt("context")
		if cmd.Flags().Changed("context") && window <= 0 {
			return errors.New("invalid --context. Pass a positive token count or omit the flag")
		}
		result, err = m.ModelAdd(ctx, target, args[0], args[1], window, dry)
	}
	if err != nil && len(result.Notes) == 0 {
		return err
	}
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
		if encodeErr := json.NewEncoder(cmd.OutOrStdout()).Encode(result); encodeErr != nil {
			return errors.Join(err, encodeErr)
		}
		return err
	}
	p := printerFrom(cmd)
	if dry {
		for _, step := range result.Plan {
			p.Line("Dry run. Would run %s", modelCell(step))
		}
		if len(result.Plan) > 0 {
			p.Line("Applying it follows last writer wins: a gateway edit made just before the write is overwritten.")
		}
		return nil
	}
	if err == nil {
		p.Line("Applied %s. Snapshot: %s", result.Change, result.Snapshot)
	}
	for _, note := range result.Notes {
		p.Warn("%s", modelCell(note))
	}
	if err != nil {
		return err
	}
	if result.Test != "" {
		p.Line("Node test: %s", result.Test)
		if result.Test == "failed" {
			p.Warn("The node test failed. Check the server, or restore from %s", result.Snapshot)
		}
	}
	return nil
}

func gatewayDoctorInput(cmd *cobra.Command, settings config.GatewaysConfig) aigateway.DoctorInput {
	in := aigateway.DoctorInput{Gateways: settings}
	opts, targets, warnings := aiModelInputs(cmd)
	for _, warning := range warnings {
		in.InputErrors = append(in.InputErrors, warning.Error())
	}
	in.AgentsIncomplete = len(warnings) > 0
	for _, t := range targets {
		in.Agents = append(in.Agents, aigateway.AgentRoute{Agent: t.Agent, BaseURL: t.BaseURL, Model: t.Model})
	}
	report, err := aimodels.Inspect(cmd.Context(), targets, opts)
	if err != nil {
		in.InputErrors = append(in.InputErrors, "model state could not be read: "+err.Error())
		return in
	}
	if report.Warning != "" {
		in.InputErrors = append(in.InputErrors, report.Warning)
	}
	labels, err := aimodels.ManageLabels(cmd.Context(), opts, report.Agents, aimodels.LabelEdit{Action: "list"})
	if err != nil {
		// Inspect already reported the same unreadable location map.
		if report.Warning == "" || !strings.Contains(err.Error(), report.Warning) && !strings.Contains(report.Warning, err.Error()) {
			in.InputErrors = append(in.InputErrors, "location map could not be read: "+err.Error())
		}
		return in
	}
	in.UnusedLabels = unusedLabels(labels.Rows)
	return in
}

// unusedLabels lists every location map key #663 marks unused (location
// lookup only; a display name may still be in use), for doctor to show.
func unusedLabels(rows []aimodels.LabelRow) []string {
	var keys []string
	for _, row := range rows {
		if row.Unused {
			keys = append(keys, row.Key)
		}
	}
	return keys
}

// doctorStatus is the status inside doctor --json. Its nil Checks hides the
// report's own list, because findings already states each check once.
type doctorStatus struct {
	aigateway.Report
	Checks []aigateway.Finding `json:"checks,omitempty"`
}

func runAIGatewayDoctor(cmd *cobra.Command, _ []string) error {
	m, target, settings, err := gatewayTargetForCmd(cmd)
	if err != nil {
		return err
	}
	runTests, _ := cmd.Flags().GetBool("test")
	if dry, _ := cmd.Flags().GetBool("dry-run"); dry && runTests {
		return fmt.Errorf("doctor --test writes test results on the gateway, so it cannot run with --dry-run. Drop one of the two flags")
	}
	status, err := m.Status(cmd.Context(), target.Name, target.Entry)
	if err != nil {
		return err
	}
	input := gatewayDoctorInput(cmd, settings)
	input.RunTests, input.Status = runTests, &status
	findings := m.Checks(cmd.Context(), target, input)
	if findings == nil {
		findings = []aigateway.Finding{}
	}
	if bind, ok := m.BindFinding(status); ok {
		findings = append(findings, bind)
	}
	// A gateway that is not serving fails doctor; status stays report-only.
	if status.Health != "healthy" {
		// start and logs act on the enrollment under the inspected home.
		next := "Start it with dot ai gateway start or check dot ai gateway logs, with the same --home as this command, as the account that owns that home"
		if !status.RunsHere {
			// start and logs act on the service enrolled here, not this gateway.
			next = "Check ai.gateways." + target.Name + ".url and the OmniRoute service on the host that runs it"
		}
		findings = append(findings, aigateway.Finding{Check: "health", Subject: target.Name, Detail: "gateway health is " + status.Health + " (service " + status.Service + "). " + next, Fails: true})
	}
	status.Checks = findings
	failed := 0
	for _, f := range findings {
		if f.Fails {
			failed++
		}
	}
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
		if err := json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"schema": "dot.ai.gateway.doctor/v1", "gateway": target.Name, "status": doctorStatus{Report: status}, "findings": findings}); err != nil {
			return err
		}
	} else {
		printGatewayStatus(printerFrom(cmd), status)
	}
	if failed > 0 {
		// Name the same target: dropping --gateway, --config or --home would
		// check a different gateway. --test is not repeated blindly, since a
		// lost test response must be checked in status first.
		return &ExitCodeError{Code: 1, Err: fmt.Errorf("gateway doctor found %d problem(s). Fix the items above, then rerun dot ai gateway doctor with the same --gateway, --config and --home; add --test only after any unknown test outcome is checked in dot ai gateway status", failed)}
	}
	return nil
}

func printGatewayFindings(p *Printer, findings []aigateway.Finding) {
	if len(findings) == 0 {
		p.Line("No gateway route problems found.")
	}
	for _, f := range findings {
		subject := f.Check
		if f.Subject != "" {
			subject += " " + f.Subject
		}
		shownSubject, shownDetail := modelCell(subject), modelCell(f.Detail)
		// Spec #665: a value shown altered says so, so two names that render
		// alike are not taken for one.
		if shownSubject != subject || shownDetail != f.Detail {
			shownDetail += " (shown altered: tabs, line breaks or line separators replaced by spaces)"
		}
		// Only a failing finding is a warning; the rest are report rows.
		if f.Fails {
			p.Warn("%s: %s", shownSubject, shownDetail)
		} else {
			p.Line("%s: %s", shownSubject, shownDetail)
		}
	}
}

func printGatewayStatus(p *Printer, report aigateway.Report) {
	p.KV("Gateway", report.Gateway)
	p.KV("Pinned version", report.Pin)
	p.KV("Installed version", report.Version)
	p.KV("Version status", report.VersionStatus)
	p.KV("Managed binary", fmt.Sprint(report.Managed))
	p.KV("Service", report.Service)
	if report.Listen != "" {
		p.KV("Bind address", report.Listen)
		if runtime.GOOS == "darwin" && report.BindLoopback != nil && !*report.BindLoopback {
			p.Warn("The macOS gateway bind is outside loopback.")
		}
	}
	p.KV("Health", report.Health)
	printGatewayFindings(p, report.Checks)
}

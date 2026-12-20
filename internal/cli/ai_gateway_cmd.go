package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"time"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/aigateway"
	"github.com/STAIxBWLB/dotfiles/internal/config"
)

func newAIGatewayCmd() *cobra.Command {
	group := &cobra.Command{Use: "gateway", Short: "Manage an OmniRoute gateway", Example: "dot ai gateway status", RunE: runAIGroupHelp}
	group.PersistentFlags().String("gateway", "", "gateway name (defaults to ai.gateways.default or the enrolled service)")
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
		name  string
		entry config.GatewayConfig
		err   error
	)
	switch action {
	case "start", "stop", "restart", "logs":
		name, err = m.EnrolledGateway(requested)
	default:
		var settings config.GatewaysConfig
		settings, err = gatewaySettingsForCmd(cmd)
		if err == nil {
			name, entry, err = settings.Resolve(requested)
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
		if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
		}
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
	case "setup":
		downgrade, _ := cmd.Flags().GetBool("allow-downgrade")
		note, err := m.Setup(ctx, name, entry, listen, downgrade)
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

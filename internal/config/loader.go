package config

import (
	"embed"
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

//go:embed profiles/*.yaml
var embeddedProfiles embed.FS

const maxExtendsDepth = 5

// Load resolves a profile by name (or custom path), applies env overrides,
// and attaches system info.
func Load(profileName, customPath string, sysInfo *SystemInfo) (*Config, error) {
	var cfg *Config
	var err error

	if customPath != "" {
		cfg, err = loadFromFile(customPath)
	} else {
		if profileName == "" {
			profileName = "full"
		}
		cfg, err = resolveProfile(profileName, 0)
	}
	if err != nil {
		return nil, err
	}

	cfg.System = sysInfo
	return cfg, nil
}

// AvailableProfiles returns the list of built-in profile names.
func AvailableProfiles() []string {
	return []string{"minimal", "full", "server"}
}

func resolveProfile(name string, depth int) (*Config, error) {
	if depth > maxExtendsDepth {
		return nil, fmt.Errorf("profile extends chain too deep (max %d)", maxExtendsDepth)
	}

	cfg, err := loadEmbeddedProfile(name)
	if err != nil {
		return nil, fmt.Errorf("loading profile %q: %w", name, err)
	}

	if cfg.Extends == "" {
		return cfg, nil
	}

	base, err := resolveProfile(cfg.Extends, depth+1)
	if err != nil {
		return nil, err
	}

	return mergeConfigs(base, cfg), nil
}

func loadEmbeddedProfile(name string) (*Config, error) {
	data, err := embeddedProfiles.ReadFile("profiles/" + name + ".yaml")
	if err != nil {
		return nil, fmt.Errorf("profile %q not found: %w", name, err)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing profile %q: %w", name, err)
	}
	return &cfg, nil
}

func loadFromFile(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config %q: %w", path, err)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing config %q: %w", path, err)
	}
	// Clone drops retired add-on IDs and their pins, as state and profile
	// merges do, so an older file still loads (dotfiles#582).
	cfg.Modules.AI.Tooling = cfg.Modules.AI.Tooling.Clone()
	return &cfg, nil
}

// mergeConfigs overlays child onto base. Non-zero child values win.
func mergeConfigs(base, overlay *Config) *Config {
	merged := *base

	// Packages: keep base, append extra from overlay
	merged.Packages = base.Packages
	if len(overlay.Packages) > 0 {
		merged.Packages = overlay.Packages
	}
	merged.PackagesExtra = append(base.PackagesExtra, overlay.PackagesExtra...)

	// Casks: keep base, overlay replaces if set; extras accumulate.
	merged.Casks = base.Casks
	if len(overlay.Casks) > 0 {
		merged.Casks = overlay.Casks
	}
	merged.CasksExtra = append(base.CasksExtra, overlay.CasksExtra...)

	// Modules: overlay wins per-module if explicitly set
	merged.Modules = mergeModules(base.Modules, overlay.Modules)

	// Watchdog follows the same enable-only rule as module blocks (see
	// mergeModules): a child profile can enable/replace it, not disable it.
	if overlay.Watchdog.Enabled {
		merged.Watchdog = overlay.Watchdog
	}

	// Clear extends (already resolved)
	merged.Extends = ""

	return &merged
}

func mergeModules(base, overlay ModulesConfig) ModulesConfig {
	m := base
	m.AI.Policy = base.AI.Policy.Clone()
	// Profile overlays are enable-only for module blocks: a child profile can
	// replace an enabled module config, but `enabled: false` does not disable a
	// module inherited from the base. Current built-in profiles rely on this
	// simple rule and do not need tri-state override semantics.
	if overlay.Packages.Enabled {
		m.Packages = overlay.Packages
	}
	if overlay.Shell.Enabled {
		m.Shell = overlay.Shell
	}
	if overlay.Node.Enabled {
		m.Node = overlay.Node
	}
	if overlay.Git.Enabled {
		m.Git = overlay.Git
	}
	if overlay.SSH.Enabled {
		m.SSH = overlay.SSH
	}
	if overlay.Terminal.Enabled {
		m.Terminal = overlay.Terminal
	}
	if overlay.Tmux.Enabled {
		m.Tmux = overlay.Tmux
	}
	if overlay.Workspace.Enabled {
		m.Workspace = overlay.Workspace
	}
	if overlay.AI.Enabled || overlay.AI.Tooling != nil || overlay.AI.Policy != nil {
		m.AI = overlay.AI
		m.AI.Tooling = overlay.AI.Tooling.Clone()
		m.AI.Policy = overlay.AI.Policy.Clone()
		if m.AI.Tooling != nil || m.AI.Policy != nil {
			m.AI.Enabled = true
		}
	}
	if overlay.AI.SuiteMinVersion != "" {
		m.AI.SuiteMinVersion = overlay.AI.SuiteMinVersion
	} else {
		m.AI.SuiteMinVersion = base.AI.SuiteMinVersion
	}
	if overlay.Fonts.Enabled {
		m.Fonts = overlay.Fonts
	}
	if overlay.Conda.Enabled {
		m.Conda = overlay.Conda
	}
	if overlay.GPG.Enabled {
		m.GPG = overlay.GPG
	}
	if overlay.Secrets.Enabled {
		m.Secrets = overlay.Secrets
	}
	if overlay.MacApps.Enabled {
		m.MacApps = overlay.MacApps
	}
	if overlay.Container.Enabled {
		m.Container = overlay.Container
	}
	return m
}

// ApplyEnvOverrides applies environment variable overrides to a config.
func ApplyEnvOverrides(cfg *Config) {
	if v := os.Getenv("DOTFILES_NAME"); v != "" {
		cfg.Name = v
	}
	if v := os.Getenv("DOTFILES_EMAIL"); v != "" {
		cfg.Email = v
	}
	// DOTFILES_PROFILE is handled at CLI level, not here.
	if v := os.Getenv("DOTFILES_WORKSPACE_PATH"); v != "" {
		cfg.Modules.Workspace.Path = v
	}
}

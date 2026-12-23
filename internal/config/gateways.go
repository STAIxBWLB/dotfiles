package config

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// GatewaySettings is the portable top-level ai block. Service enrollment
// belongs to host state and cannot be supplied by this YAML.
type GatewaySettings struct {
	Gateways GatewaysConfig `yaml:"gateways,omitempty"`
}

type GatewaysConfig struct {
	Default  string                   `yaml:"default,omitempty"`
	Fallback []string                 `yaml:"fallback,omitempty"`
	Entries  map[string]GatewayConfig `yaml:",inline"`
}

type GatewayConfig struct {
	URL     string   `yaml:"url"`
	AltURLs []string `yaml:"alt_urls,omitempty"`
	// TokenEnv names the environment variable holding a scoped management token.
	TokenEnv string `yaml:"token_env,omitempty"`
	Version  string `yaml:"version"`
	DataDir  string `yaml:"data_dir,omitempty"`
	// AllowHTTP lets dot send the management token over plain HTTP to a
	// non-loopback gateway. Loopback HTTP and HTTPS need no setting.
	AllowHTTP bool `yaml:"allow_http,omitempty"`
	// Providers are the cloud API-key connections dot registers on this
	// gateway, by connection name. They hold a key source, never a key.
	Providers map[string]GatewayProvider `yaml:"providers,omitempty"`
	// OnpremCombos names the combos that must never route to a cloud provider.
	OnpremCombos []string `yaml:"onprem_combos,omitempty"`
}

// GatewayProvider is one cloud API-key provider. Exactly one key source is set.
type GatewayProvider struct {
	Provider    string `yaml:"provider"`
	KeyFile     string `yaml:"key_file,omitempty"`
	KeyKeychain string `yaml:"key_keychain,omitempty"`
	// Location labels the provider in dot ai models, not one connection.
	Location string `yaml:"location,omitempty"`
	// Shared accepts that every client of the gateway may spend the key
	// owner's credits.
	Shared bool `yaml:"shared,omitempty"`
}

// CloudProviders are the provider IDs dot registers. The pinned OmniRoute
// release lists each as an API-key provider.
var CloudProviders = []string{"anthropic", "openai"}

// SubscriptionProviders are the logins dot refuses on every gateway: they
// reuse the OAuth client or web session of a personal subscription.
var SubscriptionProviders = []string{"claude", "codex", "claude-web"}

var gatewayID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
var gatewayVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

func ValidGatewayName(name string) bool {
	return name != "default" && name != "fallback" && gatewayID.MatchString(name)
}

// Resolve selects an entry and validates the fields used by gateway commands.
// Its errors identify fields without echoing config values.
func (g GatewaysConfig) Resolve(name string) (string, GatewayConfig, error) {
	if name == "" {
		name = g.Default
	}
	if !ValidGatewayName(name) {
		return "", GatewayConfig{}, errors.New("gateway selection is missing or invalid. Set ai.gateways.default or pass --gateway with a configured name")
	}
	entry, ok := g.Entries[name]
	if !ok {
		return "", GatewayConfig{}, errors.New("gateway is not configured. Add the entry to ai.gateways or select another with --gateway")
	}
	if err := validateGatewayURL(entry.URL); err != nil {
		return "", GatewayConfig{}, err
	}
	for _, endpoint := range entry.AltURLs {
		if err := ValidateGatewayEndpointURL(endpoint); err != nil {
			return "", GatewayConfig{}, errors.New("invalid gateway alt_urls. Use absolute HTTP(S) URLs ending in /v1 without credentials, query, or fragment")
		}
	}
	if !gatewayVersion.MatchString(entry.Version) {
		return "", GatewayConfig{}, errors.New("invalid gateway version. Pin a stable X.Y.Z release in ai.gateways")
	}
	if entry.TokenEnv != "" && !envName.MatchString(entry.TokenEnv) {
		return "", GatewayConfig{}, errors.New("invalid gateway token_env. Name an environment variable such as OMNIROUTE_LAB_TOKEN")
	}
	if entry.DataDir != "" && (!filepath.IsAbs(entry.DataDir) ||
		strings.TrimSpace(entry.DataDir) != entry.DataDir || strings.ContainsFunc(entry.DataDir, unicode.IsControl)) {
		return "", GatewayConfig{}, errors.New("invalid gateway data_dir. Use an absolute directory or remove the setting")
	}
	if err := validateGatewayProviders(name, entry); err != nil {
		return "", GatewayConfig{}, err
	}
	if err := g.validateProviderLocations(); err != nil {
		return "", GatewayConfig{}, err
	}
	return name, entry, nil
}

var comboNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_/. [\]\-]{1,100}$`)

// ValidOnpremComboName follows comboNameBaseSchema without normalizing input.
func ValidOnpremComboName(name string) bool {
	return comboNamePattern.MatchString(name) && strings.Trim(name, " ") == name
}

// validateGatewayProviders names the failing field and never its value: a
// pasted key could sit in any of them.
func validateGatewayProviders(gateway string, entry GatewayConfig) error {
	for _, combo := range entry.OnpremCombos {
		if !ValidOnpremComboName(combo) {
			return fmt.Errorf("invalid ai.gateways.%s.onprem_combos. Use 1-100 ASCII letters, digits, internal spaces or _ / . - [ ]", gateway)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(entry.Providers)) {
		if !gatewayID.MatchString(name) {
			return fmt.Errorf("invalid entry name under ai.gateways.%s.providers. Use letters, digits, - and _, at most 63 characters", gateway)
		}
		p, field := entry.Providers[name], "ai.gateways."+gateway+".providers."+name
		switch {
		case slices.Contains(SubscriptionProviders, p.Provider):
			return fmt.Errorf("%s.provider names a subscription login (claude, codex or claude-web), which dot refuses on every gateway: it reuses a personal sign-in instead of an API key. Use an API-key provider: %s", field, strings.Join(CloudProviders, " or "))
		case !slices.Contains(CloudProviders, p.Provider):
			return fmt.Errorf("%s.provider is missing or is not a provider dot registers. Set it to %s", field, strings.Join(CloudProviders, " or "))
		case (p.KeyFile == "") == (p.KeyKeychain == ""):
			return fmt.Errorf("%s needs exactly one key source. Set either key_file or key_keychain", field)
		case p.KeyFile != "" && (!plainText(p.KeyFile) || !filepath.IsAbs(p.KeyFile) && !strings.HasPrefix(p.KeyFile, "~/")):
			return fmt.Errorf("invalid %s.key_file. Use an absolute path or one starting with ~/", field)
		case p.KeyKeychain != "" && !plainText(p.KeyKeychain):
			return fmt.Errorf("invalid %s.key_keychain. Use the service name of a generic password, without surrounding spaces or control characters", field)
		case p.Location != "" && !plainText(p.Location):
			return fmt.Errorf("invalid %s.location. Use a label without surrounding spaces or control characters", field)
		}
	}
	return nil
}

func plainText(value string) bool {
	return value != "" && strings.TrimSpace(value) == value && !strings.ContainsFunc(value, unicode.IsControl)
}

// validateProviderLocations covers every gateway: the location map is keyed
// by provider alone, so two labels for one provider cannot both hold.
func (g GatewaysConfig) validateProviderLocations() error {
	type labeled struct{ entry, location string }
	first := map[string]labeled{}
	for _, gateway := range slices.Sorted(maps.Keys(g.Entries)) {
		if !ValidGatewayName(gateway) {
			continue
		}
		providers := g.Entries[gateway].Providers
		for _, name := range slices.Sorted(maps.Keys(providers)) {
			p := providers[name]
			if p.Location == "" || !gatewayID.MatchString(name) {
				continue
			}
			field := "ai.gateways." + gateway + ".providers." + name
			prior, seen := first[p.Provider]
			if !seen {
				first[p.Provider] = labeled{field, p.Location}
			} else if prior.location != p.Location {
				return fmt.Errorf("%s and %s name one provider with different location values, and the location map holds one label per provider. Use the same location in both or remove one", prior.entry, field)
			}
		}
	}
	return nil
}

func validateGatewayURL(value string) error {
	base, err := url.Parse(value)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Hostname() == "" ||
		base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" || strings.Contains(value, "#") {
		return errors.New("invalid gateway url. Set an absolute HTTP(S) base URL without credentials, query, or fragment")
	}
	if base.Port() != "" {
		port, err := strconv.ParseUint(base.Port(), 10, 16)
		if err != nil || port == 0 {
			return errors.New("invalid gateway url port. Set a port from 1 to 65535")
		}
	}
	return nil
}

// ValidateGatewayEndpointURL also enforces the published /v1 contract.
func ValidateGatewayEndpointURL(value string) error {
	if err := validateGatewayURL(value); err != nil {
		return err
	}
	if !strings.HasSuffix(value, "/v1") {
		return errors.New("gateway endpoint URL must end in /v1. Update ai.gateways and retry")
	}
	return nil
}

// Validate checks an entire block before dot saves portable user state.
func (g GatewaysConfig) Validate() error {
	if g.Default != "" {
		if _, _, err := g.Resolve(g.Default); err != nil {
			return err
		}
	}
	for name := range g.Entries {
		if name == "" {
			return errors.New("empty gateway name. Give every entry in ai.gateways a name")
		}
		if _, _, err := g.Resolve(name); err != nil {
			return err
		}
	}
	for _, name := range g.Fallback {
		if _, ok := g.Entries[name]; !ok || !ValidGatewayName(name) {
			return errors.New("invalid gateway fallback. List configured gateway names in ai.gateways.fallback")
		}
	}
	return nil
}

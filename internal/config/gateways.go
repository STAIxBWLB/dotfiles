package config

import (
	"errors"
	"net/url"
	"path/filepath"
	"regexp"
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
}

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
	return name, entry, nil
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

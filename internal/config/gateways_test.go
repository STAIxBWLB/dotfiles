package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestGatewaySettingsRoundTripLeavesEnrollmentOut(t *testing.T) {
	home := t.TempDir()
	path := StatePathForHome(home)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	const yaml = `ai:
  gateways:
    default: lab
    fallback: [lab]
    lab:
      url: http://127.0.0.1:20128/v1
      alt_urls: [https://alt.example/v1]
      version: 3.8.53
      token_env: OMNIROUTE_LAB_TOKEN
      runs_here: true
`
	if err := os.WriteFile(path, []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}
	state, err := LoadStateForHome(home)
	if err != nil {
		t.Fatal(err)
	}
	name, entry, err := state.AI.Gateways.Resolve("")
	if err != nil || name != "lab" || entry.TokenEnv != "OMNIROUTE_LAB_TOKEN" || entry.Version != "3.8.53" {
		t.Fatalf("gateway selection: %q %+v %v", name, entry, err)
	}
	if !slices.Equal(entry.AltURLs, []string{"https://alt.example/v1"}) || !slices.Equal(state.AI.Gateways.Fallback, []string{"lab"}) {
		t.Fatalf("candidate settings did not load: %+v", state.AI.Gateways)
	}
	if err := SaveStateForHome(home, state); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(saved), "runs_here") || !strings.Contains(string(saved), "http://127.0.0.1:20128/v1") {
		t.Fatalf("incorrect portable gateway state: %s, %v", saved, err)
	}
	if !strings.Contains(string(saved), "fallback:") || !strings.Contains(string(saved), "https://alt.example/v1") {
		t.Fatalf("candidate settings did not survive save: %s", saved)
	}
}

func TestGatewaySettingsRefuseURLSecrets(t *testing.T) {
	for _, endpoint := range []string{"https://sample:private@example.invalid/v1", "https://example.invalid/v1?token=private"} {
		cfg := GatewaysConfig{Entries: map[string]GatewayConfig{"lab": {Version: "3.8.53", URL: endpoint}}}
		_, _, err := cfg.Resolve("lab")
		if err == nil || strings.Contains(err.Error(), "private") {
			t.Fatalf("unsafe gateway URL: %v", err)
		}
	}
}

func TestGatewayCandidateValidation(t *testing.T) {
	for _, endpoint := range []string{"https://alt.example/", "https://key:private@alt.example/v1", "https://alt.example/v1?token=private", "file:///tmp/v1"} {
		cfg := GatewaysConfig{Entries: map[string]GatewayConfig{
			"lab": {Version: "3.8.53", URL: "https://lab.example/v1", AltURLs: []string{endpoint}},
		}}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "alt_urls") || strings.Contains(err.Error(), "private") {
			t.Errorf("unsafe alternate URL error: %v", err)
		}
	}
	cfg := GatewaysConfig{Fallback: []string{"missing"}, Entries: map[string]GatewayConfig{
		"lab": {Version: "3.8.53", URL: "https://lab.example/v1"},
	}}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "fallback") {
		t.Fatalf("unknown fallback accepted: %v", err)
	}
}

func providerConfig(p GatewayProvider) GatewaysConfig {
	return GatewaysConfig{Entries: map[string]GatewayConfig{"lab": {Version: "3.8.55", URL: "http://127.0.0.1:20128/v1", Providers: map[string]GatewayProvider{"credits": p}}}}
}

func TestGatewayProviderValidation(t *testing.T) {
	const secret = "sk-pasted-secret"
	for name, tc := range map[string]struct {
		p    GatewayProvider
		want string
	}{
		"claude":         {GatewayProvider{Provider: "claude", KeyFile: "/k"}, "subscription login"},
		"codex":          {GatewayProvider{Provider: "codex", KeyFile: "/k"}, "subscription login"},
		"claude-web":     {GatewayProvider{Provider: "claude-web", KeyFile: "/k"}, "subscription login"},
		"off allowlist":  {GatewayProvider{Provider: secret, KeyFile: "/k"}, "credits.provider"},
		"no source":      {GatewayProvider{Provider: "openai"}, "exactly one key source"},
		"two sources":    {GatewayProvider{Provider: "openai", KeyFile: "/k", KeyKeychain: secret}, "exactly one key source"},
		"key as a path":  {GatewayProvider{Provider: "openai", KeyFile: secret}, "credits.key_file"},
		"spaced service": {GatewayProvider{Provider: "openai", KeyKeychain: secret + " "}, "credits.key_keychain"},
		"location":       {GatewayProvider{Provider: "openai", KeyFile: "/k", Location: secret + "\n"}, "credits.location"},
	} {
		_, _, err := providerConfig(tc.p).Resolve("lab")
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: want a refusal naming %q without the value: %v", name, tc.want, err)
		}
	}
	for _, p := range []GatewayProvider{{Provider: "anthropic", KeyFile: "~/.secrets/a.key", Location: "Credits"}, {Provider: "openai", KeyKeychain: "svc", Shared: true}} {
		if _, _, err := providerConfig(p).Resolve("lab"); err != nil {
			t.Errorf("valid provider refused: %v", err)
		}
	}
	cfg := providerConfig(GatewayProvider{Provider: "openai", KeyFile: "/k"})
	entry := cfg.Entries["lab"]
	entry.OnpremCombos = []string{" "}
	cfg.Entries["lab"] = entry
	if _, _, err := cfg.Resolve("lab"); err == nil || !strings.Contains(err.Error(), "onprem_combos") {
		t.Errorf("a blank combo name must be refused: %v", err)
	}
}

func TestGatewayProviderLocationsAgree(t *testing.T) {
	entry := func(p map[string]GatewayProvider) GatewayConfig {
		return GatewayConfig{Version: "3.8.55", URL: "http://127.0.0.1:20128/v1", Providers: p}
	}
	at := func(location string) GatewayProvider {
		return GatewayProvider{Provider: "openai", KeyFile: "/k", Location: location}
	}
	for name, tc := range map[string]struct {
		entries map[string]GatewayConfig
		both    []string
	}{
		"one gateway":  {map[string]GatewayConfig{"lab": entry(map[string]GatewayProvider{"a": at("X"), "b": at("Y")})}, []string{"lab.providers.a", "lab.providers.b"}},
		"two gateways": {map[string]GatewayConfig{"lab": entry(map[string]GatewayProvider{"a": at("X")}), "home": entry(map[string]GatewayProvider{"b": at("Y")})}, []string{"lab.providers.a", "home.providers.b"}},
		"no location":  {map[string]GatewayConfig{"lab": entry(map[string]GatewayProvider{"a": at("X"), "b": at("")})}, nil},
		"same label":   {map[string]GatewayConfig{"lab": entry(map[string]GatewayProvider{"a": at("X"), "b": at("X")})}, nil},
	} {
		_, _, err := GatewaysConfig{Entries: tc.entries}.Resolve("lab")
		if (err != nil) != (tc.both != nil) {
			t.Errorf("%s: unexpected result: %v", name, err)
		}
		for _, field := range tc.both {
			if err != nil && !strings.Contains(err.Error(), field) {
				t.Errorf("%s: both entries must be named: %v", name, err)
			}
		}
	}
}

func TestOnpremComboName(t *testing.T) {
	for _, name := range []string{"", " a", "a ", "a:b", "a+b", "a\tb", "é", strings.Repeat("a", 101)} {
		if ValidOnpremComboName(name) {
			t.Errorf("accepted %q", name)
		}
	}
	for _, name := range []string{"A_1/b.c- [d]", strings.Repeat("x", 100)} {
		if !ValidOnpremComboName(name) {
			t.Errorf("refused %q", name)
		}
	}
}

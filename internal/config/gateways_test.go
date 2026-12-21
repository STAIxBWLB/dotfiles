package config

import (
	"os"
	"path/filepath"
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
    lab:
      url: http://127.0.0.1:20128/v1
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
	if err := SaveStateForHome(home, state); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(saved), "runs_here") || !strings.Contains(string(saved), "http://127.0.0.1:20128/v1") {
		t.Fatalf("incorrect portable gateway state: %s, %v", saved, err)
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

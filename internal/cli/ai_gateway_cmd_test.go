package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAIGatewayCLIUsesFixtureConfigWithoutActivation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DOTFILES_HOME", home)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	path := filepath.Join(home, ".config", "dotfiles", "config.yaml")
	writeCLITestFile(t, path, `ai:
  gateways:
    default: lab
    lab:
      url: http://127.0.0.1:20128/v1
      version: 3.8.53
      runs_here: true
`)
	run := func(code int, args ...string) string {
		t.Helper()
		out, diag, err := runDotForTest(append([]string{"ai", "gateway"}, args...)...)
		if ErrorExitCode(err) != code {
			t.Fatalf("%v exit %d (want %d): %v", args, ErrorExitCode(err), code, err)
		}
		if err != nil {
			return out + diag + err.Error()
		}
		return out + diag
	}
	var row struct {
		Schema   string `json:"schema"`
		Gateway  string `json:"gateway"`
		Pin      string `json:"pin"`
		RunsHere bool   `json:"runs_here"`
		Service  string `json:"service"`
	}
	out := run(0, "status", "--json")
	if err := json.Unmarshal([]byte(out), &row); err != nil || row.Schema != "dot.ai.gateway.status/v1" ||
		row.Gateway != "lab" || row.Pin != "3.8.53" || row.RunsHere || row.Service != "not-enrolled" {
		t.Fatalf("unexpected status: %s, %v", out, err)
	}
	if out := run(0, "setup", "--dry-run"); !strings.Contains(out, "Would setup gateway lab") {
		t.Fatalf("unexpected setup preview: %s", out)
	}
	if out := run(1, "setup"); !strings.Contains(out, "current user's home") {
		t.Fatalf("unexpected alternate home refusal: %s", out)
	}
	if _, err := os.Stat(filepath.Join(home, ".local")); !os.IsNotExist(err) {
		t.Fatalf("status or setup preview wrote state: %v", err)
	}
	writeCLITestFile(t, path, `ai:
  gateways:
    default: lab
    lab:
      url: https://user:fixture-private-token@localhost/v1
      version: 3.8.53
`)
	if out := run(1, "status", "--json"); strings.Contains(out, "fixture-private-token") {
		t.Fatal("status exposed credentials from invalid configuration")
	}
}

package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestAIGatewayCLIUsesFixtureConfigWithoutActivation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DOTFILES_HOME", home)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	path := filepath.Join(home, ".config", "dotfiles", "config.yaml")
	server := gatewayHealthFixture(t)
	writeCLITestFile(t, path, fmt.Sprintf(`ai:
  gateways:
    default: lab
    lab:
      url: %s/v1
      version: 3.8.53
      runs_here: true
`, server.URL))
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
	if out := run(0, "setup", "--listen", "127.0.0.1", "--dry-run"); !strings.Contains(out, "Would setup gateway lab") {
		t.Fatalf("unexpected setup preview: %s", out)
	}
	for _, args := range [][]string{
		{"setup", "--listen", "bad", "--dry-run"},
		{"setup", "--listen=", "--dry-run"},
		{"install", "--version", "bad", "--dry-run"},
		{"install", "--version=", "--dry-run"},
	} {
		if out := run(1, args...); strings.Contains(out, "Dry run") {
			t.Fatalf("invalid preview succeeded: %v", args)
		}
	}
	if runtime.GOOS == "linux" {
		run(1, "setup", "--dry-run")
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

func gatewayHealthFixture(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/monitoring/health" || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected gateway probe: %s %s", r.Method, r.URL.Path)
		}
		fmt.Fprint(w, `{"status":"healthy"}`)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestAIGatewayLifecycleUsesHostStateAfterConfigRemoval(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DOTFILES_HOME", home)
	t.Setenv("PATH", t.TempDir())
	writeCLITestFile(t, filepath.Join(home, ".local", "share", "dotfiles", "ai", "gateway", "state.json"),
		`{"gateway":"former","runs_here":true,"listen":"127.0.0.1","port":"20128","events":[{"time":"2026-12-20T12:00:00Z","action":"setup","state":"running","exit_status":0}]}`)
	out, diag, err := runDotForTest("ai", "gateway", "logs")
	if err != nil || !strings.Contains(out, "setup") || !strings.Contains(out, "Raw logs") {
		t.Fatalf("logs did not use local enrollment: %v, %s, %s", err, out, diag)
	}
	writeCLITestFile(t, filepath.Join(home, ".config", "dotfiles", "config.yaml"), "ai: [invalid")
	out, diag, err = runDotForTest("ai", "gateway", "stop", "--gateway", "former", "--dry-run")
	if err != nil || !strings.Contains(out, "Would stop gateway former") {
		t.Fatalf("stop preview did not use local enrollment: %v, %s, %s", err, out, diag)
	}
}

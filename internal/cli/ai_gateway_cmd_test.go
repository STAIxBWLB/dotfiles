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

func TestAIGatewayRoutesAndDoctorUseManagementHTTP(t *testing.T) {
	home := t.TempDir()
	bin := t.TempDir()
	t.Setenv("DOTFILES_HOME", home)
	t.Setenv("PATH", bin+":/bin:/usr/bin")
	for _, name := range []string{"JCODE_HOME", "QWEN_HOME", "PI_CODING_AGENT_DIR", "OPENCODE_CONFIG_DIR", "XDG_CONFIG_HOME"} {
		t.Setenv(name, "")
	}
	url := installFakeGateway(t, bin)
	writeCLITestFile(t, filepath.Join(home, ".config", "dotfiles", "config.yaml"), `ai:
  gateways:
    default: lab
    lab:
      url: `+url+`/v1
      token_env: OMNIROUTE_LAB_TOKEN
      version: 3.8.53
`)
	out, _, err := runDotForTest("ai", "gateway", "routes", "--json")
	var routes struct {
		Schema string `json:"schema"`
		Combos []struct {
			Targets []string `json:"targets"`
		} `json:"combos"`
	}
	if err != nil || json.Unmarshal([]byte(out), &routes) != nil || routes.Schema != "dot.ai.gateway.routes/v1" || len(routes.Combos) != 1 {
		t.Fatalf("routes: %v %s", err, out)
	}
	if out, diag, err := runDotForTest("ai", "gateway", "doctor"); err != nil {
		t.Fatalf("clean doctor failed: %v %s %s", err, out, diag)
	}
	writeCLITestFile(t, filepath.Join(bin, "settings.json"), `{"modalityBridgeVisionEnabled":true,"modalityBridgeAudioEnabled":false}`)
	out, diag, err := runDotForTest("ai", "gateway", "doctor")
	if ErrorExitCode(err) != 1 || !strings.Contains(out+diag, "vision") {
		t.Fatalf("doctor must exit 1 on an enabled bridge: %v %s %s", err, out, diag)
	}
	if out, _, err := runDotForTest("ai", "gateway", "status", "--json"); err != nil || !strings.Contains(out, `"checks"`) {
		t.Fatalf("status must report checks and exit 0: %v %s", err, out)
	}
	if _, err := os.Stat(filepath.Join(home, ".local")); !os.IsNotExist(err) {
		t.Fatalf("read-only commands wrote state: %v", err)
	}
	writeCLITestFile(t, filepath.Join(bin, "settings.json"), `{"modalityBridgeVisionEnabled":false,"modalityBridgeAudioEnabled":false}`)
	writeCLITestFile(t, filepath.Join(bin, "unhealthy"), "")
	if out, diag, err := runDotForTest("ai", "gateway", "doctor"); ErrorExitCode(err) != 1 || !strings.Contains(out+diag, "ai.gateways.lab.url") || strings.Contains(out+diag, "dot ai gateway start") {
		t.Fatalf("doctor must exit 1 on an unhealthy gateway: %v %s %s", err, out, diag)
	}
	if _, _, err := runDotForTest("ai", "gateway", "status"); err != nil {
		t.Fatalf("status stays report-only: %v", err)
	}
	os.Remove(filepath.Join(bin, "unhealthy"))
	writeCLITestFile(t, filepath.Join(bin, "fail-test"), "")
	if out, diag, err := runDotForTest("ai", "gateway", "doctor"); ErrorExitCode(err) != 1 || !strings.Contains(out+diag, "coding") {
		t.Fatalf("doctor must exit 1 with the combo finding on a stored failed test: %v %s %s", err, out, diag)
	}
	if data, err := os.ReadFile(filepath.Join(bin, "writes.log")); err == nil {
		t.Fatalf("doctor and status must send no write to the gateway: %s", data)
	}
	os.Remove(filepath.Join(bin, "writes.log"))
	if _, _, err := runDotForTest("ai", "gateway", "doctor", "--test", "--dry-run"); err == nil {
		t.Fatal("doctor --test --dry-run must be refused")
	}
	if _, err := os.Stat(filepath.Join(bin, "writes.log")); err == nil {
		t.Fatal("a refused doctor --test --dry-run sent a write")
	}
	writeCLITestFile(t, filepath.Join(bin, "scope-refused"), "")
	os.Remove(filepath.Join(bin, "fail-test"))
	if _, _, err := runDotForTest("ai", "gateway", "doctor", "--test"); ErrorExitCode(err) != 1 {
		t.Fatalf("doctor --test must exit 1 on a refused scope check: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(bin, "writes.log")); err == nil {
		t.Fatalf("a refused scope check must send no test: %s", data)
	}
	os.Remove(filepath.Join(bin, "scope-refused"))
	runDotForTest("ai", "gateway", "doctor", "--test")
	if data, _ := os.ReadFile(filepath.Join(bin, "writes.log")); !strings.Contains(string(data), "POST /api/providers/conn1/test") {
		t.Fatalf("doctor --test must run the connection test: %s", data)
	}
}

// installFakeGateway serves the management routes from an httptest server
// and puts an omniroute in bin that fails when called, proving the route
// commands never run the CLI. settings.json in bin holds the bridge flags.
func installFakeGateway(t *testing.T, bin string) string {
	t.Helper()
	t.Setenv("OMNIROUTE_LAB_TOKEN", "oma_fixture-route-token")
	writeCLITestFile(t, filepath.Join(bin, "omniroute"), "#!/bin/sh\n# status reads the version, an informational call that writes nothing\ntest \"$1\" = --version && { echo 3.8.53; exit 0; }\ntouch \"$(dirname \"$0\")/cli-called\"\nexit 99\n")
	if err := os.Chmod(filepath.Join(bin, "omniroute"), 0700); err != nil {
		t.Fatal(err)
	}
	writeCLITestFile(t, filepath.Join(bin, "settings.json"), `{"modalityBridgeVisionEnabled":false,"modalityBridgeAudioEnabled":false}`)
	node := `{"id":"gpu1","name":"GPU 1","prefix":"g1","baseUrl":"http://10.0.0.1:8000/v1"}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/monitoring/health" {
			if _, err := os.Stat(filepath.Join(bin, "unhealthy")); err == nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, `{"status":"healthy"}`)
			return
		}
		if r.Method != http.MethodGet {
			f, _ := os.OpenFile(filepath.Join(bin, "writes.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
			fmt.Fprintf(f, "%s %s\n", r.Method, r.URL.Path)
			f.Close()
		}
		if r.Header.Get("Authorization") != "Bearer oma_fixture-route-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/provider-nodes":
			fmt.Fprintf(w, `{"nodes":[%s],"total":1}`, node)
		case "/api/providers":
			// fail-test stores a failed last test result, as OmniRoute does.
			status := "active"
			if _, err := os.Stat(filepath.Join(bin, "fail-test")); err == nil {
				status = "error"
			}
			fmt.Fprintf(w, `{"connections":[{"id":"conn1","provider":"gpu1","isActive":true,"testStatus":%q,"lastTested":"2026-12-20T10:00:00Z"}]}`, status)
		case "/api/providers/conn1/test":
			if _, err := os.Stat(filepath.Join(bin, "fail-test")); err == nil {
				fmt.Fprint(w, `{"valid":false,"error":"connection refused"}`)
			} else {
				fmt.Fprint(w, `{"valid":true}`)
			}
		case "/api/combos":
			fmt.Fprint(w, `{"combos":[{"id":"c1","name":"coding","models":["g1/qwen"]}]}`)
		case "/api/models":
			fmt.Fprint(w, `{"models":[{"provider":"gpu1","model":"qwen","fullModel":"gpu1/qwen","available":true}]}`)
		case "/api/provider-models":
			fmt.Fprint(w, `{"models":[]}`)
		case "/api/cli/tokens":
			if _, err := os.Stat(filepath.Join(bin, "scope-refused")); err == nil {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			fmt.Fprint(w, `{"tokens":[]}`)
		case "/api/settings":
			data, _ := os.ReadFile(filepath.Join(bin, "settings.json"))
			w.Write(data)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(func() {
		server.Close()
		if _, err := os.Stat(filepath.Join(bin, "cli-called")); err == nil {
			t.Error("a gateway route command ran omniroute")
		}
	})
	return server.URL
}

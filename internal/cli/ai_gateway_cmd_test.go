package cli

import (
	"encoding/json"
	"fmt"
	"github.com/STAIxBWLB/dotfiles/internal/aimodels"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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

func TestAIGatewayDowngradePreview(t *testing.T) {
	home, fakeBin := t.TempDir(), t.TempDir()
	t.Setenv("DOTFILES_HOME", home)
	t.Setenv("HOME", home)
	t.Setenv("PATH", fakeBin)
	t.Setenv("XDG_CONFIG_HOME", "")
	fake := filepath.Join(fakeBin, "omniroute")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\n[ \"$#\" -eq 1 ] && [ \"$1\" = --version ] || exit 9\nprintf '3.8.55\\n'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	writeCLITestFile(t, filepath.Join(home, ".config/dotfiles/config.yaml"), `ai:
  gateways:
    default: lab
    lab:
      url: https://gateway.example/v1
      version: 3.8.54
`)
	before := treeOf(t, home)
	install := []string{"ai", "gateway", "install", "--dry-run", "--version", "3.8.53"}
	const notEnrolled = "existing OmniRoute is not enrolled. Run dot ai gateway setup before changing its version"
	for _, args := range [][]string{install, append(append([]string{}, install...), "--allow-downgrade")} {
		out, _, err := runDotForTest(args...)
		if ErrorExitCode(err) != 1 || err.Error() != notEnrolled || out != "" {
			t.Fatalf("expected the not-enrolled refusal: %v, output %q", err, out)
		}
	}
	if !maps.Equal(before, treeOf(t, home)) {
		t.Fatal("unenrolled install previews changed fixture files")
	}
	for _, tc := range []struct {
		action, pin string
		flags       []string
	}{
		{action: "setup", pin: "3.8.54", flags: []string{"--listen", "127.0.0.1"}},
		{action: "install", pin: "3.8.53", flags: []string{"--version", "3.8.53"}},
	} {
		t.Run(tc.action, func(t *testing.T) {
			if tc.action == "install" {
				writeCLITestFile(t, filepath.Join(home, ".local/share/dotfiles/ai/gateway/state.json"),
					`{"gateway":"lab","runs_here":true,"listen":"127.0.0.1","port":"20128"}`)
			}
			before := treeOf(t, home)
			args := append([]string{"ai", "gateway", tc.action, "--dry-run"}, tc.flags...)
			out, _, err := runDotForTest(args...)
			const refusal = "requested OmniRoute version is a downgrade. Pass --allow-downgrade to proceed with a backup"
			if ErrorExitCode(err) != 1 || err.Error() != refusal || out != "" {
				t.Fatalf("unexpected refusal: %v, output %q", err, out)
			}
			out, _, err = runDotForTest(append(args, "--allow-downgrade")...)
			if err != nil || !strings.Contains(out, "Would downgrade OmniRoute to "+tc.pin+" for gateway lab") {
				t.Fatalf("unexpected allowed preview: %v, output %q", err, out)
			}
			if !maps.Equal(before, treeOf(t, home)) {
				t.Fatal("preview changed fixture files")
			}
			if tc.action == "setup" {
				if _, err := os.Stat(filepath.Join(home, ".local")); !os.IsNotExist(err) {
					t.Fatalf("preview initialized local state: %v", err)
				}
			}
		})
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

func TestAIGatewayLifecycleIgnoresAgentGatewayChoice(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DOTFILES_HOME", home)
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	writeCLITestFile(t, filepath.Join(home, ".config/dotfiles/config.yaml"), `ai:
  gateways:
    default: other
    local:
      url: http://127.0.0.1:20128/v1
      version: 3.8.53
    remote:
      url: https://remote.example/v1
      version: 3.8.54
    other:
      url: https://other.example/v1
      version: 3.8.55
`)
	state := filepath.Join(home, ".local/share/dotfiles/ai/gateway/state.json")
	writeCLITestFile(t, state, `{"use":"remote","gateway":"local","runs_here":true,"listen":"127.0.0.1","port":"20128","events":[{"time":"2026-12-20T12:00:00Z","action":"setup","state":"running","exit_status":0}]}`)
	check := func(want string, args ...string) {
		t.Helper()
		out, diag, err := runDotForTest(append([]string{"ai", "gateway"}, args...)...)
		if err != nil || !strings.Contains(out, want) {
			t.Errorf("%v: want %q, got %q %q, %v", args, want, out, diag, err)
		}
	}
	for _, action := range []string{"start", "stop", "restart", "setup", "install"} {
		check("Would "+action+" gateway local", action, "--dry-run")
	}
	check("Raw logs", "logs")
	if _, _, err := runDotForTest("ai", "gateway", "start", "--gateway", "remote", "--dry-run"); err == nil {
		t.Error("a remote gateway was accepted for a local service action")
	}
	writeCLITestFile(t, state, `{"use":"remote"}`)
	check("Would setup gateway other", "setup", "--listen", "127.0.0.1", "--dry-run")
	check("Would install gateway other", "install", "--dry-run")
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
	if out, diag, err := runDotForTest("ai", "gateway", "doctor"); ErrorExitCode(err) != 1 || !strings.Contains(out+diag, "conn1") || !strings.Contains(out+diag, "current status error") || !strings.Contains(out+diag, "last tested 2026-12-20T10:00:00Z") {
		t.Fatalf("doctor must exit 1 naming the connection, its stored status and last-tested time: %v %s %s", err, out, diag)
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
	os.Remove(filepath.Join(bin, "fail-test"))
	if out, diag, err := runDotForTest("ai", "gateway", "doctor", "--test"); err != nil || !strings.Contains(out+diag, "conn1 (gpu1) passed its fresh test") {
		t.Fatalf("a passing doctor --test exits 0 and reports the fresh pass: %v %s %s", err, out, diag)
	}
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
			// malformed-active stores a non-boolean isActive.
			active := "true"
			if _, err := os.Stat(filepath.Join(bin, "malformed-active")); err == nil {
				active = "null"
			}
			fmt.Fprintf(w, `{"connections":[{"id":"conn1","provider":"gpu1","isActive":%s,"testStatus":%q,"lastTested":"2026-12-20T10:00:00Z"}]}`, active, status)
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

func TestUnusedLabelsFollowTheMarking(t *testing.T) {
	keys := unusedLabels([]aimodels.LabelRow{
		{Key: "stale", Location: "lab", Unused: true},
		{Key: "named", Name: "Qwen", Unused: true},
		{Key: "mixed", Location: "lab", ProviderName: "GPU", Unused: true},
		{Key: "used", Location: "lab"},
	})
	if !slices.Equal(keys, []string{"stale", "named", "mixed"}) {
		t.Fatalf("every key #663 marks unused is listed, as dot ai models labels shows it: %v", keys)
	}
}

func TestAIGatewayRoutesRefusesUnknownActivation(t *testing.T) {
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
	writeCLITestFile(t, filepath.Join(bin, "malformed-active"), "")
	for _, args := range [][]string{{"ai", "gateway", "routes"}, {"ai", "gateway", "routes", "--json"}} {
		out, diag, err := runDotForTest(args...)
		if err == nil || !strings.Contains(err.Error(), "unknown") || strings.Contains(out, "inactive") || strings.Contains(out, `"active":false`) {
			t.Fatalf("%v: a node whose activation is not a boolean must not be reported inactive: %v %s %s", args, err, out, diag)
		}
	}
}

// Spec #665 acceptance: a home with spaces, quotes and a tab never appears
// inside a printed next step.
func TestAIGatewayDoctorNextStepsOmitAwkwardHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "it's a \"home\"\twith tab")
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
	writeCLITestFile(t, filepath.Join(bin, "fail-test"), "")
	for _, args := range [][]string{{"ai", "gateway", "doctor", "--home", home}, {"ai", "gateway", "doctor", "--home", home, "--json"}} {
		out, diag, err := runDotForTest(args...)
		if ErrorExitCode(err) != 1 {
			t.Fatalf("%v: a failing connection must fail doctor: %v %s %s", args, err, out, diag)
		}
		all := out + diag + err.Error()
		if strings.Contains(all, "it's a") || strings.Contains(all, `\"home\"`) || !strings.Contains(all, "same --gateway, --config and --home") {
			t.Fatalf("%v: next steps must name flags, never the home path:\n%s", args, all)
		}
	}
}

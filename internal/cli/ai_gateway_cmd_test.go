package cli

import (
	"encoding/json"
	"fmt"
	"github.com/STAIxBWLB/dotfiles/internal/aimodels"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/aigateway"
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

func TestAIGatewayDoctorListedCombos(t *testing.T) {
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
	writeCLITestFile(t, filepath.Join(bin, "listed-version"), "")
	for _, models := range []string{
		`"models":[],"hiddenMembers":[]`,
		`"models":[{"id":"a","kind":"model","model":"gpu1/qwen"}],"hiddenMembers":[{"endpoint":"chat","stepId":"a"}]`,
	} {
		for _, route := range []string{"", `,"routes":{"images":{"models":["gpu1/image"]}}`} {
			writeCLITestFile(t, filepath.Join(bin, "guard-combos.json"), `{"combos":[{"id":"c","name":"coding",`+models+route+`}]}`)
			out, diag, err := runDotForTest("ai", "gateway", "doctor")
			if route == "" && (ErrorExitCode(err) != 1 || !strings.Contains(out+diag, "rejected by OmniRoute")) {
				t.Errorf("no chat target must fail: %v %s%s", err, out, diag)
			}
			if route != "" && (err != nil || !strings.Contains(out+diag, "undetermined")) {
				t.Errorf("non-chat route must stay undetermined: %v %s%s", err, out, diag)
			}
		}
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
	if out, _, err := runDotForTest("ai", "gateway", "routes"); err != nil ||
		!strings.Contains(out, "status active, last tested 2026-12-20T10:00:00Z") || strings.Contains(out, "a health check ran after that test") {
		t.Fatalf("routes text did not report the stored status and test time: %v %s", err, out)
	}
	healthCheck := filepath.Join(bin, "health-check-after-test")
	writeCLITestFile(t, healthCheck, "")
	if out, _, err := runDotForTest("ai", "gateway", "routes"); err != nil ||
		!strings.Contains(out, "status error, last tested 2026-12-20T09:00:00Z (a health check ran after that test)") {
		t.Fatalf("routes text did not distinguish a later health check from the test: %v %s", err, out)
	}
	if err := os.Remove(healthCheck); err != nil {
		t.Fatal(err)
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
	// The JSON states each finding once: status leaves its own list out.
	out, _, err = runDotForTest("ai", "gateway", "doctor", "--json")
	var doctor struct {
		Status   map[string]json.RawMessage `json:"status"`
		Findings []aigateway.Finding        `json:"findings"`
	}
	if ErrorExitCode(err) != 1 || json.Unmarshal([]byte(out), &doctor) != nil || len(doctor.Findings) < 2 || string(doctor.Status["health"]) != `"healthy"` {
		t.Fatalf("doctor --json must exit 1 with its findings and the status: %v %s", err, out)
	}
	if _, found := doctor.Status["checks"]; found {
		t.Errorf("the status in doctor --json must have no checks: %s", out)
	}
	for _, f := range doctor.Findings {
		detail, err := json.Marshal(f.Detail)
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(out, string(detail)); n != 1 {
			t.Errorf("a finding occurs %d times in doctor --json: %s", n, detail)
		}
	}
	if n := strings.Count(out, "Combo verdicts are for"); n != 1 {
		t.Errorf("the combo claim occurs %d times in doctor --json", n)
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
			if _, err := os.Stat(filepath.Join(bin, "listed-version")); err == nil {
				fmt.Fprint(w, `{"status":"healthy","version":"3.8.55"}`)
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
			tested, checked := "2026-12-20T10:00:00Z", ""
			if _, err := os.Stat(filepath.Join(bin, "health-check-after-test")); err == nil {
				status, tested, checked = "error", "2026-12-20T09:00:00Z", "2026-12-20T10:00:00Z"
			}
			fmt.Fprintf(w, `{"connections":[{"id":"conn1","provider":"gpu1","isActive":%s,"testStatus":%q,"lastTested":%q,"lastHealthCheckAt":%q}]}`, active, status, tested, checked)
		case "/api/providers/conn1/test":
			if _, err := os.Stat(filepath.Join(bin, "fail-test")); err == nil {
				fmt.Fprint(w, `{"valid":false,"error":"connection refused"}`)
			} else {
				fmt.Fprint(w, `{"valid":true}`)
			}
		case "/api/combos":
			if data, err := os.ReadFile(filepath.Join(bin, "guard-combos.json")); err == nil {
				w.Write(data)
				return
			}
			fmt.Fprint(w, `{"combos":[{"id":"c1","name":"coding","models":["g1/qwen"]}]}`)
		case "/api/models":
			if _, err := os.Stat(filepath.Join(bin, "catalog-down")); err == nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, `{"models":[{"provider":"gpu1","model":"qwen","fullModel":"gpu1/qwen","available":true}]}`)
		case "/api/provider-models":
			fmt.Fprint(w, `{"models":[],"hiddenModelsByProvider":{}}`)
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

const skippedTestNote = "connection test coverage is incomplete. Skipped: leased (gateway skipped the test). Run dot ai gateway doctor --test --gateway lab with the same --gateway, --config and --home as this command"

func TestAIGatewayNodeWriteReportsSkippedConnections(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		refused bool
	}{
		{"text", false}, {"json", false}, {"text", true}, {"json", true},
	} {
		t.Run(fmt.Sprintf("%s/refused=%t", tc.mode, tc.refused), func(t *testing.T) {
			mode := tc.mode
			home := t.TempDir()
			t.Setenv("PATH", "/usr/bin:/bin")
			const token = "oma_fixture-route-token"
			const rejectedBody = "fixture-private-error"
			t.Setenv("OMNIROUTE_LAB_TOKEN", token)
			var mu sync.Mutex
			nodeURL := "https://node.example/v1"
			const newURL = "https://standby.example/v1"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+token {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				switch r.Method + " " + r.URL.Path {
				case "GET /api/provider-nodes":
					fmt.Fprintf(w, `{"nodes":[{"id":"gpu1","name":"GPU 1","prefix":"g1","baseUrl":%q}],"total":1}`, nodeURL)
				case "GET /api/providers":
					fmt.Fprintf(w, `[{"id":"leased","provider":"gpu1","isActive":true,"testStatus":"error","lastTested":"2026-01-02T00:00:00Z","lastHealthCheckAt":"2026-01-03T00:00:00Z","providerSpecificData":{"baseUrl":%q}},
						{"id":"refused","provider":"gpu1","isActive":true,"providerSpecificData":{"baseUrl":%q}}]`, nodeURL, nodeURL)
				case "GET /api/cli/tokens":
					fmt.Fprint(w, `{"tokens":[]}`)
				case "PUT /api/provider-nodes/gpu1":
					nodeURL = newURL
					fmt.Fprint(w, `{}`)
				case "POST /api/providers/leased/test":
					fmt.Fprint(w, `{"skipped":true}`)
				case "POST /api/providers/refused/test":
					if tc.refused {
						http.Error(w, rejectedBody, http.StatusForbidden)
					} else {
						fmt.Fprint(w, `{"valid":true}`)
					}
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(server.Close)
			writeCLITestFile(t, filepath.Join(home, ".config/dotfiles/config.yaml"), fmt.Sprintf("ai:\n  gateways:\n    default: lab\n    lab:\n      url: %s/v1\n      version: 3.8.55\n      token_env: OMNIROUTE_LAB_TOKEN\n", server.URL))
			args := []string{"--home", home, "ai", "gateway", "node", "set-url", "gpu1", newURL}
			if mode == "json" {
				args = append(args, "--json")
			}
			out, diag, err := runDotForTest(args...)
			if !tc.refused && err != nil {
				t.Fatalf("partial coverage: %v", err)
			}
			if tc.refused && (err == nil || ErrorExitCode(err) == 0 || !strings.Contains(err.Error(), "a connection test could not run")) {
				t.Fatalf("the refused test must fail the command: %v", err)
			}
			if mode == "json" {
				var report struct {
					Notes []string
					After struct {
						Checked string `json:"health_checked_at"`
					}
				}
				if err := json.Unmarshal([]byte(out), &report); err != nil || !strings.Contains(strings.Join(report.Notes, "\n"), skippedTestNote) {
					t.Errorf("JSON must name the skipped connection: %v, %s", err, out)
				}
				if !tc.refused && report.After.Checked != "2026-01-03T00:00:00Z" {
					t.Error("another connection passing cleared the skipped connection health check")
				}
			} else if !strings.Contains(out+diag, skippedTestNote) {
				t.Fatalf("text must name the skipped connection: %s%s", out, diag)
			}
			if displayed := out + diag + fmt.Sprint(err); strings.Contains(displayed, rejectedBody) || strings.Contains(displayed, token) {
				t.Fatal("the failed write report leaked fixture credentials or an HTTP response body")
			}
		})
	}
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

// recordingGateway is a recording proxy in front of a fixture gateway.
type recordingGateway struct {
	URL  string
	mu   sync.Mutex
	seen []string
	next func()
}

// log returns the requests so far: method and path, in order.
func (g *recordingGateway) log() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.seen)
}

// beforeNextManagement arms f to run once, before the next authenticated
// management request is served: by then the command has built its status
// report. nil disarms.
func (g *recordingGateway) beforeNextManagement(f func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.next = f
}

func newRecordingGateway(t *testing.T, upstream string) *recordingGateway {
	t.Helper()
	target, err := url.Parse(upstream)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	g := &recordingGateway{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.seen = append(g.seen, r.Method+" "+r.URL.RequestURI())
		var hook func()
		if r.Header.Get("Authorization") != "" {
			hook, g.next = g.next, nil
		}
		g.mu.Unlock()
		if hook != nil {
			hook()
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	g.URL = server.URL
	return g
}

// doctorFixtureHome prepares a fixture home whose default gateway is the
// given URL, with no agent config. bin holds the fake omniroute and a
// launchctl and systemctl that fail the test when run.
func doctorFixtureHome(t *testing.T, home, bin, gatewayURL string) {
	t.Helper()
	t.Setenv("DOTFILES_HOME", home)
	t.Setenv("PATH", bin+":/bin:/usr/bin")
	for _, name := range []string{"JCODE_HOME", "QWEN_HOME", "PI_CODING_AGENT_DIR", "OPENCODE_CONFIG_DIR", "XDG_CONFIG_HOME"} {
		t.Setenv(name, "")
	}
	for _, supervisor := range []string{"launchctl", "systemctl"} {
		writeCLITestFile(t, filepath.Join(bin, supervisor), "#!/bin/sh\ntouch \"$(dirname \"$0\")/supervisor-called\"\nexit 1\n")
		if err := os.Chmod(filepath.Join(bin, supervisor), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		if _, err := os.Stat(filepath.Join(bin, "supervisor-called")); err == nil {
			t.Error("doctor ran the service supervisor under a fixture home")
		}
	})
	writeCLITestFile(t, filepath.Join(home, ".config", "dotfiles", "config.yaml"), `ai:
  gateways:
    default: lab
    lab:
      url: `+gatewayURL+`/v1
      token_env: OMNIROUTE_LAB_TOKEN
      version: 3.8.53
`)
}

// Issue #713, spec #665: on macOS the doctor command itself prints the bind
// finding and exits 1, judged from the status report it prints, whatever the
// service state becomes while the checks run. The command takes its platform
// from the running OS, so elsewhere the same fixture proves the finding is
// macOS-only.
func TestAIGatewayDoctorExitsOneOnMacOSBind(t *testing.T) {
	home, bin := t.TempDir(), t.TempDir()
	state := filepath.Join(home, ".local", "share", "dotfiles", "ai", "gateway", "state.json")
	enrolled := func(listen string) string {
		return `{"gateway":"lab","runs_here":true,"listen":"` + listen + `","port":"20128"}`
	}
	gateway := newRecordingGateway(t, installFakeGateway(t, bin))
	doctorFixtureHome(t, home, bin, gateway.URL)
	onMac := runtime.GOOS == "darwin"

	// Control: a loopback bind is no finding, so exit 1 below is the bind's.
	writeCLITestFile(t, state, enrolled("127.0.0.1"))
	if out, diag, err := runDotForTest("ai", "gateway", "doctor"); err != nil || strings.Contains(out+diag, "bound outside loopback") {
		t.Fatalf("a loopback bind must pass doctor: %v %s %s", err, out, diag)
	}

	changes := []struct {
		name string
		// mutate runs on the fake gateway's handler goroutine, so it reports
		// its error instead of failing the test from there.
		mutate func() error
	}{
		{"unchanged", nil},
		{"now loopback", func() error { return os.WriteFile(state, []byte(enrolled("127.0.0.1")), 0o644) }},
		{"removed", func() error { return os.Remove(state) }},
		{"unreadable", func() error { return os.WriteFile(state, []byte("{not json"), 0o644) }},
	}
	for _, c := range changes {
		name, mutate := c.name, c.mutate
		for _, asJSON := range []bool{false, true} {
			writeCLITestFile(t, state, enrolled("0.0.0.0"))
			changed := make(chan error, 1)
			gateway.beforeNextManagement(nil)
			if mutate != nil {
				gateway.beforeNextManagement(func() { changed <- mutate() })
			}
			args := []string{"ai", "gateway", "doctor"}
			if asJSON {
				args = append(args, "--json")
			}
			out, diag, err := runDotForTest(args...)
			if mutate != nil {
				select {
				case changeErr := <-changed:
					if changeErr != nil {
						t.Fatalf("%s %v: the state change failed, so the case proves nothing: %v", name, args, changeErr)
					}
				default:
					t.Fatalf("%s %v: the state change never ran, so the case proves nothing", name, args)
				}
			}
			if !onMac {
				if err != nil || strings.Contains(out+diag, "bound outside loopback") {
					t.Fatalf("%s %v: the bind finding is macOS-only: %v %s %s", name, args, err, out, diag)
				}
				continue
			}
			if ErrorExitCode(err) != 1 {
				t.Fatalf("%s %v: a macOS bind outside loopback must exit 1: %v %s %s", name, args, err, out, diag)
			}
			if !asJSON {
				all := out + diag
				if !strings.Contains(all, "bind 0.0.0.0: macOS gateway is bound outside loopback") || !strings.Contains(all, "dot ai gateway setup --listen 127.0.0.1") {
					t.Fatalf("%s: the bind finding with its next step must be printed:\n%s", name, all)
				}
				// The printed bind state is the one the finding judged.
				if !regexp.MustCompile(`Bind address\W+0\.0\.0\.0`).MatchString(all) || !regexp.MustCompile(`Service\W+unavailable`).MatchString(all) {
					t.Fatalf("%s: the printed status must show the judged bind and no supervisor read:\n%s", name, all)
				}
				continue
			}
			var report struct {
				Status struct {
					Listen       string `json:"listen"`
					BindLoopback *bool  `json:"bind_loopback"`
					Service      string `json:"service"`
				} `json:"status"`
				Findings []struct {
					Check, Subject, Detail string
					Fails                  bool
				} `json:"findings"`
			}
			if json.Unmarshal([]byte(out), &report) != nil {
				t.Fatalf("%s: doctor --json must stay one JSON document: %s", name, out)
			}
			bind, nextStep := 0, false
			for _, f := range report.Findings {
				if f.Check == "bind" && f.Subject == "0.0.0.0" && f.Fails {
					bind++
					nextStep = strings.Contains(f.Detail, "dot ai gateway setup --listen 127.0.0.1")
				}
			}
			if bind != 1 || report.Status.Listen != "0.0.0.0" || report.Status.BindLoopback == nil || *report.Status.BindLoopback || report.Status.Service != "unavailable" {
				t.Fatalf("%s: the JSON report must carry one failing bind finding that matches its status: %s", name, out)
			}
			if !nextStep {
				t.Fatalf("%s: the JSON bind finding must carry its next step: %s", name, out)
			}
		}
	}
}

// Issue #713, spec #665: the unused location map keys are listed without any
// request. The selected gateway's request log is the same with and without
// them, through the command that discovers them.
func TestAIGatewayDoctorSendsSameRequestsWithUnusedLocationKeys(t *testing.T) {
	home, bin := t.TempDir(), t.TempDir()
	gateway := newRecordingGateway(t, installFakeGateway(t, bin))
	doctorFixtureHome(t, home, bin, gateway.URL)
	locations := filepath.Join(home, ".config", "dotfiles", "ai-locations.yaml")
	for _, args := range [][]string{{"ai", "gateway", "doctor"}, {"ai", "gateway", "doctor", "--json"}} {
		run := func(wantKeys bool) []string {
			before := len(gateway.log())
			out, diag, err := runDotForTest(args...)
			if err != nil {
				t.Fatalf("%v: a clean fixture must pass doctor: %v %s %s", args, err, out, diag)
			}
			if listed := strings.Contains(out+diag, "stale-key") && strings.Contains(out+diag, "marked unused by dot ai models labels"); listed != wantKeys {
				t.Fatalf("%v: unused keys listed = %v, want %v:\n%s%s", args, listed, wantKeys, out, diag)
			}
			return gateway.log()[before:]
		}
		if err := os.Remove(locations); err != nil && !os.IsNotExist(err) {
			t.Fatalf("%v: remove the location map before the control run: %v", args, err)
		}
		without := run(false)
		writeCLITestFile(t, locations, "locations:\n  stale-key: Lab\n  g1: Lab\n  gpu1: Lab\n  \"http://10.0.0.1:8000/v1\": Lab\n")
		with := run(true)
		if len(without) == 0 || !slices.Equal(with, without) {
			t.Fatalf("%v: unused location map keys changed the requests to the selected gateway:\nwithout: %v\nwith:    %v", args, without, with)
		}
	}
}

// Issue #713, spec #665: an agent config that cannot be read is named by its
// path. Under a home with quotes and a tab the text output marks that path as
// shown altered, the label item says the marking may be wrong, and the path
// stays out of the recovery command.
func TestAIGatewayDoctorMarksUnreadableAgentConfigPathAltered(t *testing.T) {
	home := filepath.Join(t.TempDir(), "it's a \"home\"\twith tab")
	bin := t.TempDir()
	doctorFixtureHome(t, home, bin, installFakeGateway(t, bin))
	config := filepath.Join(home, ".qwen", "settings.json")
	writeCLITestFile(t, config, "{not json")
	writeCLITestFile(t, filepath.Join(home, ".config", "dotfiles", "ai-locations.yaml"), "locations:\n  stale-key: Lab\n")
	const altered = "(shown altered: tabs, line breaks or line separators replaced by spaces)"
	const mayBeWrong = "Some agent configs could not be read, so the marking may be wrong for keys those agents use"

	out, diag, err := runDotForTest("ai", "gateway", "doctor", "--home", home)
	if ErrorExitCode(err) != 1 {
		t.Fatalf("an unreadable agent config must fail doctor: %v %s %s", err, out, diag)
	}
	shown := strings.ReplaceAll(config, "\t", " ")
	var pathLine, labelLine string
	for _, line := range strings.Split(out+diag, "\n") {
		if strings.Contains(line, shown) {
			pathLine = line
		}
		if strings.Contains(line, "labels stale-key") {
			labelLine = line
		}
	}
	if strings.Contains(out+diag, config) || !strings.Contains(pathLine, "inputs") || !strings.Contains(pathLine, altered) {
		t.Fatalf("the item naming the config path must show it with the tab replaced and say so:\n%s%s", out, diag)
	}
	if !strings.Contains(labelLine, mayBeWrong) || strings.Contains(labelLine, altered) {
		t.Fatalf("the label item must say the marking may be wrong, and is not itself altered:\n%s%s", out, diag)
	}

	jsonOut, _, jsonErr := runDotForTest("ai", "gateway", "doctor", "--home", home, "--json")
	var report struct {
		Findings []struct {
			Check, Subject, Detail string
			Fails                  bool
		} `json:"findings"`
	}
	if ErrorExitCode(jsonErr) != 1 || json.Unmarshal([]byte(jsonOut), &report) != nil {
		t.Fatalf("doctor --json must exit 1 with one JSON document: %v %s", jsonErr, jsonOut)
	}
	var exactPath, qualified bool
	for _, f := range report.Findings {
		// JSON carries the value exactly, so nothing is marked altered.
		exactPath = exactPath || f.Check == "inputs" && f.Fails && strings.Contains(f.Detail, config) && !strings.Contains(f.Detail, "shown altered")
		qualified = qualified || f.Check == "labels" && f.Subject == "stale-key" && !f.Fails && strings.Contains(f.Detail, mayBeWrong)
	}
	if !exactPath || !qualified {
		t.Fatalf("the JSON report must name the exact path and qualify the marking: %s", jsonOut)
	}

	// The recovery command names flags and never carries the path.
	for _, recovery := range []string{err.Error(), jsonErr.Error()} {
		if strings.Contains(recovery, "it's a") || strings.Contains(recovery, "with tab") || strings.Contains(recovery, "settings.json") || !strings.Contains(recovery, "rerun dot ai gateway doctor with the same --gateway, --config and --home") {
			t.Fatalf("the recovery command must name flags, never the path: %s", recovery)
		}
	}
}

func TestGatewayDoctorOnpremExit(t *testing.T) {
	for _, down := range []bool{false, true} {
		for _, tc := range []struct{ name, step, want string }{{"coding", "openai/test", "cloud provider openai"}, {"coding", "bare", "not proven"}, {"missing", "bare", "no combo"}} {
			t.Run(fmt.Sprintf("%s/%t", tc.want, down), func(t *testing.T) {
				home, bin := t.TempDir(), t.TempDir()
				t.Setenv("HOME", home)
				t.Setenv("DOTFILES_HOME", home)
				t.Setenv("PATH", bin+":/bin:/usr/bin")
				url := installFakeGateway(t, bin)
				writeCLITestFile(t, filepath.Join(bin, "guard-combos.json"), fmt.Sprintf(`{"combos":[{"id":"c1","name":"coding","models":[%q]}]}`, tc.step))
				if down {
					writeCLITestFile(t, filepath.Join(bin, "catalog-down"), "")
				}
				writeCLITestFile(t, filepath.Join(home, ".config/dotfiles/config.yaml"), fmt.Sprintf("ai:\n  gateways:\n    default: lab\n    lab:\n      url: %s/v1\n      token_env: OMNIROUTE_LAB_TOKEN\n      version: 3.8.53\n      onprem_combos: [%s]\n", url, tc.name))
				out, diag, err := runDotForTest("--home", home, "ai", "gateway", "doctor")
				if ErrorExitCode(err) != 1 || !strings.Contains(out+diag, tc.want) || !strings.Contains(out+diag, "onprem_combos") {
					t.Errorf("missing policy failure for %s: %v %s", tc.name, err, out)
				}
			})
		}
	}
}

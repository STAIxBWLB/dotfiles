package aigateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	osExec "os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/config"
	"github.com/STAIxBWLB/dotfiles/internal/resourceguard"
)

const fixtureSecret = "fixture-gateway-secret-values"

func put(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func load(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func fixture(t *testing.T, platform string) (*Manager, config.GatewayConfig, string) {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, "fakes")
	calls := filepath.Join(home, "calls")
	put(t, calls, "", 0600)
	put(t, filepath.Join(home, "vendor"), `#!/bin/sh
case "$1" in
--version) cat "$HOME/version" ;;
backup)
  echo "backup $2" >> "$HOME/calls"
  if test -f "$HOME/expected-xdg"; then
    test "$XDG_CONFIG_HOME" = "$(cat "$HOME/expected-xdg")" || exit 10
  fi
  test "$OMNIROUTE_CLI_TOKEN" = "fixture-gateway-secret-values" || exit 4
  test "$3" = --name || exit 6
  if test -f "$HOME/backup-empty"; then
    echo 'No files to backup (database not initialized)'
    exit 0
  fi
  target="${DATA_DIR:-"$HOME/.omniroute"}/backups/omniroute-backup-$4"
  mkdir -p "$target" || exit 7
  echo 'fake backup' > "$target/storage.sqlite" || exit 8
  echo "fixture-gateway-secret-values"
  ;;
*) exit 9 ;;
esac
`, 0700)
	put(t, filepath.Join(dir, "npm"), fmt.Sprintf(`#!/bin/sh
fixture=%q
printf 'npm %%s\n' "$*" >> "$fixture/calls"
test "$HOME" != "$fixture" && test "$DATA_DIR" = "$HOME/data" || exit 7
test "$1 $2 $3" = "install --global --prefix" || exit 8
prefix=$4
shift 5
test "${1%%%%@*}" = omniroute || exit 9
mkdir -p "$prefix/lib/node_modules/omniroute" "$prefix/bin" || exit 10
cp "$fixture/vendor" "$prefix/lib/node_modules/omniroute/cli" || exit 11
ln -sfn ../lib/node_modules/omniroute/cli "$prefix/bin/omniroute" || exit 12
printf '%%s\n' "${1#*@}" > "$fixture/version"
echo "fixture-gateway-secret-values"
`, home), 0700)
	put(t, filepath.Join(dir, "launchctl"), `#!/bin/sh
echo "launchctl $*" >> "$HOME/calls"
case "$1" in
print)
  if test -f "$HOME/manager-unavailable"; then
    echo 'Operation not permitted' >&2
    exit 1
  fi
  if ! test -f "$HOME/running"; then
    echo 'Could not find service "io.dotfiles.omniroute" in domain for user gui: 501' >&2
    exit 113
  fi
  printf 'gui/501/fixture = {\n\tstate = running\n\tenvironment = {\n\t\tX => fixture-gateway-secret-values\n\t}\n}\n'
  ;;
bootstrap)
  grep -q 'OMNIROUTE_SERVER_HOST</key><string>127.0.0.1<' "$3" || exit 3
  touch "$HOME/running"
  ;;
bootout) rm -f "$HOME/running" ;;
kickstart) touch "$HOME/running" ;;
*) exit 9 ;;
esac
`, 0700)
	put(t, filepath.Join(dir, "systemctl"), `#!/bin/sh
echo "systemctl $*" >> "$HOME/calls"
test "$1" = --user || exit 2
case "$2" in
daemon-reload) test ! -f "$HOME/reload-fails" || exit 4 ;;
enable)
  test "$3 $4" = "--now dot-omniroute.service" || exit 8
  grep -Eq 'OMNIROUTE_SERVER_HOST=(192.0.2.10|127.0.0.1)' "$HOME/.config/systemd/user/dot-omniroute.service" || exit 3
  touch "$HOME/running"
  ;;
restart)
  test ! -f "$HOME/restart-fails" || exit 5
  touch "$HOME/running"
  ;;
start) touch "$HOME/running" ;;
stop) rm -f "$HOME/running" ;;
is-active)
  if test -f "$HOME/activating"; then
    rm -f "$HOME/activating"
    echo activating
    exit 3
  fi
  if test -f "$HOME/running"; then echo active; else echo inactive; exit 3; fi
  ;;
*) exit 9 ;;
esac
`, 0700)
	put(t, filepath.Join(dir, "loginctl"), `#!/bin/sh
echo "loginctl $*" >> "$HOME/calls"
test "$1" = show-user && test "$3 $4" = "-p Linger" || exit 8
echo Linger=no
`, 0700)
	t.Setenv("PATH", dir+":/bin:/usr/bin")
	t.Setenv("OMNIROUTE_CLI_TOKEN", fixtureSecret)
	t.Setenv("XDG_CONFIG_HOME", "")
	m := New(home, platform, true)
	m.serviceHome = func() (string, error) { return home, nil }
	m.acquire = func(_ context.Context, opts resourceguard.Options) (func(), error) {
		if opts.ScopeKey != "tooling" || opts.Unbounded != (opts.Purpose == "OmniRoute gateway") {
			t.Fatalf("wrong maintenance admission: %+v", opts)
		}
		return func() {}, nil
	}
	m.healthClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		f, err := os.OpenFile(calls, os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			return nil, err
		}
		_, _ = fmt.Fprintln(f, "health "+req.URL.String())
		_ = f.Close()
		status := "healthy"
		if _, err := os.Stat(filepath.Join(home, "unhealthy")); err == nil {
			status = "degraded"
		}
		body := fmt.Sprintf(`{"status":%q,"ignored":%q}`, status, fixtureSecret)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	m.waitTimeout, m.waitInterval = time.Second, 10*time.Millisecond
	return m, config.GatewayConfig{Version: "3.8.53", URL: "http://example.invalid:20128/v1", AllowHTTP: true}, calls
}

func TestMacSetupUsesLoopbackAndKeepsSecretOutputPrivate(t *testing.T) {
	m, entry, calls := fixture(t, "darwin")
	ctx := t.Context()
	status, err := m.Status(ctx, "lab", entry)
	if err != nil || status.RunsHere || status.Service != "not-enrolled" || load(t, calls) != "health http://example.invalid:20128/api/monitoring/health\n" {
		t.Fatalf("synced config triggered a local operation: %+v, %v", status, err)
	}
	put(t, calls, "", 0600)
	if err := m.Control(ctx, "lab", "start"); err == nil || load(t, calls) != "" {
		t.Fatalf("unconfigured start ran a command: %v", err)
	}
	if _, err := m.Setup(ctx, "lab", entry, "", false); err != nil {
		t.Fatal(err)
	}
	plist := load(t, m.serviceFile())
	if !strings.Contains(plist, "<key>OMNIROUTE_SERVER_HOST</key><string>127.0.0.1</string>") ||
		strings.Contains(plist, "DATA_DIR") || strings.Contains(plist, "0.0.0.0") {
		t.Fatalf("unexpected launchd service: %s", plist)
	}
	status, err = m.Status(ctx, "lab", entry)
	if err != nil || !status.RunsHere || status.Version != entry.Version || status.Pin != entry.Version ||
		!status.Managed || status.Listen != "127.0.0.1" || status.Health != "healthy" {
		t.Fatalf("bad status: %+v, %v", status, err)
	}
	events, sources, err := m.Logs("lab")
	if err != nil || len(events) != 1 || events[0].Action != "setup" || events[0].ExitStatus != 0 || len(sources) != 2 {
		t.Fatalf("unexpected lifecycle log: %+v, %v, %v", events, sources, err)
	}
	put(t, sources[0], fixtureSecret, 0600)
	againEvents, againSources, err := m.Logs("lab")
	if err != nil || !reflect.DeepEqual(againEvents, events) || !reflect.DeepEqual(againSources, sources) {
		t.Fatal("raw logs changed the lifecycle output")
	}
	for _, path := range []string{calls, m.serviceFile(), filepath.Join(m.home, stateFile)} {
		if strings.Contains(load(t, path), fixtureSecret) {
			t.Fatal("a credential reached argv, a service file or host state")
		}
	}
}

func TestLinuxSetupWritesBindBeforeEnableAndOnlyReadsLinger(t *testing.T) {
	m, entry, calls := fixture(t, "linux")
	ctx := t.Context()
	if _, err := m.Setup(ctx, "lab", entry, "", false); err == nil || load(t, calls) != "" {
		t.Fatalf("Linux setup without --listen ran a command: %v", err)
	}
	entry.DataDir = filepath.Join(m.home, "gateway data")
	hint, err := m.Setup(ctx, "lab", entry, "192.0.2.10", false)
	if err != nil || !strings.Contains(hint, "sudo loginctl enable-linger ") {
		t.Fatalf("Linux setup: %s, %v", hint, err)
	}
	unit := load(t, m.serviceFile())
	if !strings.Contains(unit, `Environment="OMNIROUTE_SERVER_HOST=192.0.2.10"`) ||
		!strings.Contains(unit, `Environment="DATA_DIR=`) || !strings.Contains(unit, "StandardOutput=journal") {
		t.Fatalf("unexpected user unit: %s", unit)
	}
	got := load(t, calls)
	if !strings.Contains(got, "systemctl --user daemon-reload\nsystemctl --user is-active dot-omniroute.service\nsystemctl --user enable --now dot-omniroute.service\n") ||
		!strings.Contains(got, "loginctl show-user ") || strings.Contains(got, "autostart") || strings.Contains(got, "enable-linger") {
		t.Fatalf("unexpected Linux commands: %s", got)
	}
	if err := m.Control(ctx, "lab", "stop"); err != nil {
		t.Fatal(err)
	}
	if err := m.Control(ctx, "lab", "start"); err != nil {
		t.Fatal(err)
	}
	if err := m.Control(ctx, "lab", "restart"); err != nil {
		t.Fatal(err)
	}
	events, sources, err := m.Logs("lab")
	if err != nil || len(events) != 4 || events[1].State != "inactive" || events[2].State != "running" ||
		events[3].Action != "restart" || events[3].ExitStatus != 0 ||
		!reflect.DeepEqual(sources, []string{"journalctl --user -u dot-omniroute.service"}) {
		t.Fatalf("unexpected lifecycle history: %v, %v, %v", events, sources, err)
	}
}

func TestUpgradeBacksUpBeforeNpmAndRestartThenChecksHealth(t *testing.T) {
	m, entry, calls := fixture(t, "linux")
	ctx := t.Context()
	if _, err := m.Setup(ctx, "lab", entry, "192.0.2.10", false); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(m.home, ".omniroute", storageDatabase), "fake database", 0600)
	put(t, calls, "", 0600)
	if _, err := m.Install(ctx, "lab", entry, "3.8.52", false); err == nil ||
		!strings.Contains(err.Error(), "downgrade") || load(t, calls) != "" {
		t.Fatalf("downgrade was not refused before side effects: %v", err)
	}
	result, err := m.Install(ctx, "lab", entry, "3.8.55", false)
	want := []string{"backup create", "npm install", "systemctl --user restart", "health http://192.0.2.10:20128/api/monitoring/health"}
	got := load(t, calls)
	if err != nil || result.Installed != "3.8.55" || !strings.Contains(result.Detail, ".omniroute/backups") {
		t.Fatalf("upgrade: %+v, %v", result, err)
	}
	for _, item := range want {
		_, remaining, ok := strings.Cut(got, item)
		if !ok {
			t.Fatalf("missing ordered call %s in %s", item, got)
		}
		got = remaining
	}
	if strings.Contains(load(t, calls)+fmt.Sprint(result), fixtureSecret) {
		t.Fatal("upgrade disclosed a credential")
	}
}

func TestGatewayDowngradePreviewMatchesInstallAndSetup(t *testing.T) {
	m, entry, calls := fixture(t, "linux")
	ctx := t.Context()
	const listen = "192.0.2.10"
	older := entry
	older.Version = "3.8.52"
	matchInstallRefusal := func(name string, allow bool, want string) {
		t.Helper()
		_, previewErr := m.PreviewInstall(ctx, name, older.Version, allow)
		_, installErr := m.Install(ctx, name, entry, older.Version, allow)
		if previewErr == nil || installErr == nil || !strings.Contains(installErr.Error(), want) ||
			previewErr.Error() != installErr.Error() {
			t.Fatalf("expected %q; preview: %v, install: %v", want, previewErr, installErr)
		}
		if got := load(t, calls); got != "" {
			t.Fatalf("preview or refused install made a write-side call: %s", got)
		}
	}
	if _, err := m.Install(ctx, "lab", entry, "", false); err != nil {
		t.Fatal(err)
	}
	put(t, calls, "", 0600)
	matchInstallRefusal("lab", false, "existing OmniRoute is not enrolled")
	matchInstallRefusal("lab", true, "existing OmniRoute is not enrolled")
	if _, err := m.Setup(ctx, "lab", entry, listen, false); err != nil {
		t.Fatal(err)
	}
	put(t, calls, "", 0600)
	matchInstallRefusal("other", true, "another gateway is enrolled")
	_, refusal := m.PreviewVersionTransition(ctx, older.Version, false)
	matchInstallRefusal("lab", false, "requested OmniRoute version is a downgrade")
	_, setupErr := m.Setup(ctx, "lab", older, listen, false)
	if refusal == nil || setupErr == nil || setupErr.Error() != refusal.Error() {
		t.Fatalf("refusals differ: preview %v, setup %v", refusal, setupErr)
	}
	for _, tc := range []struct {
		version string
		want    bool
	}{{older.Version, true}, {entry.Version, false}, {"3.8.54", false}} {
		got, err := m.PreviewVersionTransition(ctx, tc.version, true)
		if err != nil || got != tc.want {
			t.Errorf("preview %s: downgrade %v, err %v, want %v", tc.version, got, err, tc.want)
		}
	}
	if got := load(t, calls); got != "" {
		t.Fatalf("preview or refused command made a write-side call: %s", got)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestPublicGatewayHealthUsesAnonymousReadOnlyRequest(t *testing.T) {
	m, entry, calls := fixture(t, "linux")
	seen := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		seen <- req.Method + " " + req.URL.Path
		for _, name := range []string{"Authorization", "Cookie", "Proxy-Authorization", "X-Omniroute-Cli-Token"} {
			if req.Header.Get(name) != "" {
				t.Errorf("health sent %s", name)
			}
		}
		fmt.Fprint(w, `{"status":"healthy","version":"99.0.0"}`)
	}))
	defer server.Close()
	t.Setenv("OMNIROUTE_API_KEY", fixtureSecret)
	t.Setenv("HTTP_PROXY", "http://fixture:credential@example.invalid")
	m.healthClient, entry.URL = healthHTTP, server.URL+"/gateway/v1/"
	report, err := m.Status(t.Context(), "lab", entry)
	var request string
	select {
	case request = <-seen:
	default:
	}
	if err != nil || report.Health != "healthy" || report.Version != "" || report.RunsHere ||
		request != "GET /api/monitoring/health" || load(t, calls) != "" {
		t.Fatalf("unexpected anonymous probe: %+v, %v, request %q", report, err, request)
	}
	if _, err := os.Stat(filepath.Join(m.home, stateFile)); !os.IsNotExist(err) {
		t.Fatalf("health created host state: %v", err)
	}
}

func TestEnrolledGatewayHealthUsesHTTPS(t *testing.T) {
	m, entry, _ := fixture(t, "darwin")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet || req.URL.Path != healthPath {
			t.Errorf("unexpected health request: %s %s", req.Method, req.URL.Path)
		}
		fmt.Fprint(w, `{"status":"healthy"}`)
	}))
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	m.healthClient = server.Client()
	entry.URL = "https://example.invalid:" + port + "/v1"
	ctx := t.Context()
	if _, err := m.Setup(ctx, "lab", entry, "", false); err != nil {
		t.Fatal(err)
	}
	if err := m.Control(ctx, "lab", "restart"); err != nil {
		t.Fatalf("restart did not use the enrolled HTTPS scheme: %v", err)
	}
}

func TestFailedUpgradeReconcilesInstalledPin(t *testing.T) {
	for _, failure := range []string{"restart-fails", "unhealthy"} {
		t.Run(failure, func(t *testing.T) {
			m, entry, calls := fixture(t, "linux")
			ctx := t.Context()
			if _, err := m.Setup(ctx, "lab", entry, "192.0.2.10", false); err != nil {
				t.Fatal(err)
			}
			put(t, filepath.Join(m.home, ".omniroute", storageDatabase), "fake database", 0600)
			toggle := filepath.Join(m.home, failure)
			put(t, toggle, "", 0600)
			if _, err := m.Install(ctx, "lab", entry, "3.8.55", false); err == nil {
				t.Fatal("upgrade unexpectedly succeeded")
			}
			if state, err := m.readState(); err != nil || !state.InstallPending || strings.TrimSpace(load(t, filepath.Join(m.home, "version"))) != "3.8.55" {
				t.Fatalf("expected installed binary and pending service reconciliation: %+v, %v", state, err)
			}
			if err := os.Remove(toggle); err != nil {
				t.Fatal(err)
			}
			put(t, calls, "", 0600)
			result, err := m.Install(ctx, "lab", entry, "3.8.55", false)
			trace := load(t, calls)
			if err != nil || result.Status != "reconciled" || strings.Contains(trace, "backup") || strings.Contains(trace, "npm") ||
				!strings.Contains(trace, "systemctl --user restart") || !strings.Contains(trace, healthPath) {
				t.Fatalf("retry did not reconcile without another install: %+v, %v, %s", result, err, trace)
			}
			put(t, calls, "", 0600)
			result, err = m.Install(ctx, "lab", entry, "3.8.55", false)
			if err != nil || result.Status != "pinned" || load(t, calls) != "" {
				t.Fatalf("completed recovery should be idempotent: %+v, %v", result, err)
			}
		})
	}
}

// Only the job's own state field counts. The dump also prints values from the
// configuration, such as DATA_DIR.
func TestLaunchdStateReadsTheJobField(t *testing.T) {
	dump := func(lines ...string) string { return "gui/501/x = {\n" + strings.Join(lines, "\n") + "\n}\n" }
	const running, waiting = "\tstate = running", "\tstate = waiting"
	for name, tc := range map[string]struct{ out, want string }{
		"running":          {dump("\tactive count = 1", running, "\tjob state = running"), "running"},
		"environment":      {dump(waiting, "\tenvironment = {", "\t\tDATA_DIR => /tmp/state = running", "\t}"), "waiting"},
		"nested block":     {dump(waiting, "\tsockets = {", "\t\tstate = running", "\t}"), "waiting"},
		"not running":      {dump("\tstate = not running", "\tjob state = running"), "not running"},
		"job state only":   {dump("\tjob state = running"), ""},
		"value with break": {dump(waiting, "\tenvironment = {", "\t\tDATA_DIR => /tmp/x", running, "\t}"), ""},
		"longer value":     {dump("\tstate = running soon"), "running soon"},
		"empty":            {"", ""},
	} {
		if got := launchdState(tc.out); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}

// A waiting job whose environment holds the text of a running one must not
// make the bind proven, because another process may answer on its port.
func TestWaitingLaunchdJobLeavesBindUnproven(t *testing.T) {
	m, entry, _ := fixture(t, "darwin")
	if _, err := m.Setup(t.Context(), "lab", entry, "", false); err != nil {
		t.Fatal(err)
	}
	local := entry
	local.URL = "http://127.0.0.1:20128/v1"
	m.run = func(context.Context, []string, string, ...string) (string, error) {
		return "gui/501/x = {\n\tstate = waiting\n\tenvironment = {\n\t\tDATA_DIR => /tmp/state = running\n\t}\n}\n", nil
	}
	if got := m.serviceStatus(t.Context()); got != "stopped" {
		t.Fatalf("service state %q, want stopped", got)
	}
	state, err := m.readState()
	if err != nil {
		t.Fatal(err)
	}
	loopback := true
	r := Report{RunsHere: true, Listen: state.Listen, port: state.Port, BindLoopback: &loopback, Service: m.serviceStatus(t.Context())}
	if got := providerBindProblem(local, r); !strings.Contains(got, "not shown as running") {
		t.Errorf("a waiting job must leave the bind unproven: %q", got)
	}
}

func addrs(list ...string) []netip.Addr {
	var out []netip.Addr
	for _, a := range list {
		out = append(out, netip.MustParseAddr(a))
	}
	return out
}

func TestParseLsofListeners(t *testing.T) {
	for name, tc := range map[string]struct {
		out  string
		want []netip.Addr
		ok   bool
	}{
		"loopback":     {"p812\nf23\nn127.0.0.1:20128\n", addrs("127.0.0.1"), true},
		"wildcard":     {"p812\nf23\nn*:20128\n", addrs("0.0.0.0"), true},
		"IPv6":         {"p812\nf23\nn[::1]:20128\nf24\nn[::ffff:127.0.0.1]:20128\n", addrs("::1", "127.0.0.1"), true},
		"two":          {"p812\nf23\nn127.0.0.1:20128\np900\nf4\nn192.0.2.10:20128\n", addrs("127.0.0.1", "192.0.2.10"), true},
		"longer port":  {"p812\nf23\nn*:2012\nf24\nn*:20128\n", addrs("0.0.0.0"), true},
		"none":         {"", nil, true},
		"no port":      {"p812\nf23\nn127.0.0.1\n", nil, false},
		"bad address":  {"p812\nf23\nnlocalhost:20128\n", nil, false},
		"other line":   {"p812\nf23\nwarning\n", nil, false},
		"cut line":     {"p812\nf23\nn127.0.0.1:20128", nil, false},
		"at the limit": {strings.Repeat("p812\n", maxOutput/5+1), nil, false},
	} {
		got, err := parseLsof(tc.out, "20128")
		if (err == nil) != tc.ok || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, %v", name, got, err)
		}
	}
	if got, err := parseLsof("p1\nf2\nn*:20128\n", "2012"); err != nil || len(got) != 0 {
		t.Errorf("a longer port must not match: %v, %v", got, err)
	}
}

func TestProcListeners(t *testing.T) {
	const header = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	// 20128 is 4EA0 and 20129 is 4EA1. The words are little-endian, as on
	// amd64 and arm64.
	row := func(local, state string) string {
		return "   0: " + local + " 00000000:0000 " + state + " 00000000:00000000 00:00000000 00000000  1000        0 41516 1 0000000000000000 100 0 0 10 0                     \n"
	}
	for name, tc := range map[string]struct {
		tcp, tcp6 string
		want      []netip.Addr
		ok        bool
	}{
		"loopback, no tcp6": {header + row("0100007F:4EA0", "0A"), "", addrs("127.0.0.1"), true},
		"wildcard":          {header + row("00000000:4EA0", "0A"), header, addrs("0.0.0.0"), true},
		"LAN row":           {header + row("0100007F:4EA0", "0A") + row("0A0200C0:4EA0", "0A"), header, addrs("127.0.0.1", "192.0.2.10"), true},
		"IPv6":              {header, header + row("00000000000000000000000001000000:4EA0", "0A") + row("0000000000000000FFFF00000100007F:4EA0", "0A") + row("00000000000000000000000000000000:4EA0", "0A"), addrs("::1", "127.0.0.1", "::"), true},
		"not listening":     {header + row("0100007F:4EA0", "01") + row("00000000:4EA1", "0A"), header, nil, true},
		"bad row":           {header + "   0: zz\n", header, nil, false},
		"bad address":       {header + row("0100:4EA0", "0A"), header, nil, false},
		"cut row":           {header + strings.TrimSpace(row("0100007F:4EA0", "0A")), header, nil, false},
		"no header":         {row("0100007F:4EA0", "0A"), header, nil, false},
		"bad tcp6":          {header + row("0100007F:4EA0", "0A"), "x\n", nil, false},
	} {
		dir := t.TempDir()
		put(t, filepath.Join(dir, "tcp"), tc.tcp, 0600)
		if tc.tcp6 != "" {
			put(t, filepath.Join(dir, "tcp6"), tc.tcp6, 0600)
		}
		got, err := procListeners(dir, "20128")
		if (err == nil) != tc.ok || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, %v", name, got, err)
		}
	}
	if _, err := procListeners(t.TempDir(), "20128"); err == nil {
		t.Error("a missing tcp table must be an error")
	}
}

// lsof exits 1 without output when nothing listens. Any other failure means
// that the list is unknown.
func TestReadListenersOnMac(t *testing.T) {
	m := New(t.TempDir(), "darwin", true)
	exit := func(code string) error { return osExec.Command("/bin/sh", "-c", "exit "+code).Run() }
	for name, tc := range map[string]struct {
		out string
		err error
		ok  bool
	}{
		"found":          {"p1\nf2\nn127.0.0.1:20128\n", nil, true},
		"none":           {"", exit("1"), true},
		"partial":        {"p1\nf2\nn127.0.0.1:20128\n", exit("1"), false},
		"other exit":     {"", exit("2"), false},
		"does not start": {"", errors.New("missing"), false},
	} {
		var argv string
		m.run = func(_ context.Context, _ []string, bin string, args ...string) (string, error) {
			argv = bin + " " + strings.Join(args, " ")
			return tc.out, tc.err
		}
		if _, err := m.readListeners(t.Context(), "20128"); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
		if argv != "/usr/sbin/lsof -nP -a -iTCP:20128 -sTCP:LISTEN -Fn" {
			t.Errorf("command: %s", argv)
		}
	}
}

// A setup that fails after it saved a new bind leaves the old process running.
// The saved loopback address proves nothing until the service was loaded again.
func TestPendingActivationLeavesBindUnproven(t *testing.T) {
	m, entry, calls := fixture(t, "linux")
	ctx := t.Context()
	if _, err := m.Setup(ctx, "lab", entry, "192.0.2.10", false); err != nil {
		t.Fatal(err)
	}
	local := entry
	local.URL = "http://127.0.0.1:20128/v1"
	local.Providers = map[string]config.GatewayProvider{"credits": {Provider: "anthropic", KeyFile: "~/key"}}
	m.listeners = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	problem := func() string {
		r, err := m.Status(ctx, "lab", local)
		if err != nil || r.BindLoopback == nil || r.Service != "running" {
			t.Fatalf("status: %+v, %v", r, err)
		}
		return providerBindProblem(local, r)
	}
	toggle := filepath.Join(m.home, "reload-fails")
	put(t, toggle, "", 0600)
	if _, err := m.Setup(ctx, "lab", local, "127.0.0.1", false); err == nil {
		t.Fatal("setup must fail with the reload")
	}
	if got := problem(); !strings.Contains(got, "did not finish") {
		t.Fatalf("a pending setup must leave the bind unproven: %q", got)
	}
	status := func() (Report, error) { return m.Status(ctx, "lab", local) }
	target := Target{Name: "lab", Entry: local}
	for _, change := range []func(context.Context, Target, string, func() (Report, error), bool) (WriteResult, error){m.ProviderAdd, m.ProviderRotate} {
		if _, err := change(ctx, target, "credits", status, false); err == nil || !strings.Contains(err.Error(), "did not finish") {
			t.Errorf("add and rotate must refuse before the key is read: %v", err)
		}
	}
	// A restart alone runs the unit that is still loaded.
	if err := m.Control(ctx, "lab", "restart"); err != nil {
		t.Fatal(err)
	}
	if got := problem(); !strings.Contains(got, "did not finish") {
		t.Fatalf("a restart must not settle a pending setup: %q", got)
	}
	if err := os.Remove(toggle); err != nil {
		t.Fatal(err)
	}
	put(t, calls, "", 0600)
	if _, err := m.Install(ctx, "lab", local, "", false); err != nil {
		t.Fatal(err)
	}
	if trace := load(t, calls); !strings.Contains(trace, "daemon-reload") || !strings.Contains(trace, "--user restart") {
		t.Fatalf("install must load the service file again: %s", trace)
	}
	if got := problem(); got != "" {
		t.Fatalf("a finished install must prove the bind: %q", got)
	}
}

// An old process can still be starting when the unit is loaded again. It is up
// right after the check, so enable --now would leave it running.
func TestActivateRestartsATransitionalUnit(t *testing.T) {
	m, entry, calls := fixture(t, "linux")
	ctx := t.Context()
	if _, err := m.Setup(ctx, "lab", entry, "192.0.2.10", false); err != nil {
		t.Fatal(err)
	}
	restarted := func(step string, err error) {
		t.Helper()
		_, after, found := strings.Cut(load(t, calls), "enable --now")
		if err != nil || !found || !strings.Contains(after, "systemctl --user restart") {
			t.Fatalf("%s must restart the starting unit: %v, %s", step, err, load(t, calls))
		}
	}
	starting := func() {
		put(t, calls, "", 0600)
		put(t, filepath.Join(m.home, "activating"), "", 0600)
	}
	starting()
	_, err := m.Setup(ctx, "lab", entry, "127.0.0.1", false)
	restarted("setup", err)
	state, err := m.readState()
	if err != nil {
		t.Fatal(err)
	}
	state.InstallPending = true
	if err := m.writeState(state); err != nil {
		t.Fatal(err)
	}
	starting()
	_, err = m.Install(ctx, "lab", entry, "", false)
	restarted("install", err)
	// A pending install that fails keeps the bind unproven.
	state.InstallPending = true
	if err := m.writeState(state); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(m.home, "reload-fails"), "", 0600)
	if _, err := m.Install(ctx, "lab", entry, "", false); err == nil {
		t.Fatal("install must fail with the reload")
	}
	if state, err := m.readState(); err != nil || !state.InstallPending {
		t.Fatalf("a failed install must keep the pending mark: %+v, %v", state, err)
	}
}

func TestPendingInstallReloadsLaunchAgent(t *testing.T) {
	m, entry, calls := fixture(t, "darwin")
	ctx := t.Context()
	if _, err := m.Setup(ctx, "lab", entry, "", false); err != nil {
		t.Fatal(err)
	}
	state, err := m.readState()
	if err != nil {
		t.Fatal(err)
	}
	state.InstallPending = true
	if err := m.writeState(state); err != nil {
		t.Fatal(err)
	}
	put(t, calls, "", 0600)
	if _, err := m.Install(ctx, "lab", entry, "", false); err != nil {
		t.Fatal(err)
	}
	_, after, found := strings.Cut(load(t, calls), "launchctl bootout")
	if !found || !strings.Contains(after, "launchctl bootstrap") {
		t.Fatalf("install must load the plist again: %s", load(t, calls))
	}
}

// A retried pending install must refuse a loose log before it rewrites the
// service file or loads the service, leaving the pending mark as it was.
func TestPendingInstallRefusesLooseLogBeforeReload(t *testing.T) {
	m, entry, calls := fixture(t, "darwin")
	ctx := t.Context()
	if _, err := m.Setup(ctx, "lab", entry, "", false); err != nil {
		t.Fatal(err)
	}
	state, err := m.readState()
	if err != nil {
		t.Fatal(err)
	}
	state.InstallPending = true
	if err := m.writeState(state); err != nil {
		t.Fatal(err)
	}
	serviceBefore := load(t, m.serviceFile())
	stdout, stderr := m.logFiles()
	for _, path := range []string{stdout, stderr} {
		if err := os.Chmod(path, 0644); err != nil {
			t.Fatal(err)
		}
	}
	put(t, calls, "", 0600)
	if _, err := m.Install(ctx, "lab", entry, "", false); err == nil || !strings.Contains(err.Error(), "not owner-only") {
		t.Fatalf("a loose log must refuse the retried install with the setup message: %v", err)
	}
	if got := load(t, calls); strings.TrimSpace(got) != "" {
		t.Fatalf("a refused install must not run any install step: %s", got)
	}
	if got := load(t, m.serviceFile()); got != serviceBefore {
		t.Fatal("a refused install must not rewrite the service file")
	}
	if state, err := m.readState(); err != nil || !state.InstallPending {
		t.Fatalf("a refused install must keep the pending mark: %+v, %v", state, err)
	}
	for _, path := range []string{stdout, stderr} {
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Install(ctx, "lab", entry, "", false); err != nil {
		t.Fatal(err)
	}
	if _, after, found := strings.Cut(load(t, calls), "launchctl bootout"); !found || !strings.Contains(after, "launchctl bootstrap") {
		t.Fatalf("an owner-only log must finish the retried install: %s", load(t, calls))
	}
	if state, err := m.readState(); err != nil || state.InstallPending {
		t.Fatalf("a finished install must clear the pending mark: %+v, %v", state, err)
	}
}

// The service file is written before the new bind is saved, so a setup that
// stops there must not leave the old bind looking proven.
func TestSetupMarksBindPendingBeforeServiceFile(t *testing.T) {
	m, entry, _ := fixture(t, "linux")
	ctx := t.Context()
	if _, err := m.Setup(ctx, "lab", entry, "127.0.0.1", false); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(m.serviceFile())
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
	if _, err := m.Setup(ctx, "lab", entry, "192.0.2.10", false); err == nil {
		t.Skip("this account can write to a read-only directory")
	}
	if state, err := m.readState(); err != nil || !state.InstallPending || state.Listen != "127.0.0.1" {
		t.Fatalf("the saved bind must be marked pending: %+v, %v", state, err)
	}
}

func TestLaunchAgentStatusDistinguishesMissingFromUnavailable(t *testing.T) {
	m, _, _ := fixture(t, "darwin")
	if got := m.serviceStatus(t.Context()); got != "stopped" {
		t.Fatalf("missing agent: %s", got)
	}
	put(t, filepath.Join(m.home, "manager-unavailable"), "", 0600)
	if got := m.serviceStatus(t.Context()); got != "unavailable" {
		t.Fatalf("unavailable manager: %s", got)
	}
}

func TestUpgradeRequiresBackupOfExistingDatabase(t *testing.T) {
	m, entry, calls := fixture(t, "linux")
	ctx := t.Context()
	entry.DataDir = filepath.Join(m.home, "gateway data")
	if _, err := m.Setup(ctx, "lab", entry, "192.0.2.10", false); err != nil {
		t.Fatal(err)
	}
	database := filepath.Join(entry.DataDir, storageDatabase)
	put(t, database, "fake database", 0600)
	put(t, filepath.Join(m.home, "backup-empty"), "", 0600)
	put(t, calls, "", 0600)
	_, err := m.Install(ctx, "lab", entry, "3.8.55", false)
	trace := load(t, calls)
	if err == nil || !strings.Contains(err.Error(), entry.DataDir) || !strings.Contains(err.Error(), "did not create a database backup") ||
		!strings.Contains(trace, "backup create") || strings.Contains(trace, "npm") || strings.Contains(trace, "restart") {
		t.Fatalf("missing backup did not stop upgrade: %v, %s", err, trace)
	}
	if err := os.Remove(database); err != nil {
		t.Fatal(err)
	}
	put(t, calls, "", 0600)
	result, err := m.Install(ctx, "lab", entry, "3.8.55", false)
	trace = load(t, calls)
	if err != nil || !strings.Contains(result.Detail, "Nothing to back up") || !strings.Contains(result.Detail, entry.DataDir) ||
		result.Installed != "3.8.55" || strings.Contains(trace, "backup create") {
		t.Fatalf("new data directory should be upgradeable without a backup: %+v, %v, %s", result, err, trace)
	}
}

func TestUpgradeBacksUpDatabaseFromServiceDataDirectory(t *testing.T) {
	for _, legacy := range []string{"missing", "empty", "with-db"} {
		t.Run(legacy, func(t *testing.T) {
			m, entry, calls := fixture(t, "linux")
			xdg := filepath.Join(m.home, "omni config")
			xdgDir := filepath.Join(xdg, "omniroute")
			legacyDir := filepath.Join(m.home, ".omniroute")
			t.Setenv("XDG_CONFIG_HOME", xdg)
			put(t, filepath.Join(m.home, "expected-xdg"), xdg, 0600)
			put(t, filepath.Join(xdgDir, storageDatabase), "XDG database", 0600)
			wantDir := xdgDir
			switch legacy {
			case "empty":
				put(t, filepath.Join(legacyDir, "unrelated"), "", 0600)
			case "with-db":
				put(t, filepath.Join(legacyDir, storageDatabase), "legacy database", 0600)
				wantDir = legacyDir
			}
			ctx := t.Context()
			if _, err := m.Setup(ctx, "lab", entry, "192.0.2.10", false); err != nil {
				t.Fatal(err)
			}
			unit := load(t, m.serviceFile())
			if !strings.Contains(unit, `Environment="XDG_CONFIG_HOME=`+xdg+`"`) ||
				strings.Contains(unit, `Environment="DATA_DIR=`) {
				t.Fatalf("unit did not pin the service's XDG environment: %s", unit)
			}
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(m.home, "different shell config"))
			put(t, filepath.Join(m.home, "backup-empty"), "", 0600)
			put(t, calls, "", 0600)
			_, err := m.Install(ctx, "lab", entry, "3.8.55", false)
			trace := load(t, calls)
			if err == nil || !strings.Contains(err.Error(), wantDir) ||
				!strings.Contains(trace, "backup create") || strings.Contains(trace, "npm") {
				t.Fatalf("missing backup should block the upgrade: %v, %s", err, trace)
			}
			if err := os.Remove(filepath.Join(m.home, "backup-empty")); err != nil {
				t.Fatal(err)
			}
			result, err := m.Install(ctx, "lab", entry, "3.8.55", false)
			if err != nil || !strings.Contains(result.Detail, filepath.Join(wantDir, "backups")) {
				t.Fatalf("backup did not use %s: %+v, %v", wantDir, result, err)
			}
		})
	}
}

func TestStatusProbesOriginWhenSupervisorUnavailable(t *testing.T) {
	m, entry, calls := fixture(t, "darwin")
	if _, err := m.Setup(t.Context(), "lab", entry, "", false); err != nil {
		t.Fatal(err)
	}
	m.serviceHome = func() (string, error) { return "", errors.New("enrolled for another user") }
	put(t, calls, "", 0600)
	report, err := m.Status(t.Context(), "lab", entry)
	if err != nil || report.Service != "unavailable" {
		t.Fatalf("service must be unavailable: %+v %v", report, err)
	}
	if !strings.Contains(load(t, calls), "health http://example.invalid:20128/api/monitoring/health") || report.Health == "unknown" {
		t.Fatalf("the origin is probed whatever the supervisor says: %+v %q", report, load(t, calls))
	}
}

// A URL may spell the port with leading zeros, but no socket list does.
func TestSetupSavesThePlainPort(t *testing.T) {
	m, entry, _ := fixture(t, "linux")
	entry.URL = "http://127.0.0.1:020128/v1"
	if _, err := m.Setup(t.Context(), "lab", entry, "127.0.0.1", false); err != nil {
		t.Fatal(err)
	}
	if saved := load(t, filepath.Join(m.home, stateFile)); !strings.Contains(saved, `"port": "20128"`) {
		t.Errorf("the saved port is not plain: %s", saved)
	}
	if unit := load(t, m.serviceFile()); strings.Contains(unit, "020128") {
		t.Errorf("the unit has the padded port: %s", unit)
	}
}

package aigateway

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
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
  test "$OMNIROUTE_CLI_TOKEN" = "fixture-gateway-secret-values" || exit 4
  echo "fixture-gateway-secret-values"
  ;;
health)
  echo "health $OMNIROUTE_BASE_URL" >> "$HOME/calls"
  test ! -f "$HOME/unhealthy" || exit 5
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
  test -f "$HOME/running" || exit 1
  printf 'state = running\nfixture-gateway-secret-values\n'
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
daemon-reload) ;;
enable)
  test "$3 $4" = "--now dot-omniroute.service" || exit 8
  grep -q 'OMNIROUTE_SERVER_HOST=192.0.2.10' "$HOME/.config/systemd/user/dot-omniroute.service" || exit 3
  touch "$HOME/running"
  ;;
restart|start) touch "$HOME/running" ;;
stop) rm -f "$HOME/running" ;;
is-active)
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
	m := New(home, platform, true)
	m.serviceHome = func() (string, error) { return home, nil }
	m.acquire = func(_ context.Context, opts resourceguard.Options) (func(), error) {
		if opts.ScopeKey != "tooling" || !opts.Unbounded {
			t.Fatalf("wrong maintenance admission: %+v", opts)
		}
		return func() {}, nil
	}
	m.waitTimeout, m.waitInterval = time.Second, 10*time.Millisecond
	return m, config.GatewayConfig{Version: "3.8.53", URL: "http://example.invalid:20128/v1"}, calls
}

func TestMacSetupUsesLoopbackAndKeepsSecretOutputPrivate(t *testing.T) {
	m, entry, calls := fixture(t, "darwin")
	ctx := t.Context()
	status, err := m.Status(ctx, "lab", entry)
	if err != nil || status.RunsHere || status.Service != "not-enrolled" || load(t, calls) != "" {
		t.Fatalf("synced config triggered a local operation: %+v, %v", status, err)
	}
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
	if !strings.Contains(got, "systemctl --user daemon-reload\nsystemctl --user enable --now dot-omniroute.service\n") ||
		!strings.Contains(got, "loginctl show-user ") || strings.Contains(got, "autostart") || strings.Contains(got, "enable-linger") {
		t.Fatalf("unexpected Linux commands: %s", got)
	}
	if err := m.Control(ctx, "lab", "stop"); err != nil {
		t.Fatal(err)
	}
	if err := m.Control(ctx, "lab", "start"); err != nil {
		t.Fatal(err)
	}
	events, sources, err := m.Logs("lab")
	if err != nil || len(events) != 3 || events[1].State != "inactive" || events[2].State != "running" ||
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
	put(t, calls, "", 0600)
	if _, err := m.Install(ctx, "lab", entry, "3.8.52", false); err == nil ||
		!strings.Contains(err.Error(), "downgrade") || load(t, calls) != "" {
		t.Fatalf("downgrade was not refused before side effects: %v", err)
	}
	result, err := m.Install(ctx, "lab", entry, "3.8.55", false)
	want := []string{"backup create", "npm install", "systemctl --user restart", "health http://192.0.2.10:20128"}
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

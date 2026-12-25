// Package aigateway manages an explicitly enrolled OmniRoute user service.
package aigateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	osExec "os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/STAIxBWLB/dotfiles/internal/aitooling"
	"github.com/STAIxBWLB/dotfiles/internal/config"
	"github.com/STAIxBWLB/dotfiles/internal/exec"
	"github.com/STAIxBWLB/dotfiles/internal/fileutil"
	"github.com/STAIxBWLB/dotfiles/internal/resourceguard"
)

const (
	stateDir    = ".local/share/dotfiles/ai/gateway"
	stateFile   = stateDir + "/state.json"
	changeLock  = stateDir + "/change.lock"
	defaultPort = "20128"
)

type hostState struct {
	Use            string  `json:"use,omitempty"`
	Gateway        string  `json:"gateway"`
	RunsHere       bool    `json:"runs_here"`
	Listen         string  `json:"listen"`
	Port           string  `json:"port"`
	Scheme         string  `json:"scheme,omitempty"`
	Events         []Event `json:"events,omitempty"`
	DataDir        string  `json:"data_dir,omitempty"`
	XDGConfigHome  *string `json:"xdg_config_home,omitempty"`
	InstallPending bool    `json:"install_pending,omitempty"`
}

type Report struct {
	Schema        string `json:"schema"`
	Gateway       string `json:"gateway"`
	RunsHere      bool   `json:"runs_here"`
	Pin           string `json:"pin"`
	Version       string `json:"version,omitempty"`
	VersionStatus string `json:"version_status"`
	Managed       bool   `json:"managed"`
	Service       string `json:"service"`
	Listen        string `json:"listen,omitempty"`
	BindLoopback  *bool  `json:"bind_loopback,omitempty"`
	Health        string `json:"health"`
	// Checks are the doctor findings; status only reports them.
	Checks []Finding `json:"checks"`
	// port is the enrolled port. With Listen it says which listener
	// BindLoopback describes.
	port string
	// pending is set when the last setup or install did not finish. The
	// running process may then still have an earlier bind.
	pending bool
	// listeners are the addresses that listen on port. listenersRead is false
	// when dot did not read them or could not.
	listeners     []netip.Addr
	listenersRead bool
}

type Manager struct {
	home, platform string
	tooling        *aitooling.Engine
	files          *exec.Runner
	run            func(context.Context, []string, string, ...string) (string, error)
	acquire        func(context.Context, resourceguard.Options) (func(), error)
	waitTimeout    time.Duration
	waitInterval   time.Duration
	serviceHome    func() (string, error)
	healthClient   *http.Client
	mgmtClient     *http.Client
	// listeners returns the addresses with a listening TCP socket on a port.
	listeners func(ctx context.Context, port string) ([]netip.Addr, error)
}

func New(home, platform string, explicitHome bool) *Manager {
	m := &Manager{
		home: home, platform: platform,
		tooling: aitooling.New(aitooling.Options{HomeDir: home, ExplicitHome: explicitHome}),
		files:   exec.NewRunner(false, slog.New(slog.NewTextHandler(io.Discard, nil))),
		run:     command, acquire: resourceguard.Acquire,
		waitTimeout: 60 * time.Second, waitInterval: time.Second,
		serviceHome: currentServiceHome, healthClient: healthHTTP,
	}
	m.listeners = m.readListeners
	return m
}

func currentServiceHome() (string, error) {
	account, err := user.Current()
	if err != nil {
		return "", err
	}
	return account.HomeDir, nil
}

func (m *Manager) checkServiceHome() error {
	home, err := m.serviceHome()
	actual, homeErr := filepath.EvalSymlinks(home)
	selected, selectedErr := filepath.EvalSymlinks(m.home)
	if err != nil || homeErr != nil || selectedErr != nil || !filepath.IsAbs(m.home) || actual != selected {
		return errors.New("service control requires the current user's home. Remove --home or DOTFILES_HOME and retry as that user")
	}
	return nil
}

func command(ctx context.Context, env []string, bin string, args ...string) (string, error) {
	timeout := 15 * time.Second
	if bin == "systemctl" || len(args) > 0 && args[0] == "backup" {
		timeout = 5 * time.Minute
	}
	if bin == "security" {
		// macOS may ask the user to approve the Keychain read.
		timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := osExec.CommandContext(ctx, bin, args...)
	cmd.Env = env
	cmd.WaitDelay = time.Second
	var out, diagnostic strings.Builder
	cmd.Stdout = &boundedOutput{&out}
	launchPrint := bin == "launchctl" && len(args) == 2 && args[0] == "print"
	if launchPrint {
		cmd.Stderr = &boundedOutput{&diagnostic}
	}
	err := cmd.Run()
	if launchPrint && err != nil && launchServiceNotFound(diagnostic.String()) {
		err = errLaunchServiceNotFound
	}
	return out.String(), err
}

const maxOutput = 64 << 10

type boundedOutput struct{ out *strings.Builder }

func (b *boundedOutput) Write(p []byte) (int, error) {
	if limit := maxOutput - b.out.Len(); limit > 0 {
		b.out.Write(p[:min(len(p), limit)])
	}
	return len(p), nil
}

func (m *Manager) readState() (hostState, error) {
	var state hostState
	root, err := os.OpenRoot(m.home)
	if err != nil {
		return state, err
	}
	defer root.Close()
	data, err := fileutil.ReadHomeFile(root, filepath.Join(m.home, stateFile))
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, errors.New("cannot read the local gateway state.json. Check its permissions and retry")
	}
	if json.Unmarshal(data, &state) != nil || state.Use != "" && !config.ValidGatewayName(state.Use) ||
		!state.RunsHere && (state.Use == "" || state.Gateway != "" || state.Listen != "" || state.Port != "") ||
		state.RunsHere && state.Gateway == "" {
		return hostState{}, errors.New("invalid local gateway state.json. Restore it or move it aside and rerun setup")
	}
	if state.RunsHere {
		if _, err := netip.ParseAddr(state.Listen); err != nil || !validPort(state.Port) {
			return hostState{}, errors.New("invalid bind in local gateway state.json. Restore it or move it aside and rerun setup")
		}
		state.Port = plainPort(state.Port)
	}
	return state, nil
}

// plainPort drops leading zeros, which a URL allows. The system lists a port
// without them.
func plainPort(port string) string {
	if n, err := strconv.ParseUint(port, 10, 16); err == nil {
		return strconv.FormatUint(n, 10)
	}
	return port
}

func validPort(port string) bool {
	n, err := strconv.ParseUint(port, 10, 16)
	return err == nil && n != 0
}

func (m *Manager) writeState(state hostState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return m.writeFile(filepath.Join(m.home, stateFile), append(data, '\n'), nil)
}

// Service operations own enrollment and lifecycle fields. Preserve the latest
// machine choice when publishing a service snapshot after work has completed.
func (m *Manager) writeServiceState(state hostState) error {
	latest, err := m.readState()
	if err != nil {
		return err
	}
	state.Use = latest.Use
	return m.writeState(state)
}

func (m *Manager) writeFile(path string, data []byte, owns func([]byte, []byte) bool) error {
	root, err := os.OpenRoot(m.home)
	if err != nil {
		return err
	}
	defer root.Close()
	dir, err := fileutil.HomeDirName(root, filepath.Dir(path))
	if err != nil {
		return err
	}
	if err := root.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("cannot create the parent of %s. Check permissions and retry", path)
	}
	change, err := fileutil.EnsureHomeFile(m.files, root, path, data, 0600, owns)
	if err != nil {
		return fmt.Errorf("cannot write %s. Check that the file and its parent are writable and inside the selected home", path)
	}
	if change.Left {
		return fmt.Errorf("%s is not managed by dot. Move it aside or restore the dot-managed service file, then retry", path)
	}
	return nil
}

func (m *Manager) acquireChange(ctx context.Context) (func(), error) {
	if m.platform != "darwin" && m.platform != "linux" {
		return nil, errors.New("gateway service changes support macOS and Linux. Select a supported host")
	}
	release, err := m.acquire(ctx, resourceguard.Options{HomeDir: m.home, ScopeKey: "tooling", Purpose: "OmniRoute gateway", Unbounded: true})
	if err != nil {
		return nil, err
	}
	// slots.maintenance can admit two changes at once, so this lock is what
	// keeps a service change apart from a provider key on its way and from
	// another writer of state.json.
	unlock, err := m.lockChange()
	if err != nil {
		release()
		return nil, err
	}
	return func() { unlock(); release() }, nil
}

// LockChange serializes a promotion with other changes on this host.
func (m *Manager) LockChange() (func(), error) { return m.lockChange() }

// lockChange takes the exclusive lock of the gateway state directory. The
// kernel drops it when the process ends, so the file may stay behind.
func (m *Manager) lockChange() (func(), error) {
	root, err := os.OpenRoot(m.home)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	path := filepath.Join(m.home, changeLock)
	refused := fmt.Errorf("cannot lock the gateway for this change. Check that %s and its parent are writable and inside the selected home", path)
	dir, err := fileutil.HomeDirName(root, filepath.Dir(path))
	if err != nil {
		return nil, refused
	}
	if err := root.MkdirAll(dir, 0700); err != nil {
		return nil, refused
	}
	f, err := root.OpenFile(filepath.Join(dir, filepath.Base(path)), os.O_CREATE|os.O_RDWR|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, refused
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.New("another gateway setup, install, use, service change or provider key write is running on this machine. Retry when it has finished")
		}
		return nil, refused
	}
	return func() { _ = f.Close() }, nil
}

// ValidateSetup checks the effective bind without acquiring admission or using a service manager.
func (m *Manager) ValidateSetup(name, listen string) error {
	prior, err := m.readState()
	if err != nil {
		return err
	}
	_, err = m.setupListen(prior, name, listen)
	return err
}

func (m *Manager) setupListen(prior hostState, name, listen string) (netip.Addr, error) {
	if prior.RunsHere && prior.Gateway != name {
		return netip.Addr{}, errors.New("another gateway is enrolled on this host. Select the enrolled gateway with --gateway")
	}
	if listen == "" {
		if m.platform == "darwin" {
			listen = "127.0.0.1"
		} else if prior.RunsHere {
			listen = prior.Listen
		}
	}
	ip, err := netip.ParseAddr(listen)
	if err != nil || ip.Zone() != "" {
		return netip.Addr{}, errors.New("gateway bind address is missing or invalid. Pass --listen with an IPv4 or IPv6 address")
	}
	return ip, nil
}

func ValidateVersion(version string) error {
	if !aitooling.StableVersion(version) {
		return errors.New("invalid version. Supply a stable X.Y.Z pin")
	}
	return nil
}

// Setup records the local choice and starts the service using the selected pin.
func (m *Manager) Setup(ctx context.Context, name string, entry config.GatewayConfig, listen string, allowDowngrade bool) (string, error) {
	if err := m.checkServiceHome(); err != nil {
		return "", err
	}
	release, err := m.acquireChange(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	prior, err := m.readState()
	if err != nil {
		return "", err
	}
	ip, err := m.setupListen(prior, name, listen)
	if err != nil {
		return "", err
	}
	base, err := url.Parse(entry.URL)
	if err != nil {
		return "", errors.New("invalid gateway url. Check ai.gateways and retry")
	}
	port := base.Port()
	if port == "" {
		port = defaultPort
	}
	port = plainPort(port)
	next := hostState{Gateway: name, RunsHere: true, Listen: ip.String(), Port: port, Scheme: base.Scheme, DataDir: entry.DataDir, Events: prior.Events, InstallPending: true}
	next.XDGConfigHome = prior.XDGConfigHome
	if next.XDGConfigHome == nil {
		xdg := strings.TrimSpace(config.XDGConfigHome())
		if xdg != "" && (!filepath.IsAbs(xdg) || strings.ContainsFunc(xdg, unicode.IsControl)) {
			return "", errors.New("XDG_CONFIG_HOME must be an absolute path without control characters. Correct it or unset it and rerun setup")
		}
		next.XDGConfigHome = &xdg
	}
	if err := m.checkServiceFile(); err != nil {
		return "", err
	}
	if err := m.checkLogPaths(); err != nil {
		return "", err
	}
	backupState := prior
	if !backupState.RunsHere {
		backupState = next
	}
	installed, err := m.install(ctx, entry.Version, &backupState, prior.RunsHere, allowDowngrade)
	if err != nil {
		return installed.Detail, err
	}
	binary, err := m.tooling.InspectOmniRoute(ctx)
	if err != nil {
		return "", err
	}
	// The service file changes before the saved bind does. Mark the saved bind
	// unproven first, so a stop in between cannot leave the two silently apart.
	if prior.RunsHere {
		backupState.InstallPending = true
		if err := m.writeServiceState(backupState); err != nil {
			return installed.Detail, err
		}
	}
	if err := m.renderService(binary.Path, next); err != nil {
		return installed.Detail, err
	}
	// Record enrollment before activation so a failed first launch is still
	// manageable and a later start cannot bypass the selected bind.
	if err := m.writeServiceState(next); err != nil {
		return installed.Detail, err
	}
	err = m.activate(ctx)
	if err == nil {
		err = m.waitHealthy(ctx, entry, next)
	}
	next.InstallPending = err != nil
	if err := m.recordEvent(ctx, next, "setup", err); err != nil {
		return installed.Detail, err
	}
	return strings.TrimSpace(installed.Detail + "\n" + m.lingerHint(ctx)), nil
}

// Install explicitly installs a pin. A host without enrollment has no
// service to restart, so it can install a missing binary but cannot upgrade
// an existing one until the service has been adopted through setup.
func (m *Manager) Install(ctx context.Context, name string, entry config.GatewayConfig, version string, allowDowngrade bool) (aitooling.ItemResult, error) {
	release, err := m.acquireChange(ctx)
	if err != nil {
		return aitooling.ItemResult{}, err
	}
	defer release()
	if version == "" {
		version = entry.Version
	}
	check, err := m.inspectInstall(ctx, name, version)
	if err != nil {
		return aitooling.ItemResult{}, err
	}
	state := check.state
	pending := state.InstallPending
	reconcile := state.RunsHere && (check.changing || pending)
	if reconcile {
		if err := m.checkServiceHome(); err != nil {
			return aitooling.ItemResult{}, err
		}
		if err := m.requireServiceFile(); err != nil {
			return aitooling.ItemResult{}, err
		}
		if err := m.checkLogPaths(); err != nil {
			return aitooling.ItemResult{}, err
		}
	}
	result, err := m.install(ctx, version, &state, state.RunsHere, allowDowngrade)
	if err != nil || !reconcile {
		return result, err
	}
	if pending {
		// The service file or the loaded service may differ from the saved
		// state, and a restart alone would keep what is loaded.
		err = m.reapply(ctx, state)
	} else {
		err = m.changeService(ctx, "restart")
	}
	if err == nil {
		err = m.waitHealthy(ctx, entry, state)
	}
	state.InstallPending = err != nil
	if err == nil && result.Status == "pinned" {
		result.Status = "reconciled"
	}
	return result, m.recordEvent(ctx, state, "install", err)
}

// reapply writes the service file from the saved state and loads it again.
// Install checks the log paths before any install step runs.
func (m *Manager) reapply(ctx context.Context, state hostState) error {
	binary, err := m.tooling.InspectOmniRoute(ctx)
	if err != nil {
		return err
	}
	if err := m.renderService(binary.Path, state); err != nil {
		return err
	}
	return m.activate(ctx)
}

type installCheck struct {
	state     hostState
	installed string
	changing  bool
}

func (m *Manager) inspectInstall(ctx context.Context, name, version string) (installCheck, error) {
	state, err := m.readState()
	if err != nil {
		return installCheck{}, err
	}
	if state.RunsHere && state.Gateway != name {
		return installCheck{}, errors.New("another gateway is enrolled on this host. Select it before installing a different version")
	}
	binary, err := m.tooling.InspectOmniRoute(ctx)
	if err != nil {
		return installCheck{}, err
	}
	changing := binary.Version != strings.TrimPrefix(version, "v")
	if changing && binary.Path != "" && !state.RunsHere {
		return installCheck{}, errors.New("existing OmniRoute is not enrolled. Run dot ai gateway setup before changing its version")
	}
	return installCheck{state: state, installed: binary.Version, changing: changing}, nil
}

// PreviewInstall checks enrollment and the version transition read-only.
func (m *Manager) PreviewInstall(ctx context.Context, name, version string, allowDowngrade bool) (bool, error) {
	check, err := m.inspectInstall(ctx, name, version)
	if err != nil {
		return false, err
	}
	if err := ValidateVersion(version); err != nil {
		return false, err
	}
	return checkVersionTransition(check.installed, strings.TrimPrefix(version, "v"), allowDowngrade)
}

// PreviewVersionTransition reads the installed version without acquiring
// admission or invoking the installer or service manager.
func (m *Manager) PreviewVersionTransition(ctx context.Context, version string, allowDowngrade bool) (bool, error) {
	if err := ValidateVersion(version); err != nil {
		return false, err
	}
	binary, err := m.tooling.InspectOmniRoute(ctx)
	if err != nil {
		return false, err
	}
	return checkVersionTransition(binary.Version, strings.TrimPrefix(version, "v"), allowDowngrade)
}

func checkVersionTransition(installed, requested string, allowDowngrade bool) (bool, error) {
	downgrade := installed != "" && compareVersion(installed, requested) > 0
	if downgrade && !allowDowngrade {
		return true, errors.New("requested OmniRoute version is a downgrade. Pass --allow-downgrade to proceed with a backup")
	}
	return downgrade, nil
}

func (m *Manager) install(ctx context.Context, version string, state *hostState, persistPending, allowDowngrade bool) (aitooling.ItemResult, error) {
	if err := ValidateVersion(version); err != nil {
		return aitooling.ItemResult{}, err
	}
	version = strings.TrimPrefix(version, "v")
	binary, err := m.tooling.InspectOmniRoute(ctx)
	if err != nil {
		return aitooling.ItemResult{}, err
	}
	var result aitooling.ItemResult
	if _, err := checkVersionTransition(binary.Version, version, allowDowngrade); err != nil {
		return result, err
	}
	if binary.Version != "" && binary.Version != version {
		result.Detail, err = m.backup(ctx, binary.Path, *state)
		if err != nil {
			return result, err
		}
	}
	if persistPending && binary.Version != version && !state.InstallPending {
		state.InstallPending = true
		if err := m.writeServiceState(*state); err != nil {
			return result, err
		}
	}
	installed, err := m.tooling.InstallOmniRoute(ctx, version)
	installed.Detail = result.Detail
	return installed, err
}

func compareVersion(a, b string) int {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := range x {
		x[i], y[i] = strings.TrimLeft(x[i], "0"), strings.TrimLeft(y[i], "0")
		if len(x[i]) != len(y[i]) {
			return len(x[i]) - len(y[i])
		}
		if n := strings.Compare(x[i], y[i]); n != 0 {
			return n
		}
	}
	return 0
}

func (m *Manager) Status(ctx context.Context, name string, entry config.GatewayConfig) (Report, error) {
	report := Report{Schema: "dot.ai.gateway.status/v1", Gateway: name, Pin: entry.Version, Service: "not-enrolled", Health: "unknown"}
	// Refuse a disallowed transport before any request, the anonymous health
	// probe included.
	if err := Preflight(Target{Name: name, Entry: entry}); err != nil {
		return report, err
	}
	state, err := m.readState()
	if err != nil {
		return report, err
	}
	binary, err := m.tooling.InspectOmniRoute(ctx)
	if err != nil {
		return report, err
	}
	report.Managed, report.Version = binary.Managed, binary.Version
	switch binary.Version {
	case "":
		report.VersionStatus = "missing"
	case entry.Version:
		report.VersionStatus = "pinned"
	default:
		report.VersionStatus = "mismatch"
	}
	if state.RunsHere && state.Gateway == name {
		report.RunsHere, report.Listen, report.port, report.pending = true, state.Listen, state.Port, state.InstallPending
		listen, _ := netip.ParseAddr(state.Listen)
		loopback := listen.IsLoopback()
		report.BindLoopback = &loopback
		if err := m.checkServiceHome(); err != nil {
			report.Service = "unavailable"
		} else if err := m.requireServiceFile(); err != nil {
			report.Service = "unavailable"
		} else {
			report.Service = m.serviceStatus(ctx)
		}
		// Only the bind check of a provider key needs the listeners.
		if loopback && report.Service == "running" && slices.ContainsFunc(slices.Collect(maps.Values(entry.Providers)), func(p config.GatewayProvider) bool { return !p.Shared }) {
			found, err := m.listeners(ctx, state.Port)
			report.listeners, report.listenersRead = found, err == nil
		}
		// The origin is probed whatever the supervisor reports: a supervisor
		// that cannot be queried says nothing about the gateway's health.
	} else {
		state = hostState{}
	}
	report.Health = "unhealthy"
	// Status and doctor read health at the configured origin; the saved
	// listener is for lifecycle readiness only.
	if m.healthy(ctx, entry, hostState{}) {
		report.Health = "healthy"
	}
	return report, nil
}

// ResolveServiceGateway uses enrollment for setup and install when the caller
// does not specify a gateway. A fresh host uses the synced default.
func (m *Manager) ResolveServiceGateway(settings config.GatewaysConfig, name string) (Target, error) {
	if name == "" {
		state, err := m.readState()
		if err != nil {
			return Target{}, err
		}
		name = state.Gateway
	}
	name, entry, err := settings.Resolve(name)
	return Target{Name: name, Entry: entry}, err
}

// EnrolledGateway selects the local service without relying on synced definitions.
func (m *Manager) EnrolledGateway(name string) (string, error) {
	state, err := m.readState()
	if err != nil {
		return "", err
	}
	if !state.RunsHere || name != "" && state.Gateway != name {
		return "", errors.New("gateway is not enrolled on this host. Select the enrolled gateway or run dot ai gateway setup")
	}
	return state.Gateway, nil
}

func (m *Manager) Control(ctx context.Context, name, action string) error {
	if err := m.checkServiceHome(); err != nil {
		return err
	}
	release, err := m.acquireChange(ctx)
	if err != nil {
		return err
	}
	defer release()
	state, err := m.readState()
	if err != nil {
		return err
	}
	if !state.RunsHere || state.Gateway != name {
		return errors.New("gateway is not enrolled on this host. Run dot ai gateway setup first")
	}
	if err := m.requireServiceFile(); err != nil {
		return err
	}
	err = m.changeService(ctx, action)
	if err == nil && action == "restart" {
		err = m.waitHealthy(ctx, config.GatewayConfig{}, state)
	}
	return m.recordEvent(ctx, state, action, err)
}

func (m *Manager) waitHealthy(ctx context.Context, entry config.GatewayConfig, state hostState) error {
	ctx, cancel := context.WithTimeout(ctx, m.waitTimeout)
	defer cancel()
	ticker := time.NewTicker(m.waitInterval)
	defer ticker.Stop()
	for {
		if m.serviceStatus(ctx) == "running" && m.healthy(ctx, entry, state) {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.New("OmniRoute did not become healthy. Inspect dot ai gateway status and logs before retrying")
		case <-ticker.C:
		}
	}
}

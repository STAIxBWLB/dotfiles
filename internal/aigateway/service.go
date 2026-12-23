package aigateway

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"net/netip"
	"os"
	osExec "os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/STAIxBWLB/dotfiles/internal/fileutil"
)

const (
	launchLabel = "io.dotfiles.omniroute"
	unitName    = "dot-omniroute.service"
	serviceMark = "Managed by dot ai gateway"
	logDir      = ".local/log/dotfiles"
)

func (m *Manager) serviceFile() string {
	if m.platform == "darwin" {
		return filepath.Join(m.home, "Library", "LaunchAgents", launchLabel+".plist")
	}
	return filepath.Join(m.home, ".config", "systemd", "user", unitName)
}

func ownsService(data []byte) bool {
	return bytes.HasPrefix(data, []byte("# "+serviceMark+"\n")) ||
		bytes.HasPrefix(data, []byte("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!-- "+serviceMark+" -->\n"))
}

func (m *Manager) checkServiceFile() error {
	return m.inspectServiceFile(true)
}

func (m *Manager) requireServiceFile() error {
	return m.inspectServiceFile(false)
}

func (m *Manager) inspectServiceFile(absentOK bool) error {
	root, err := os.OpenRoot(m.home)
	if err != nil {
		return err
	}
	defer root.Close()
	path := m.serviceFile()
	data, err := fileutil.ReadHomeFile(root, path)
	if absentOK && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !ownsService(data) {
		return fmt.Errorf("cannot use %s as a dot-managed gateway service file. Move a conflicting file aside and rerun gateway setup", path)
	}
	return nil
}

func (m *Manager) logFiles() (string, string) {
	return filepath.Join(m.home, logDir, "omniroute.out.log"), filepath.Join(m.home, logDir, "omniroute.err.log")
}

func (m *Manager) checkLogPaths() error {
	if m.platform != "darwin" {
		return nil
	}
	root, err := os.OpenRoot(m.home)
	if err != nil {
		return err
	}
	defer root.Close()
	stdout, stderr := m.logFiles()
	for _, path := range []string{stdout, stderr} {
		if err := fileutil.ValidateHomeFile(root, path); err != nil {
			return fmt.Errorf("cannot use gateway log %s. Use an owner-only regular file inside the selected home", path)
		}
		if info, err := os.Stat(path); err == nil && info.Mode().Perm()&0077 != 0 {
			return fmt.Errorf("gateway log %s is not owner-only. Restrict its permissions and rerun setup", path)
		}
	}
	return nil
}

func (m *Manager) prepareLogs() error {
	root, err := os.OpenRoot(m.home)
	if err != nil {
		return err
	}
	defer root.Close()
	stdout, stderr := m.logFiles()
	dir, err := fileutil.HomeDirName(root, filepath.Dir(stdout))
	if err != nil {
		return err
	}
	if err := root.MkdirAll(dir, 0700); err != nil {
		return err
	}
	for _, path := range []string{stdout, stderr} {
		if err := fileutil.ValidateHomeFile(root, path); err != nil {
			return err
		}
		file, err := root.OpenFile(filepath.Join(dir, filepath.Base(path)), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		if err := file.Close(); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) renderService(bin string, state hostState) error {
	if !filepath.IsAbs(bin) {
		return errors.New("OmniRoute binary path is missing or relative. Install the selected pin and rerun setup")
	}
	pathEnv := filepath.Dir(bin) + ":/usr/local/bin:/usr/bin:/bin"
	if node := m.tooling.FindExecutable("node"); node != "" {
		if resolved, err := filepath.EvalSymlinks(node); err == nil && filepath.IsAbs(resolved) {
			pathEnv = filepath.Dir(resolved) + ":" + pathEnv
		}
	}
	env := []serviceEnv{{"HOME", m.home}, {"PATH", pathEnv}, {"OMNIROUTE_SERVER_HOST", state.Listen}}
	if state.XDGConfigHome != nil {
		env = append(env, serviceEnv{"XDG_CONFIG_HOME", *state.XDGConfigHome})
	}
	if state.DataDir != "" {
		env = append(env, serviceEnv{"DATA_DIR", state.DataDir})
	}
	args := []string{bin, "serve", "--no-open", "--no-tray", "--port", state.Port}
	for _, text := range []string{bin, m.home, pathEnv, state.DataDir} {
		if strings.ContainsFunc(text, unicode.IsControl) {
			return errors.New("gateway path contains a control character. Select a plain absolute path and rerun setup")
		}
	}
	var data []byte
	if m.platform == "darwin" {
		if err := m.prepareLogs(); err != nil {
			return fmt.Errorf("cannot prepare the gateway logs under %s. Check permissions and retry", filepath.Join(m.home, logDir))
		}
		stdout, stderr := m.logFiles()
		data = launchAgent(args, env, stdout, stderr)
	} else {
		data = systemdUnit(args, env)
	}
	return m.writeFile(m.serviceFile(), data, func(old, _ []byte) bool { return ownsService(old) })
}

type serviceEnv struct{ key, value string }

func launchAgent(args []string, env []serviceEnv, stdout, stderr string) []byte {
	var buf bytes.Buffer
	field := func(key, value string) {
		fmt.Fprintf(&buf, "<key>%s</key><string>", key)
		_ = xml.EscapeText(&buf, []byte(value))
		buf.WriteString("</string>\n")
	}
	fmt.Fprintf(&buf, "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!-- %s -->\n", serviceMark)
	buf.WriteString("<plist version=\"1.0\"><dict>\n")
	field("Label", launchLabel)
	buf.WriteString("<key>RunAtLoad</key><true/>\n<key>ProgramArguments</key><array>\n")
	for _, arg := range args {
		buf.WriteString("<string>")
		_ = xml.EscapeText(&buf, []byte(arg))
		buf.WriteString("</string>\n")
	}
	buf.WriteString("</array>\n<key>EnvironmentVariables</key><dict>\n")
	for _, pair := range env {
		field(pair.key, pair.value)
	}
	buf.WriteString("</dict>\n")
	field("StandardOutPath", stdout)
	field("StandardErrorPath", stderr)
	buf.WriteString("</dict></plist>\n")
	return buf.Bytes()
}

func systemdUnit(args []string, env []serviceEnv) []byte {
	var buf strings.Builder
	fmt.Fprintf(&buf, "# %s\n[Unit]\nDescription=Dotfiles OmniRoute gateway\nAfter=network-online.target\n\n", serviceMark)
	buf.WriteString("[Service]\nType=notify\nNotifyAccess=all\nTimeoutStartSec=300\nRestart=on-failure\n")
	buf.WriteString("ExecStart=")
	for i, arg := range args {
		if i == 0 {
			arg = ":" + arg
		} else {
			buf.WriteByte(' ')
		}
		buf.WriteString(systemdString(arg))
	}
	buf.WriteByte('\n')
	hasData := false
	for _, pair := range env {
		fmt.Fprintf(&buf, "Environment=%s\n", systemdString(pair.key+"="+pair.value))
		hasData = hasData || pair.key == "DATA_DIR"
	}
	if !hasData {
		buf.WriteString("UnsetEnvironment=DATA_DIR\n")
	}
	buf.WriteString("StandardOutput=journal\nStandardError=journal\n\n[Install]\nWantedBy=default.target\n")
	return []byte(buf.String())
}

func systemdString(value string) string {
	return strconv.Quote(strings.ReplaceAll(value, "%", "%%"))
}

func (m *Manager) managerEnv() []string {
	env := []string{"HOME=" + m.home, "PATH=" + os.Getenv("PATH"), "LC_ALL=C"}
	for _, key := range []string{"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "TMPDIR"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func (m *Manager) managerCommand(ctx context.Context, bin string, args ...string) (string, error) {
	return m.run(ctx, m.managerEnv(), bin, args...)
}

func launchDomain() string { return "gui/" + strconv.Itoa(os.Getuid()) }
func launchTarget() string { return launchDomain() + "/" + launchLabel }

var errLaunchServiceNotFound = errors.New("launchd service not found")

func launchServiceNotFound(diagnostic string) bool {
	for line := range strings.SplitSeq(diagnostic, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), `Could not find service "`+launchLabel+`" in domain `) {
			return true
		}
	}
	return false
}

func (m *Manager) activate(ctx context.Context) error {
	if m.platform == "linux" {
		if _, err := m.managerCommand(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
			return errors.New("cannot reload the systemd user manager. Check that the user session is running and rerun setup")
		}
		// Read the state after the reload: a unit at rest now can only start
		// with the new definition. Any other state, activating included, may
		// belong to a process with the old one.
		state := m.serviceStatus(ctx)
		if _, err := m.managerCommand(ctx, "systemctl", "--user", "enable", "--now", unitName); err != nil {
			return errors.New("cannot enable the OmniRoute user service. Check systemctl --user status and rerun setup")
		}
		// enable --now leaves an already-active unit running with its old
		// environment. Restart it so setup also applies a changed bind or pin.
		if state != "inactive" && state != "failed" {
			return m.changeService(ctx, "restart")
		}
		return nil
	}
	_, err := m.managerCommand(ctx, "launchctl", "print", launchTarget())
	if err != nil && !errors.Is(err, errLaunchServiceNotFound) {
		return errors.New("cannot query the OmniRoute LaunchAgent. Check the current graphical login and retry")
	}
	if err == nil {
		if err := m.changeService(ctx, "stop"); err != nil {
			return err
		}
	}
	return m.bootstrap(ctx)
}

func (m *Manager) bootstrap(ctx context.Context) error {
	if _, err := m.managerCommand(ctx, "launchctl", "bootstrap", launchDomain(), m.serviceFile()); err != nil {
		return errors.New("cannot load the OmniRoute LaunchAgent. Check the current graphical login and rerun setup")
	}
	return nil
}

func (m *Manager) changeService(ctx context.Context, action string) error {
	switch action {
	case "start", "stop", "restart":
	default:
		return errors.New("invalid gateway service action. Use start, stop, or restart")
	}
	var err error
	if m.platform == "linux" {
		_, err = m.managerCommand(ctx, "systemctl", "--user", action, unitName)
	} else if action == "stop" {
		_, err = m.managerCommand(ctx, "launchctl", "bootout", launchTarget())
	} else {
		if _, err := m.managerCommand(ctx, "launchctl", "print", launchTarget()); err != nil {
			if errors.Is(err, errLaunchServiceNotFound) {
				return m.bootstrap(ctx)
			}
			return errors.New("cannot query the OmniRoute LaunchAgent. Check the current graphical login and retry")
		}
		args := []string{"kickstart"}
		if action == "restart" {
			args = append(args, "-k")
		}
		_, err = m.managerCommand(ctx, "launchctl", append(args, launchTarget())...)
	}
	if err != nil {
		return fmt.Errorf("cannot %s the OmniRoute service. Check the user service manager and retry", action)
	}
	return nil
}

func (m *Manager) serviceStatus(ctx context.Context) string {
	if m.platform == "linux" {
		out, _ := m.managerCommand(ctx, "systemctl", "--user", "is-active", unitName)
		switch strings.TrimSpace(out) {
		case "active":
			return "running"
		case "inactive", "failed", "activating", "deactivating":
			return strings.TrimSpace(out)
		default:
			return "unavailable"
		}
	}
	out, err := m.managerCommand(ctx, "launchctl", "print", launchTarget())
	if errors.Is(err, errLaunchServiceNotFound) {
		return "stopped"
	}
	if err != nil {
		return "unavailable"
	}
	switch launchdState(out) {
	case "running":
		return "running"
	case "":
		return "unavailable"
	}
	return "stopped"
}

// launchdState reads the job's own state from launchctl print, which indents
// it by one tab. Nested blocks, such as the environment and the sockets, are
// indented further and can hold the same text. A dump without exactly one such
// line is ambiguous and gives "".
func launchdState(out string) string {
	state, found := "", 0
	for line := range strings.Lines(out) {
		if value, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "\tstate = "); ok {
			state = value
			found++
		}
	}
	if found != 1 {
		return ""
	}
	return state
}

func (m *Manager) lingerHint(ctx context.Context) string {
	if m.platform != "linux" {
		return ""
	}
	// The numeric uid addresses the current account without trusting USER
	// or putting an unquoted environment value into a shell command.
	user := strconv.Itoa(os.Getuid())
	out, err := m.managerCommand(ctx, "loginctl", "show-user", user, "-p", "Linger")
	if err != nil || strings.TrimSpace(out) != "Linger=yes" {
		return "To enable the gateway at boot without login, run sudo loginctl enable-linger " + user
	}
	return ""
}

// readListeners returns the addresses with a listening TCP socket on port. The
// saved bind address says what dot wrote. A drop-in, an edited unit or plist or
// an old process can bind elsewhere, and only the sockets show that.
func (m *Manager) readListeners(ctx context.Context, port string) ([]netip.Addr, error) {
	if m.platform == "linux" {
		return procListeners("/proc/net", port)
	}
	out, err := m.managerCommand(ctx, "/usr/sbin/lsof", "-nP", "-a", "-iTCP:"+port, "-sTCP:LISTEN", "-Fn")
	var exit *osExec.ExitError
	if out == "" && errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil, nil // lsof found no listener
	}
	if err != nil {
		return nil, err
	}
	return parseLsof(out, port)
}

var errListeners = errors.New("unexpected listener list")

// parseLsof reads lsof -Fn output: p<pid>, f<fd> and n<address>:<port> lines.
func parseLsof(out, port string) ([]netip.Addr, error) {
	// command keeps only this much, so a longer list may have lost its end.
	if len(out) >= maxOutput || out != "" && !strings.HasSuffix(out, "\n") {
		return nil, errListeners
	}
	var found []netip.Addr
	for line := range strings.Lines(out) {
		line = strings.TrimSuffix(line, "\n")
		name, ok := strings.CutPrefix(line, "n")
		if !ok {
			if strings.HasPrefix(line, "p") || strings.HasPrefix(line, "f") {
				continue
			}
			return nil, errListeners
		}
		i := strings.LastIndexByte(name, ':')
		if i < 0 || !validPort(name[i+1:]) {
			return nil, errListeners
		}
		if name[i+1:] != port {
			continue
		}
		host := strings.TrimSuffix(strings.TrimPrefix(name[:i], "["), "]")
		if host == "*" {
			host = "0.0.0.0"
		}
		addr, err := netip.ParseAddr(host)
		if err != nil {
			return nil, errListeners
		}
		found = append(found, addr.Unmap())
	}
	return found, nil
}

// procListeners reads the tcp and tcp6 tables in dir. A kernel without IPv6
// has no tcp6.
func procListeners(dir, port string) ([]netip.Addr, error) {
	var found []netip.Addr
	for _, name := range []string{"tcp", "tcp6"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if name == "tcp6" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		addrs, err := parseProcNet(string(data), port)
		if err != nil {
			return nil, err
		}
		found = append(found, addrs...)
	}
	return found, nil
}

func parseProcNet(table, port string) ([]netip.Addr, error) {
	header, rows, ok := strings.Cut(table, "\n")
	if !ok || !strings.Contains(header, "local_address") || rows != "" && !strings.HasSuffix(rows, "\n") {
		return nil, errListeners
	}
	var found []netip.Addr
	for line := range strings.Lines(rows) {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			return nil, errListeners
		}
		host, hexPort, _ := strings.Cut(fields[1], ":")
		raw, hostErr := hex.DecodeString(host)
		number, portErr := strconv.ParseUint(hexPort, 16, 16)
		if hostErr != nil || portErr != nil || len(raw) != 4 && len(raw) != 16 {
			return nil, errListeners
		}
		const listening = "0A"
		if fields[3] != listening || strconv.FormatUint(number, 10) != port {
			continue
		}
		// The kernel prints each 32-bit word as a number in host byte order.
		for i := 0; i < len(raw); i += 4 {
			binary.NativeEndian.PutUint32(raw[i:], binary.BigEndian.Uint32(raw[i:]))
		}
		addr, _ := netip.AddrFromSlice(raw)
		found = append(found, addr.Unmap())
	}
	return found, nil
}

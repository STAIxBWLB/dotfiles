package remote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	osexec "os/exec"
)

// SSH connection reuse (#677) is opt-in through remote.ssh_reuse. When on,
// every ssh dot starts for remote work, the remote shell rsync uses and the
// ssh Git pushes through carry the same OpenSSH multiplexing options, so one
// authenticated connection per destination serves a whole run or verify.
//
// The options keep BatchMode and strict host checking as they are, add no
// trust, and never change a command after it has been dispatched: when reuse
// is unavailable before dispatch (no private socket directory, a socket path
// too long for the platform), ordinary ssh runs instead.

// sshReuseMax is the longest socket path the transport accepts. OpenSSH
// creates the master socket as <ControlPath>.<16 random chars>, and the
// sun_path limit is 104 bytes on macOS (108 on Linux).
const sshReuseMax = 104

// sshReusePersist bounds how long an idle master stays up after the last
// session closes.
const sshReusePersist = "60s"

// sshReuseConnectTimeout bounds the master's TCP connect, in seconds.
const sshReuseConnectTimeout = "10"

// sshReuse rewrites transport argv. A nil *sshReuse leaves argv unchanged.
type sshReuse struct {
	// dir holds the sockets: owner-only, never a link, no blank or shell
	// metacharacter, since rsync and Git split their ssh command on spaces.
	dir string
	// external lists destinations whose own OpenSSH configuration already
	// sets ControlMaster or ControlPath; dot adds nothing for them, so no
	// master nests inside the user's.
	external map[string]bool
	// hosts are the configured ssh destinations reuse applies to.
	hosts map[string]bool
	// probe reports a destination's own multiplexing (ssh -G); start opens
	// the detached master. Both run at most once per destination, on its
	// first command, so a command that touches no host costs nothing.
	probe func(ctx context.Context, dest string) bool
	start func(ctx context.Context, argv []string) bool
	// alive runs `ssh -O check` against dest's socket: a master left by an
	// earlier dot within ControlPersist must be joined, never replaced.
	alive func(ctx context.Context, argv []string) bool
	// resolve names dest's effective destination (ssh -G), keying the
	// start lock so aliases of one host serialize; "" falls back to dest.
	resolve func(ctx context.Context, dest string) string
	mu      sync.Mutex
	ready   map[string]*reuseEntry
}

// options are the ssh -o settings that turn reuse on. %C is OpenSSH's hash
// of local host, remote host, port, user and jump: one socket per effective
// destination, a fixed short length whatever the alias.
func (s *sshReuse) options() []string {
	// Commands only join a master (ControlMaster=no). They never become one:
	// a master forked by a captured command could keep its output pipe open
	// on older OpenSSH, so the master is started separately with no pipes.
	// With no usable socket, ssh connects directly.
	return []string{
		"-o", "ControlMaster=no",
		"-o", "ControlPath=" + filepath.Join(s.dir, "%C"),
	}
}

// masterArgv opens a detached master for dest: authenticated, then
// backgrounded (-f -N), idle-bounded by ControlPersist.
func (s *sshReuse) masterArgv(dest string) []string {
	// ConnectTimeout bounds an unreachable host, as job transports do, so a
	// dead host does not hold the first command for the full start timeout.
	return []string{"ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=" + sshReuseConnectTimeout, "-o", "ControlMaster=yes",
		"-o", "ControlPath=" + filepath.Join(s.dir, "%C"), "-o", "ControlPersist=" + sshReusePersist,
		"-f", "-N", dest}
}

// lockDest takes an exclusive flock on the lock file for dest's effective
// destination and returns its release. Without a lock file the start goes
// ahead unlocked: the lock prevents a leaked duplicate, never a command.
func (s *sshReuse) lockDest(ctx context.Context, dest string) func() {
	// Two aliases for one effective destination share a %C socket, so the
	// lock is keyed by what %C hashes (user, host, port, jump), not by the
	// alias. Other destinations keep their own lock and never wait.
	key := dest
	if s.resolve != nil {
		if k := s.resolve(ctx, dest); k != "" {
			key = k
		}
	}
	sum := sha256.Sum256([]byte(key))
	f, err := os.OpenFile(filepath.Join(s.dir, hex.EncodeToString(sum[:8])+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return func() {}
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return func() {}
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}
}

// checkArgv asks the master on dest's socket whether it is alive.
func (s *sshReuse) checkArgv(dest string) []string {
	return []string{"ssh", "-o", "ControlPath=" + filepath.Join(s.dir, "%C"), "-O", "check", dest}
}

// ensure starts dest's master once. false means leave this command alone:
// the destination multiplexes on its own, or no master could start, so the
// command runs as ordinary ssh.
func (s *sshReuse) ensure(ctx context.Context, dest string) bool {
	// One entry per destination: its probe and master start run once, and a
	// slow destination never holds up another (pool probes run in parallel).
	s.mu.Lock()
	e := s.ready[dest]
	if e == nil {
		e = &reuseEntry{}
		s.ready[dest] = e
	}
	s.mu.Unlock()
	e.once.Do(func() {
		if s.probe != nil && s.probe(ctx, dest) {
			return
		}
		// An earlier or concurrent dot may hold the socket already; its master
		// serves this command too. Starting another with ControlMaster=yes
		// would not join it: OpenSSH finds the socket taken, disables
		// multiplexing and leaves a session-less -f -N connection that
		// ControlPersist never ends. A failed start only means direct ssh.
		// Another dot process may start the same master at the same moment.
		// A file lock per effective destination serializes check-then-start across
		// processes, so the loser joins the winner's master.
		unlock := s.lockDest(ctx, dest)
		defer unlock()
		if s.alive != nil && s.alive(ctx, s.checkArgv(dest)) {
			e.ok = true
			return
		}
		if s.start != nil {
			s.start(ctx, s.masterArgv(dest))
		}
		e.ok = true
	})
	return e.ok
}

type reuseEntry struct {
	once sync.Once
	ok   bool
}

// destOf returns the configured destination argv talks to, or "".
func (s *sshReuse) destOf(argv []string) string {
	for _, a := range argv {
		host, _, _ := strings.Cut(a, ":")
		if s.hosts[a] {
			return a
		}
		if strings.Contains(a, ":") && s.hosts[host] {
			return host
		}
	}
	return ""
}

// newSSHReuse prepares the socket directory, or returns nil with the reason
// reuse is off, so the caller runs ordinary ssh.
func newSSHReuse(base string, uid int) (*sshReuse, error) {
	dir := filepath.Join(base, fmt.Sprintf("dot-ssh-%d", uid))
	if strings.ContainsAny(dir, " \t\n'\"\\$`;&|<>*?[]#~%") {
		return nil, fmt.Errorf("ssh reuse is off: the socket directory %s holds a character ssh option strings cannot carry. Set remote.ssh_reuse to false to silence this", dir)
	}
	if len(dir)+1+40+17 > sshReuseMax {
		return nil, fmt.Errorf("ssh reuse is off: socket paths under %s would exceed %d bytes. Set remote.ssh_reuse to false to silence this", dir, sshReuseMax)
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return nil, fmt.Errorf("ssh reuse is off: creating %s: %w. Make %s writable, or set remote.ssh_reuse to false", dir, err, base)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, fmt.Errorf("ssh reuse is off: %w. Remove %s, or set remote.ssh_reuse to false", err, dir)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o700 || !ok || int(st.Uid) != uid {
		return nil, fmt.Errorf("ssh reuse is off: %s is not a directory private to this user. Remove it, or run chmod 700 %s if you own it, or set remote.ssh_reuse to false", dir, dir)
	}
	return &sshReuse{dir: dir, external: map[string]bool{}, hosts: map[string]bool{}, ready: map[string]*reuseEntry{}}, nil
}

// apply returns argv with the reuse options for the three transports dot
// starts: ssh itself, rsync's remote shell and Git's GIT_SSH_COMMAND.
// Anything else, and any argv naming a destination with its own
// multiplexing, comes back unchanged.
func (s *sshReuse) apply(argv []string) []string {
	if s == nil || len(argv) == 0 || s.namesExternal(argv) {
		return argv
	}
	// A port forward opened through a master belongs to the master and would
	// outlive the run by ControlPersist, so a run with -L uses its own
	// connection.
	if argv[0] == "ssh" && slices.Contains(argv, "-L") {
		return argv
	}
	opts := s.options()
	switch {
	case argv[0] == "ssh":
		return append(append([]string{"ssh"}, opts...), argv[1:]...)
	case filepath.Base(argv[0]) == "rsync":
		out := append([]string{}, argv...)
		for i := 1; i+1 < len(out); i++ {
			if out[i] == "-e" && strings.HasPrefix(out[i+1], "ssh") {
				out[i+1] += " " + strings.Join(opts, " ")
				return out
			}
		}
		// RSYNC_RSH is the user's remote shell when no -e is given. Build on
		// it when it is plain ssh; any other shell, or ssh options that change
		// the connection, are left alone.
		if rsh := os.Getenv("RSYNC_RSH"); rsh != "" {
			if rsh != "ssh" && !strings.HasPrefix(rsh, "ssh ") || changesTransport(rsh) {
				return argv
			}
			return append([]string{argv[0], "-e", rsh + " " + strings.Join(opts, " ")}, argv[1:]...)
		}
		// rsync's default remote shell is plain ssh; name it with the options.
		return append([]string{argv[0], "-e", "ssh " + strings.Join(opts, " ")}, argv[1:]...)
	case argv[0] == "env":
		out := append([]string{}, argv...)
		for i, a := range out {
			if v, ok := strings.CutPrefix(a, "GIT_SSH_COMMAND="); ok && strings.HasPrefix(v, "ssh") {
				out[i] = a + " " + strings.Join(opts, " ")
				return out
			}
		}
	}
	return argv
}

func (s *sshReuse) namesExternal(argv []string) bool {
	for _, a := range argv {
		dest, _, _ := strings.Cut(a, ":")
		if s.external[a] || s.external[dest] {
			return true
		}
	}
	return false
}

// reuseExecer wraps an Execer so every command it starts goes through apply.
func reuseExecer(s *sshReuse, next Execer) Execer {
	return func(ctx context.Context, argv []string, in io.Reader, out, errOut io.Writer) (int, syscall.Signal, error) {
		dest := s.destOf(argv)
		if dest == "" || !s.ensure(ctx, dest) {
			return next(ctx, argv, in, out, errOut)
		}
		// A master at MaxSessions refuses the session before the remote
		// command starts, and OpenSSH's mux client then falls back to a
		// direct connection on its own (ssh.c: a muxclient() that returns
		// means multiplexing failed). dot never replays a command: a 255 may
		// come from the remote command itself.
		return next(ctx, s.apply(argv), in, out, errOut)
	}
}

// EnableSSHReuse turns connection reuse on for these deps when the config
// opts in. Nothing runs here: each destination is probed (ssh -G) and its
// master started on its first command. The returned note says why reuse
// stayed off, for the caller to show.
func (d *Deps) EnableSSHReuse(cfg Config) string {
	if !cfg.SSHReuse {
		return ""
	}
	s, err := newSSHReuse("/tmp", os.Getuid())
	if err != nil {
		return err.Error() + ". Commands use ordinary ssh"
	}
	for _, h := range cfg.Hosts {
		s.hosts[h.SSH] = true
	}
	s.probe = ExternalMultiplexing
	s.start = startDetached
	s.alive = checkMaster
	s.resolve = EffectiveDestination
	d.reuse = s
	return ""
}

// startDetached runs argv with no pipes, so a backgrounded master holds
// nothing dot waits on, and bounds it to the master's own setup.
func startDetached(ctx context.Context, argv []string) bool {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return osexec.CommandContext(ctx, argv[0], argv[1:]...).Run() == nil // #nosec G204 -- dot's own ssh argv
}

// checkMaster reports whether a master answers on the socket argv names.
func checkMaster(ctx context.Context, argv []string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return osexec.CommandContext(ctx, argv[0], argv[1:]...).Run() == nil // #nosec G204 -- dot's own ssh argv
}

// ExternalMultiplexing reports whether `ssh -G dest` shows a ControlMaster or
// ControlPath the user configured, so dot does not nest a master in it.
func ExternalMultiplexing(ctx context.Context, dest string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := osexec.CommandContext(ctx, "ssh", "-G", dest).Output() // #nosec G204 -- dest is a configured ssh destination
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), " ")
		if (k == "controlmaster" && v != "false" && v != "no") || (k == "controlpath" && v != "none" && v != "") {
			return true
		}
	}
	return false
}

// EffectiveDestination returns the user, host name, port and jump host
// `ssh -G dest` resolves, the inputs %C hashes besides the local host, or ""
// when ssh -G fails.
func EffectiveDestination(ctx context.Context, dest string) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := osexec.CommandContext(ctx, "ssh", "-G", dest).Output() // #nosec G204 -- dest is a configured ssh destination
	if err != nil {
		return ""
	}
	return effectiveFromG(string(out))
}

// effectiveFromG picks the %C inputs out of ssh -G output.
func effectiveFromG(out string) string {
	got := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch k {
		case "user", "hostname", "port", "proxyjump":
			got[k] = v
		}
	}
	if got["hostname"] == "" {
		return ""
	}
	return got["user"] + "@" + got["hostname"] + ":" + got["port"] + " " + got["proxyjump"]
}

// changesTransport reports whether an RSYNC_RSH command carries ssh options
// that change the connection: port, config file, identity, user, jump host,
// control socket, bind address, cipher, address family or any -o. The master
// is started for the plain destination, so joining it would silently drop
// those options; such a transport is left unchanged.
func changesTransport(shell string) bool {
	fields := strings.Fields(shell)
	for _, f := range fields[1:] {
		if !strings.HasPrefix(f, "-") || strings.HasPrefix(f, "--") {
			continue
		}
		if strings.ContainsAny(f[1:], "pFiloJSbcmBDRW46") {
			return true
		}
	}
	return false
}

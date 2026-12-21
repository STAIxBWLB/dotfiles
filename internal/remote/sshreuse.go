package remote

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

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

// sshReuse rewrites transport argv. A nil *sshReuse leaves argv unchanged.
type sshReuse struct {
	// dir holds the sockets: owner-only, never a link, no blank or shell
	// metacharacter, since rsync and Git split their ssh command on spaces.
	dir string
	// external lists destinations whose own OpenSSH configuration already
	// sets ControlMaster or ControlPath; dot adds nothing for them, so no
	// master nests inside the user's.
	external map[string]bool
}

// options are the ssh -o settings that turn reuse on. %C is OpenSSH's hash
// of local host, remote host, port, user and jump: one socket per effective
// destination, a fixed short length whatever the alias.
func (s *sshReuse) options() []string {
	return []string{
		"-o", "ControlMaster=auto",
		"-o", "ControlPath=" + filepath.Join(s.dir, "%C"),
		"-o", "ControlPersist=" + sshReusePersist,
	}
}

// newSSHReuse prepares the socket directory, or returns nil with the reason
// reuse is off, so the caller runs ordinary ssh.
func newSSHReuse(base string, uid int) (*sshReuse, error) {
	dir := filepath.Join(base, fmt.Sprintf("dot-ssh-%d", uid))
	if strings.ContainsAny(dir, " \t\n'\"\\$`;&|<>*?[]#~%") {
		return nil, fmt.Errorf("ssh reuse is off: the socket directory %s holds a character ssh option strings cannot carry", dir)
	}
	if len(dir)+1+40+17 > sshReuseMax {
		return nil, fmt.Errorf("ssh reuse is off: socket paths under %s would exceed %d bytes", dir, sshReuseMax)
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return nil, fmt.Errorf("ssh reuse is off: creating %s: %w", dir, err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, fmt.Errorf("ssh reuse is off: %w", err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o700 || !ok || int(st.Uid) != uid {
		return nil, fmt.Errorf("ssh reuse is off: %s is not a directory private to this user", dir)
	}
	return &sshReuse{dir: dir, external: map[string]bool{}}, nil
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
		return next(ctx, s.apply(argv), in, out, errOut)
	}
}

// EnableSSHReuse turns connection reuse on for these deps when the config
// opts in. probe reports whether a destination's own OpenSSH configuration
// multiplexes already (ssh -G); those destinations are left alone. The
// returned note says why reuse stayed off, for the caller to show.
func (d *Deps) EnableSSHReuse(cfg Config, probe func(dest string) bool) string {
	if !cfg.SSHReuse {
		return ""
	}
	s, err := newSSHReuse("/tmp", os.Getuid())
	if err != nil {
		return err.Error() + ". Commands use ordinary ssh"
	}
	for _, h := range cfg.Hosts {
		if probe != nil && probe(h.SSH) {
			s.external[h.SSH] = true
		}
	}
	d.reuse = s
	return ""
}

// ExternalMultiplexing reports whether `ssh -G dest` shows a ControlMaster or
// ControlPath the user configured, so dot does not nest a master in it.
func ExternalMultiplexing(ctx context.Context, dest string) bool {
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

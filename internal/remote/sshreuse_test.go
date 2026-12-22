package remote

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func testReuse(t *testing.T) *sshReuse {
	t.Helper()
	base, err := os.MkdirTemp("/tmp", "r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	s, err := newSSHReuse(base, os.Getuid())
	if err != nil {
		t.Fatal(err)
	}
	s.hosts["lab"] = true
	return s
}

func TestSSHReuseMatchesAcrossTransports(t *testing.T) {
	s := testReuse(t)
	opts := strings.Join(s.options("lab"), " ")
	sshArgv := s.apply(SSHArgv("lab", "true"))
	if !slices.Equal(sshArgv[:5], append([]string{"ssh"}, s.options("lab")...)) || !slices.Contains(sshArgv, "BatchMode=yes") {
		t.Fatalf("ssh argv: %v", sshArgv)
	}
	sync := s.apply([]string{"/opt/homebrew/bin/rsync", "-a", "-s", "src/", "lab:dst/"})
	if sync[1] != "-e" || sync[2] != "ssh "+opts {
		t.Fatalf("rsync default shell: %v", sync)
	}
	job := s.apply([]string{"rsync", "-a", "-e", jobRSH, "x", "lab:y"})
	if job[3] != jobRSH+" "+opts {
		t.Fatalf("rsync -e keeps its own options and adds reuse: %v", job)
	}
	push := s.apply([]string{"env", "GIT_SSH_COMMAND=ssh -o BatchMode=yes", "git", "push", "lab:repo"})
	if push[1] != "GIT_SSH_COMMAND=ssh -o BatchMode=yes "+opts {
		t.Fatalf("git push: %v", push)
	}
	// One socket per configured destination, a fixed length whatever the
	// alias, never %C.
	if !strings.Contains(opts, "ControlPath="+s.socket("lab")) || strings.Contains(opts, "%C") {
		t.Fatalf("socket path: %s", opts)
	}
	if other := s.apply([]string{"git", "status"}); !slices.Equal(other, []string{"git", "status"}) {
		t.Fatalf("non-transport argv changed: %v", other)
	}
}

func TestSSHReuseOffAndExternalLeaveArgvAlone(t *testing.T) {
	var none *sshReuse
	argv := SSHArgv("lab", "true")
	if got := none.apply(argv); !slices.Equal(got, argv) {
		t.Fatalf("default must be unchanged: %v", got)
	}
	s := testReuse(t)
	s.external["lab"] = true
	if got := s.apply(argv); !slices.Equal(got, argv) {
		t.Fatalf("a destination with its own multiplexing gets no nested master: %v", got)
	}
	if got := s.apply([]string{"rsync", "-a", "x/", "lab:y/"}); slices.Contains(got, "-e") {
		t.Fatalf("rsync to an externally multiplexed host: %v", got)
	}
	s.hosts["other"] = true
	if got := s.apply(SSHArgv("other", "true")); !slices.Contains(got, "ControlMaster=no") {
		t.Fatalf("other destinations still reuse: %v", got)
	}
}

func TestSSHReuseRefusesUnsafeSocketDirs(t *testing.T) {
	if _, err := newSSHReuse("/tmp/"+strings.Repeat("d", 60), os.Getuid()); err == nil {
		t.Fatal("a socket path over the platform limit must turn reuse off")
	}
	if _, err := newSSHReuse("/tmp/with space", os.Getuid()); err == nil {
		t.Fatal("a directory ssh option strings cannot carry must turn reuse off")
	}
	base, _ := os.MkdirTemp("/tmp", "r")
	defer os.RemoveAll(base)
	dir := filepath.Join(base, "dot-ssh-"+strconv.Itoa(os.Getuid()))
	os.Mkdir(dir, 0o755)
	if _, err := newSSHReuse(base, os.Getuid()); err == nil {
		t.Fatal("a socket directory others can read must turn reuse off")
	}
	os.Remove(dir)
	os.Symlink(base, dir)
	if _, err := newSSHReuse(base, os.Getuid()); err == nil {
		t.Fatal("a linked socket directory must turn reuse off")
	}
}

func TestDepsApplyReuseToEveryCommand(t *testing.T) {
	var seen [][]string
	d := Deps{Exec: func(_ context.Context, argv []string, _ io.Reader, _, _ io.Writer) (int, syscall.Signal, error) {
		seen = append(seen, argv)
		return 0, 0, nil
	}}
	d.capture(context.Background(), SSHArgv("lab", "true"), nil)
	if slices.Contains(seen[0], "ControlMaster=no") {
		t.Fatal("reuse is opt-in")
	}
	if note := d.EnableSSHReuse(Config{SSHReuse: true, Hosts: map[string]Host{"lab": {SSH: "lab"}}}); note != "" {
		t.Skip("reuse unavailable here: " + note)
	}
	var probed, started []string
	d.reuse.probe = func(_ context.Context, dest string) bool { probed = append(probed, dest); return false }
	d.reuse.start = func(_ context.Context, argv []string) bool {
		started = append(started, strings.Join(argv, " "))
		return true
	}
	d.capture(context.Background(), []string{"git", "status"}, nil)
	if len(probed) != 0 {
		t.Fatal("a command that touches no host must not probe")
	}
	for range 3 {
		d.capture(context.Background(), SSHArgv("lab", "true"), nil)
	}
	if !slices.Contains(seen[len(seen)-1], "ControlMaster=no") || len(probed) != 1 || len(started) != 1 ||
		!strings.Contains(started[0], "ControlMaster=yes") || !strings.Contains(started[0], "-f -N lab") {
		t.Fatalf("one probe and one detached master per destination: probed=%v started=%v last=%v", probed, started, seen[len(seen)-1])
	}
}

func TestSSHReuseExternalProbeLeavesDestination(t *testing.T) {
	d := Deps{Exec: func(_ context.Context, argv []string, _ io.Reader, _, _ io.Writer) (int, syscall.Signal, error) {
		return 0, 0, nil
	}}
	if note := d.EnableSSHReuse(Config{SSHReuse: true, Hosts: map[string]Host{"lab": {SSH: "lab"}}}); note != "" {
		t.Skip(note)
	}
	started := 0
	d.reuse.probe = func(context.Context, string) bool { return true }
	d.reuse.start = func(context.Context, []string) bool { started++; return true }
	var got []string
	d.Exec = func(_ context.Context, argv []string, _ io.Reader, _, _ io.Writer) (int, syscall.Signal, error) {
		got = argv
		return 0, 0, nil
	}
	d.capture(context.Background(), SSHArgv("lab", "true"), nil)
	if started != 0 || slices.Contains(got, "ControlMaster=no") {
		t.Fatalf("a destination with its own multiplexing gets no master and no options: %v", got)
	}
}

func TestSSHReuseNeverReplaysAfterDispatch(t *testing.T) {
	calls := 0
	d := Deps{Exec: func(_ context.Context, _ []string, _ io.Reader, _, _ io.Writer) (int, syscall.Signal, error) {
		calls++
		// 255 is how ssh reports a lost or refused mux session; the remote
		// command may already have run.
		return 255, 0, nil
	}}
	d.reuse = testReuse(t)
	// lab is a configured host with a live master, so the argv really goes
	// through reuse (ControlMaster=no is checked below).
	d.reuse.hosts["lab"] = true
	d.reuse.alive = func(context.Context, []string) bool { return true }
	var seen []string
	inner := d.Exec
	d.Exec = func(ctx context.Context, argv []string, in io.Reader, out, errOut io.Writer) (int, syscall.Signal, error) {
		seen = argv
		return inner(ctx, argv, in, out, errOut)
	}
	if _, err := d.capture(context.Background(), SSHArgv("lab", "touch x"), nil); err == nil || calls != 1 || !slices.Contains(seen, "ControlMaster=no") {
		t.Fatalf("an ambiguous failure is reported once, never retried: calls=%d err=%v", calls, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls = 0
	d.Exec = func(ctx context.Context, _ []string, _ io.Reader, _, _ io.Writer) (int, syscall.Signal, error) {
		calls++
		seen = nil
		return 0, syscall.SIGINT, ctx.Err()
	}
	if _, err := d.capture(ctx, SSHArgv("lab", "true"), nil); err == nil || calls != 1 {
		t.Fatalf("an interrupt passes through unchanged: calls=%d err=%v", calls, err)
	}
}

func TestSSHReuseConcurrentStartsShareOneDir(t *testing.T) {
	base, _ := os.MkdirTemp("/tmp", "r")
	defer os.RemoveAll(base)
	errs := make(chan error, 8)
	for range 8 {
		go func() { _, err := newSSHReuse(base, os.Getuid()); errs <- err }()
	}
	for range 8 {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent starts must all get the private directory: %v", err)
		}
	}
}

func TestSSHReuseSkipsPortForwards(t *testing.T) {
	s := testReuse(t)
	argv := RunSSHArgv(Host{SSH: "lab"}, []int{8080}, "true")
	if got := s.apply(argv); !slices.Equal(got, argv) {
		t.Fatalf("a run with port forwards must not attach them to a persistent master: %v", got)
	}
}

func TestSSHReuseSlowDestinationDoesNotBlockOthers(t *testing.T) {
	s := testReuse(t)
	s.hosts["slow"], s.hosts["fast"] = true, true
	release, entered := make(chan struct{}), make(chan struct{})
	s.probe = func(_ context.Context, dest string) bool {
		if dest == "slow" {
			close(entered)
			<-release
		}
		return false
	}
	s.start = func(context.Context, []string) bool { return true }
	go s.ensure(context.Background(), "slow")
	<-entered
	done := make(chan struct{})
	go func() { s.ensure(context.Background(), "fast"); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a slow destination's probe must not hold up another destination")
	}
	close(release)
}

func TestSSHReuseJoinsLiveMasterFromEarlierRun(t *testing.T) {
	d := Deps{Exec: func(_ context.Context, _ []string, _ io.Reader, _, _ io.Writer) (int, syscall.Signal, error) {
		return 0, 0, nil
	}}
	if note := d.EnableSSHReuse(Config{SSHReuse: true, Hosts: map[string]Host{"lab": {SSH: "lab"}}}); note != "" {
		t.Skip(note)
	}
	started := 0
	var checked []string
	d.reuse.probe = func(context.Context, string) bool { return false }
	d.reuse.alive = func(_ context.Context, argv []string) bool { checked = argv; return true }
	d.reuse.start = func(context.Context, []string) bool { started++; return true }
	var got []string
	d.Exec = func(_ context.Context, argv []string, _ io.Reader, _, _ io.Writer) (int, syscall.Signal, error) {
		got = argv
		return 0, 0, nil
	}
	d.capture(context.Background(), SSHArgv("lab", "true"), nil)
	if started != 0 || !slices.Contains(checked, "check") || !slices.Contains(got, "ControlMaster=no") {
		t.Fatalf("a live master is joined, never replaced: started=%d check=%v argv=%v", started, checked, got)
	}
}

func TestSSHReuseMasterBoundsConnect(t *testing.T) {
	if !slices.Contains(testReuse(t).masterArgv("lab"), "ConnectTimeout="+sshReuseConnectTimeout) {
		t.Fatal("the master must bound its connect like job transports")
	}
}

func TestSSHReuseKeepsRsyncRSH(t *testing.T) {
	s := testReuse(t)
	t.Setenv("RSYNC_RSH", "ssh -v")
	got := s.apply([]string{"rsync", "-a", "src/", "lab:dst/"})
	if len(got) < 3 || got[1] != "-e" || !strings.HasPrefix(got[2], "ssh -v ") {
		t.Fatalf("RSYNC_RSH must stay the remote shell: %v", got)
	}
	t.Setenv("RSYNC_RSH", "rsh")
	if got := s.apply([]string{"rsync", "-a", "src/", "lab:dst/"}); slices.Contains(got, "-e") {
		t.Fatalf("a non-ssh RSYNC_RSH is left alone: %v", got)
	}
}

func TestSSHReuseCanceledLockWait(t *testing.T) {
	s := testReuse(t)
	unlock, err := s.lockDest(t.Context(), "lab")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	probed := make(chan struct{})
	s.probe = func(context.Context, string) bool {
		close(probed)
		return false
	}
	calls := 0
	s.alive = func(context.Context, []string) bool { calls++; return false }
	s.start = s.alive
	run := reuseExecer(s, func(context.Context, []string, io.Reader, io.Writer, io.Writer) (int, syscall.Signal, error) {
		calls++
		return 0, 0, nil
	})
	done := make(chan error, 1)
	go func() {
		_, _, err := run(ctx, []string{"ssh", "lab", "true"}, nil, io.Discard, io.Discard)
		done <- err
	}()
	<-probed
	time.Sleep(50 * time.Millisecond) // let the waiter reach the held lock
	cancel()
	select {
	case err := <-done:
		unlock()
		if err != context.Canceled || calls != 0 {
			t.Fatalf("canceled waiter: err=%v, SSH calls=%d", err, calls)
		}
	case <-time.After(time.Second):
		unlock()
		<-done
		t.Fatal("canceled waiter blocked until the start lock was released")
	}
}

func TestSSHReuseConcurrentProcessesStartOneMaster(t *testing.T) {
	a := testReuse(t)
	// A second process: its own state, the same socket directory.
	b := &sshReuse{dir: a.dir, external: map[string]bool{}, hosts: map[string]bool{}, ready: map[string]*reuseEntry{}}
	var mu sync.Mutex
	live, starts := false, 0
	alive := func(context.Context, []string) bool { mu.Lock(); defer mu.Unlock(); return live }
	start := func(context.Context, []string) bool {
		time.Sleep(50 * time.Millisecond) // the master authenticates
		mu.Lock()
		defer mu.Unlock()
		starts++
		live = true
		return true
	}
	for _, s := range []*sshReuse{a, b} {
		s.alive, s.start = alive, start
	}
	var wg sync.WaitGroup
	for _, s := range []*sshReuse{a, b} {
		wg.Add(1)
		go func(s *sshReuse) { defer wg.Done(); s.ensure(context.Background(), "lab") }(s)
	}
	wg.Wait()
	if starts != 1 {
		t.Fatalf("two processes must start one master, not leak a second: %d", starts)
	}
}

func TestSSHReuseFallsBackWhenMasterRefusesSession(t *testing.T) {
	calls := 0
	d := Deps{Exec: func(_ context.Context, argv []string, _ io.Reader, out, errOut io.Writer) (int, syscall.Signal, error) {
		calls++
		// OpenSSH's mux client reports the refusal and connects directly.
		fmt.Fprintln(errOut, "mux_client_request_session: session request failed: Session open refused by peer")
		fmt.Fprint(out, "ok")
		return 0, 0, nil
	}}
	d.reuse = testReuse(t)
	d.reuse.hosts["lab"] = true
	d.reuse.start = func(context.Context, []string) bool { return true }
	got, err := d.capture(context.Background(), SSHArgv("lab", "true"), nil)
	if err != nil || calls != 1 || !strings.Contains(got, "ok") {
		t.Fatalf("ssh falls back itself; dot runs the command once and succeeds: calls=%d out=%q err=%v", calls, got, err)
	}
}

func TestSSHReuseNeverReplaysRemoteRefusalText(t *testing.T) {
	calls := 0
	d := Deps{Exec: func(_ context.Context, _ []string, _ io.Reader, _, errOut io.Writer) (int, syscall.Signal, error) {
		calls++
		// The remote command prints the marker and exits 255 itself.
		fmt.Fprintln(errOut, "Session open refused by peer")
		return 255, 0, nil
	}}
	d.reuse = testReuse(t)
	d.reuse.hosts["lab"] = true
	d.reuse.start = func(context.Context, []string) bool { return true }
	if _, err := d.capture(context.Background(), SSHArgv("lab", "echo ran >> result; exit 255"), nil); err == nil || calls != 1 {
		t.Fatalf("a remote 255 with refusal text runs once: calls=%d err=%v", calls, err)
	}
}

func TestSSHReuseOffNoteNamesNextStep(t *testing.T) {
	base, err := os.MkdirTemp("/tmp", "r")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(base)
	dir := filepath.Join(base, fmt.Sprintf("dot-ssh-%d", os.Getuid()))
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = newSSHReuse(base, os.Getuid())
	if err == nil || !strings.Contains(err.Error(), "chmod 700") || !strings.Contains(err.Error(), "remote.ssh_reuse to false") {
		t.Fatalf("the reuse-off note must name how to fix it: %v", err)
	}
}

func TestSSHReuseAliasesNeverShareAMaster(t *testing.T) {
	// "lab" and "gpu" may name one user@host:port with different
	// IdentityFile or ProxyCommand; each must get its own socket and lock,
	// so neither runs over the other's authenticated connection.
	s := testReuse(t)
	s.hosts["gpu"] = true
	if s.socket("lab") == s.socket("gpu") {
		t.Fatal("two aliases must not share a socket")
	}
	lab := strings.Join(s.apply(SSHArgv("lab", "true")), " ")
	gpu := strings.Join(s.apply(SSHArgv("gpu", "true")), " ")
	if !strings.Contains(lab, s.socket("lab")) || !strings.Contains(gpu, s.socket("gpu")) || strings.Contains(lab, s.socket("gpu")) {
		t.Fatalf("each alias joins only its own master:\n%s\n%s", lab, gpu)
	}
	if !slices.Contains(s.masterArgv("gpu"), "ControlPath="+s.socket("gpu")) || !slices.Contains(s.checkArgv("gpu"), "ControlPath="+s.socket("gpu")) {
		t.Fatal("master and check use the alias's own socket")
	}
}

func TestSSHReuseLeavesConnectionChangingRsyncRSH(t *testing.T) {
	s := testReuse(t)
	for _, rsh := range []string{"ssh -p 2222", "ssh -F /etc/other", "ssh -i key", "ssh -oPort=2", "ssh -l bob", "ssh -J jump"} {
		t.Setenv("RSYNC_RSH", rsh)
		if got := s.apply([]string{"rsync", "-a", "src/", "lab:dst/"}); slices.Contains(got, "-e") {
			t.Fatalf("RSYNC_RSH %q changes the connection; the master for lab would not match it: %v", rsh, got)
		}
	}
	t.Setenv("RSYNC_RSH", "ssh -C")
	if got := s.apply([]string{"rsync", "-a", "src/", "lab:dst/"}); slices.Contains(got, "-e") {
		t.Fatalf("-C is a connection setting the master would not carry: %v", got)
	}
	t.Setenv("RSYNC_RSH", "ssh -q -v")
	if got := s.apply([]string{"rsync", "-a", "src/", "lab:dst/"}); len(got) < 3 || !strings.HasPrefix(got[2], "ssh -q -v ") {
		t.Fatalf("options that keep the connection still reuse: %v", got)
	}
}

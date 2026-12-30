package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/STAIxBWLB/dotfiles/internal/syncer"
)

// A scheduled peer run writes its own log (#270): a start and an exit line
// with a timestamp, like the mirror log, and the file rotates past a size
// limit. launchd still redirects the job's output to the same file, which is
// what catches output from before the log opens (a crash during bootstrap).
const (
	peerLogMaxBytes = 10 << 20
	peerLogKeep     = 3
)

// redirectStdio points this process's stdout and stderr, and so every child
// it starts, at f. Tests replace it: the test binary's own stdio must stay.
var redirectStdio = func(f *os.File) error {
	for _, fd := range []int{1, 2} {
		if err := unix.Dup2(int(f.Fd()), fd); err != nil {
			return err
		}
	}
	return nil
}

// openScheduledPeerLog starts the dated log of a real scheduled run and
// returns the func that writes its exit line; any other run gets a no-op.
func openScheduledPeerLog(bs *syncer.BootstrapResult, dryRun bool) func(error) {
	if !isScheduledRun() || dryRun {
		return func(error) {}
	}
	finish, err := startScheduledPeerLog(bs.Config.LogFile)
	if err != nil {
		bs.Runner.Logger.Warn("peer run log unavailable; output stays on launchd's redirection", "err", err)
		return func(error) {}
	}
	return finish
}

// startScheduledPeerLog rotates the log at path, re-points stdout and stderr
// at a fresh handle and writes the start line. The returned func writes the
// exit line for the run's error.
func startScheduledPeerLog(path string) (func(error), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	// launchd opened the file before dot ran; after the rename that handle
	// writes into .1, which is why stdio is re-pointed below.
	rotateLogFile(path, peerLogMaxBytes, peerLogKeep)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	if err := redirectStdio(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	stamp := func() string { return time.Now().Format("2006-01-02 15:04:05") }
	fmt.Fprintf(f, "%s op=peer-sync start pid=%d\n", stamp(), os.Getpid())
	return func(runErr error) {
		fmt.Fprintln(f, peerExitLine(runErr))
		_ = f.Close()
	}, nil
}

// peerExitLine is the dated exit line of a peer run.
func peerExitLine(runErr error) string {
	line := fmt.Sprintf("%s op=peer-sync exit=%d", time.Now().Format("2006-01-02 15:04:05"), exitCodeOf(runErr))
	if runErr != nil {
		msg, _, _ := strings.Cut(runErr.Error(), "\n")
		line += " err=" + msg
	}
	return line
}

// exitCodeOf mirrors cmd/dot: an error that carries its own code keeps it.
func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	var coder interface{ ExitCode() int }
	if errors.As(err, &coder) {
		return coder.ExitCode()
	}
	return 1
}

// rotateLogFile renames path to path.1 (path.1 to path.2, and so on, keeping
// keep old files) once it is larger than maxBytes. Best effort: a log that
// cannot rotate keeps growing rather than stopping the run.
func rotateLogFile(path string, maxBytes int64, keep int) {
	info, err := os.Stat(path)
	if err != nil || info.Size() <= maxBytes {
		return
	}
	for i := keep - 1; i >= 1; i-- {
		_ = os.Rename(fmt.Sprintf("%s.%d", path, i), fmt.Sprintf("%s.%d", path, i+1))
	}
	_ = os.Rename(path, path+".1")
}

// renderPeerEvent turns engine progress into the lines `dot peer sync` has
// always printed. One renderer for every step, so the wording cannot drift
// apart between the pull, push and host-path passes.
func renderPeerEvent(p *Printer) func(syncer.PeerEvent) {
	const heldAdvice = "Run dot peer diff --list for the reason per path. If it reports an unverified baseline, restore the missing copies before a two-way dot peer sync."
	return func(e syncer.PeerEvent) {
		switch e.Kind {
		case syncer.PeerEventPullStart:
			p.Section("pull from peer")
		case syncer.PeerEventRemoteDeletesHeld:
			p.Warn("remote-only deletes held. The baseline is not verified for this target or propagation.delete is off. %s", heldAdvice)
		case syncer.PeerEventPropagateDeletesStart:
			p.Section("propagate deletions")
		case syncer.PeerEventLocalDeletesHeld:
			p.Warn("local deletes held. The baseline is not verified for this target, propagation.delete is off, or this Mac lacks deletion evidence. %s", heldAdvice)
		case syncer.PeerEventPushStart:
			p.Section("push to peer")
		case syncer.PeerEventHostPathsStart:
			p.Section("host paths")
		case syncer.PeerEventHomeTrackedStart:
			p.Section("tracked host paths")
		case syncer.PeerEventHomeTrackedHeld:
			p.Warn("tracked host paths held: %v", e.Err)
		case syncer.PeerEventHostPathsMissing:
			p.Warn("no host-path list at %s; skipping", e.Path)
		case syncer.PeerEventPartialTransfer:
			reportPartial(p, e.Err)
		case syncer.PeerEventPeerDotUnreleased:
			p.Warn("peer dot %s is not a release build; install a release there, or pin it with remote_dot in the peer config", e.Path)
		case syncer.PeerEventDotVersionMismatch:
			p.Warn("peer dot %s is a different release from this machine's; upgrade the older side", e.Path)
		case syncer.PeerEventOwnerRenamePending:
			p.Warn("the peer still records this Mac's earlier name, so it stays an alias here; run there: %s", e.Path)
		case syncer.PeerEventHostMerged:
			p.Success("merged ~/%s from both machines (host_merge)", e.Path)
		case syncer.PeerEventHostMergeHeld:
			p.Warn("held ~/%s: host_merge merges it only in a two-way dot peer sync", e.Path)
		case syncer.PeerEventOwnerAliasesRetired:
			if e.Err != nil {
				p.Warn("retiring the earlier owner names failed (retried on the next run): %v", e.Err)
			} else {
				p.Success("both machines record the renamed owner; earlier names retired in: %s", e.Path)
			}
		case syncer.PeerEventReplicaPushFailed:
			p.Warn("replica push failed: %v", e.Err)
			p.Line("  The run itself is complete; the next unplanned switch may lack a fresh replica.")
		}
	}
}

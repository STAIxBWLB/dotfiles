package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/syncer"
)

// syncPeerPaths copies the named paths. It keeps no run history and raises no
// alert: a person started it and reads the outcome here.
func syncPeerPaths(c *cobra.Command, bs *syncer.BootstrapResult, names []string, pushOnly, pullOnly, list, dryRun bool) error {
	p := printerFrom(c)
	res, err := syncer.PeerSyncPaths(context.Background(), syncer.PeerSyncOptions{
		Config:   bs.Config,
		Runner:   bs.Runner,
		Probe:    probeRunner(),
		PushOnly: pushOnly,
		PullOnly: pullOnly,
		DryRun:   dryRun,
		Progress: renderPeerEvent(p),

		LocalDotVersion: c.Root().Version,
		WhileLocked:     backgroundLease(dryRun, "peer sync"),
	}, names)
	if res != nil {
		printPeerPaths(p, res, list, dryRun, err != nil)
	}
	return err
}

// printPeerPaths reports what a run copied, or what a dry run would copy.
func printPeerPaths(p *Printer, res *syncer.PeerPathsResult, list, dryRun, failed bool) {
	written := "copied"
	if dryRun {
		written = "would be copied"
	} else if failed {
		written = "may have been copied"
	}
	for _, way := range []struct {
		to    string
		names []string
	}{{"this Mac", res.Pulled}, {"the other Mac", res.Pushed}} {
		p.Line("%s %s to %s", peerPathsCount(way.names), written, way.to)
		if list {
			for _, line := range peerPathsLines(way.names) {
				p.Raw("%s\n", line) // Line would wrap a long name and drop its spaces
			}
		}
	}
	if !dryRun && len(res.Pulled)+len(res.Pushed) > 0 {
		p.Line("If this run replaced an older copy, that copy is under .sync-conflicts/%s on the Mac that received the new one.", res.ConflictStamp)
	}
}

// peerPathsLines lists the names of one direction, each on one line. Control
// characters are escaped, and so is a backslash, to keep two names apart.
func peerPathsLines(names []string) []string {
	lines := make([]string, len(names))
	for i, name := range names {
		lines[i] = "  " + escapeTerminalControls(strings.ReplaceAll(name, `\`, `\\`))
	}
	return lines
}

// peerPathsCount counts the names of one direction. A name with a trailing
// slash is a folder that was created with nothing in it.
func peerPathsCount(names []string) string {
	folders := 0
	for _, name := range names {
		if strings.HasSuffix(name, "/") {
			folders++
		}
	}
	count := fmt.Sprintf("%d file(s)", len(names)-folders)
	if folders > 0 {
		count += fmt.Sprintf(" and %d empty folder(s)", folders)
	}
	return count
}

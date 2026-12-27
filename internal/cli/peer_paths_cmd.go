package cli

import (
	"context"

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
		written := "copied"
		if dryRun {
			written = "would be copied"
		} else if err != nil {
			written = "may have been copied"
		}
		for _, way := range []struct {
			to    string
			files []string
		}{{"this Mac", res.Pulled}, {"the other Mac", res.Pushed}} {
			p.Line("%d file(s) %s to %s", len(way.files), written, way.to)
			if list {
				for _, f := range way.files {
					p.Line("  %s", f)
				}
			}
		}
		if !dryRun && len(res.Pulled)+len(res.Pushed) > 0 {
			p.Line("If this run replaced an older copy, that copy is under .sync-conflicts/%s on the Mac that received the file.", res.ConflictStamp)
		}
	}
	return err
}

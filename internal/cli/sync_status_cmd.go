package cli

import (
	"fmt"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/syncer"
	"github.com/STAIxBWLB/dotfiles/internal/ui"
	"github.com/STAIxBWLB/dotfiles/internal/ws"
	"github.com/spf13/cobra"
)

// dot sync status.

func newSyncStatusCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show local↔mirror sync status",
		Long: `Show local↔mirror sync status.

Status identifies each allow.txt rule that re-includes a built-in secret
exclusion. --json exposes the equivalent versioned structured records.`,
		RunE: runSyncStatus,
	}
	cmd.Flags().Bool("json", false, "print a stable machine-readable status document")
	return cmd
}

// filtersShowCommand opens the filter chain this status read: the same home,
// store and filter mode.
func filtersShowCommand(cmd *cobra.Command, cfg *syncer.Config) string {
	line := dotCommand(homeOverrideFrom(cmd), "sync filters show")
	if cfg.Profile != syncer.DefaultProfile {
		line += " --store=" + cfg.Profile
	}
	if cmd.Flags().Changed("filter-mode") {
		line += " --filter-mode=" + cfg.FilterMode.String()
	}
	return line
}

func runSyncStatus(cmd *cobra.Command, _ []string) error {
	bs, err := syncer.Bootstrap(syncBootstrapOptions(cmd, true))
	if err != nil {
		return err
	}
	cfg := bs.Config
	sched, _, err := syncer.ResolveScheduler(cfg, bs.Runner)
	if err != nil {
		return err
	}
	st, err := syncer.GetStatus(cmd.Context(), bs.Runner, cfg, bs.State, sched)
	if err != nil {
		return err
	}
	jsonOutput, _ := cmd.Flags().GetBool("json")
	if jsonOutput {
		return writeSyncStatusJSON(cmd, cfg, st, sched)
	}
	p := printerFrom(cmd)
	p.Header("Sync Status")

	if st.RsyncVersion != "" {
		p.KV("rsync", st.RsyncPath+" ("+st.RsyncVersion+")")
	} else {
		p.KV("rsync", "not installed")
	}
	p.KV("Local", st.LocalPath)
	p.KV("Target", st.Target.String())
	if st.StoreDir != "" {
		p.KV("Config", st.StoreDir)
	}
	p.KV("Local exists", boolStr(st.LocalExists))
	if !st.Target.IsSSH() {
		p.KV("Mirror exists", boolStr(st.MirrorExists))
	}
	if st.Paused {
		p.KV("Paused", "yes — run `dot sync resume` to activate")
	} else {
		p.KV("Paused", "no")
	}
	p.KV("Propagation", st.Propagation.String())
	p.KV("Filter mode", st.FilterMode.String())
	if st.SubmoduleCount > 0 {
		p.KV("Submodules", fmt.Sprintf("%d excluded — they sync via Git, not `dot sync`", st.SubmoduleCount))
	}
	if st.UnsupportedNames > 0 {
		p.KV("Unsupported names", ui.StyleWarning.Render(fmt.Sprintf("%d in the workspace — Dropbox/Windows cannot store these; `dot sync names trim` fixes trailing whitespace, names ending in a period need a manual rename", st.UnsupportedNames)))
	}
	if st.AllowCount > 0 {
		const plain = "dot sync filters show"
		show, hint := filtersShowCommand(cmd, cfg), plain
		paste := show != plain && escapeTerminalControls(show) == show
		switch {
		case paste:
			hint = "command below"
		case show != plain:
			// An escaped control in a pasted --home would select a different home.
			hint = plain + " with the same options"
		}
		p.KV("Secrets", ui.StyleWarning.Render(fmt.Sprintf("allowed: %d pattern(s) in allow.txt — exceptions to the secret deny list; an earlier exclusion or an excluded parent directory can still prevent the transfer (%s)", st.AllowCount, hint)))
		if paste {
			// Never wrapped, and alone on its line: with --ascii the usual marker
			// is "->", which pastes as a redirection to a file named dot.
			_, _ = fmt.Fprintln(ui.Output(p.Out), "  "+ui.StyleAccent.Render(show))
		}
	} else {
		p.KV("Secrets", "deny-by-default (allow.txt empty)")
	}
	printSensitiveOverrides(p, st.SensitiveOverrides, true)
	if st.IncludeFile != "" {
		p.KV("Include file", st.IncludeFile)
	}
	if st.ExcludeFile != "" {
		p.KV("Exclude file", st.ExcludeFile)
	}
	if st.IgnoreFile != "" {
		p.KV("Ignore file", st.IgnoreFile)
	}
	if st.Interval > 0 {
		p.KV("Push interval", formatInterval(st.Interval))
		p.KV("Push mode", st.PushMode.String())
		p.KV("Push scheduler", st.SchedulerState.StringForProfile(cfg.Profile))
		if st.SchedulerLastExitCode != nil {
			p.KV("Push last exit", fmt.Sprintf("%d", *st.SchedulerLastExitCode))
		}
	} else {
		p.KV("Push scheduler", "(off — `dot sync setup --push-interval=DUR` to enable)")
	}
	if st.PullInterval > 0 {
		p.KV("Pull interval", formatInterval(st.PullInterval))
		p.KV("Pull mode", st.PullMode.String())
		p.KV("Pull scheduler", st.IntakeSchedulerState.StringForProfile(cfg.Profile))
		if st.IntakeSchedulerLastExitCode != nil {
			p.KV("Pull last exit", fmt.Sprintf("%d", *st.IntakeSchedulerLastExitCode))
		}
	} else {
		p.KV("Pull scheduler", "(off — `dot sync setup --pull-interval=DUR` to enable)")
	}
	reportStaleStoreUnits(p, sched)
	if st.Propagation.Delete {
		p.KV("Max delete", fmt.Sprintf("%d", st.MaxDelete))
	}
	p.KV("Lock held", boolStr(st.LockHeld))
	p.KV("Last pull", formatLastSync(st.LastPull))
	p.KV("Last push", formatLastSync(st.LastPush))
	if why := st.PushStalled(time.Now()); why != "" {
		p.KV("Push stalled", ui.StyleWarning.Render(why+" — run `dot sync push` to see the plan, `dot sync log` for each run"))
	}
	p.KV("Last intake", formatLastSync(st.LastIntake))
	if st.LastIntakeTSDir != "" {
		p.KV("Last intake dir", st.LastIntakeTSDir)
	}

	if st.ConflictsError != "" {
		p.Warn("conflict backups not listed: %s", st.ConflictsError)
	}
	printConflictState(p, st, time.Now())
	if n := len(st.Shared); n > 0 {
		p.KV("Shared", fmt.Sprintf("%d manual entries — see `dot sync shared`", n))
	}
	p.Blank()
	return nil
}

// reportStaleStoreUnits names an installed unit that still calls
// `dot sync --profile=<store>`. This release rejects that flag, and neither
// `dot update` nor `dot apply` rewrites an installed unit, so the scheduled run
// fails on every tick while status would otherwise report it as running (#394).
// Status stays read-only: it prints the reload pair that rewrites the unit,
// which is the same idiom the spawn-failed recovery already names.
func reportStaleStoreUnits(p *Printer, sched *syncer.Scheduler) {
	for _, unit := range []struct {
		kind  syncer.SchedulerKind
		label string
	}{
		{syncer.SchedulerKindPush, "push"},
		{syncer.SchedulerKindIntake, "pull"},
	} {
		store, stale := sched.StaleStoreUnit(unit.kind)
		if !stale {
			continue
		}
		command := fmt.Sprintf("dot sync --store=%s pause && dot sync --store=%s resume", store, store)
		p.Warn("the installed %s unit still calls `dot sync --profile=%s`, which this release no longer accepts, so its scheduled runs fail; reload it with `%s`", unit.label, store, command)
	}
}

// printConflictState shows live conflicts apart from retained backups (#264):
// live conflicts block a clean push, backups are copies that need nothing
// until they are pruned.
func printConflictState(p *Printer, st *syncer.Status, now time.Time) {
	if st.LiveConflicts > 0 {
		p.KV("Conflicts", ui.StyleWarning.Render(fmt.Sprintf("%d live: the last push refused on them; `dot sync push --dry-run` lists them", st.LiveConflicts)))
	} else {
		p.KV("Conflicts", "0 live")
	}
	if len(st.Conflicts) > 0 {
		p.Section(fmt.Sprintf("Backups: %d directories (%s), kept until `dot sync conflicts prune`", len(st.Conflicts), ws.FormatSize(st.BackupBytes)))
		for _, c := range st.Conflicts {
			age := now.Sub(c.ModTime).Truncate(time.Hour)
			// A backup directory is kept until `conflicts prune` runs.
			p.Bullet(ui.MarkPending, fmt.Sprintf("%s (%s ago)", c.Timestamp, age))
		}
	}
}

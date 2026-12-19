## dot

User environment & workspace management tool

### Synopsis

dotfiles: Declarative user environment configuration with modular profiles.

Run without arguments to see a getting-started guide.
Run 'dot usecase' for detailed workflow examples.
Also available as 'dotfiles' for back-compat.

```
dot [flags]
```

### Examples

```
  dot
  dot usecase
```

### Options

```
      --ascii[=true|false]     use ASCII markers regardless of locale
      --color string           color output: auto, always or never (default "auto")
      --config string          path to custom config YAML
      --dry-run[=true|false]   show what would be done without executing
  -h, --help[=true|false]      help for dot
      --home string            override home directory (for admin setup of other users)
      --verbose[=true|false]   show library and debug logs on stderr
      --yes[=true|false]       unattended mode (skip all prompts)
```

### SEE ALSO

* [dot admit](dot_admit.md)	 - Run one heavy job per repo behind the host-pressure gate
* [dot ai](dot_ai.md)	 - AI CLI/config helpers and settings backup/restore
* [dot apply](dot_apply.md)	 - Apply dot configuration
* [dot apps](dot_apps.md)	 - Install macOS apps and back up their settings
* [dot backup](dot_backup.md)	 - One-stop interactive backup (profile, apps, AI, secrets)
* [dot clean](dot_clean.md)	 - Remove junk directories from the workspace
* [dot completion](dot_completion.md)	 - Generate a shell completion script
* [dot config](dot_config.md)	 - Show current configuration
* [dot container](dot_container.md)	 - Run the shared container backend
* [dot diff](dot_diff.md)	 - Show pending changes without applying
* [dot git](dot_git.md)	 - Git settings dot manages beyond the config file
* [dot guard](dot_guard.md)	 - Manage Claude Code safety hooks
* [dot hub](dot_hub.md)	 - Open a project's agent-hub console or window
* [dot init](dot_init.md)	 - Interactive setup for dot
* [dot layouts](dot_layouts.md)	 - List available workspace layouts
* [dot list](dot_list.md)	 - List registered projects and active tmux sessions
* [dot noindex](dot_noindex.md)	 - Report build dirs and worktrees Spotlight can index
* [dot open](dot_open.md)	 - Launch or resume a tmux workspace
* [dot peer](dot_peer.md)	 - Sync the workspace directly to another machine over SSH
* [dot profile](dot_profile.md)	 - Snapshot and restore dot profile state
* [dot reconfigure](dot_reconfigure.md)	 - Re-run init prompts with current values as defaults
* [dot register](dot_register.md)	 - Register a project for workspace management
* [dot remote](dot_remote.md)	 - Run builds and tests in a container on an ssh-reachable host
* [dot restore](dot_restore.md)	 - One-stop interactive restore (profile, apps, AI, secrets)
* [dot rollback](dot_rollback.md)	 - Activate the previous standalone dot binary
* [dot secrets](dot_secrets.md)	 - Manage encrypted secrets
* [dot status](dot_status.md)	 - Show full environment status at a glance
* [dot stop](dot_stop.md)	 - Stop a tmux workspace session
* [dot sync](dot_sync.md)	 - Sync workspace to a local mirror or SSH remote via rsync
* [dot tunnel](dot_tunnel.md)	 - Manage Cloudflare Tunnel SSH access for this Mac
* [dot unregister](dot_unregister.md)	 - Remove a registered project
* [dot update](dot_update.md)	 - Update dot binary to the latest or a selected version
* [dot usecase](dot_usecase.md)	 - Show detailed use cases and workflows
* [dot version](dot_version.md)	 - Print version information
* [dot watchdog](dot_watchdog.md)	 - Reap runaway processes and alert on host health
* [dot ws](dot_ws.md)	 - Dual-workspace (work + cloud mirror) folder operations


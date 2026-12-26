# Architecture

`dot` is one Go binary (`cmd/dot`) built on cobra. Commands live in `internal/cli`, which parses flags and renders output. Every other package below it does the work, so a command handler stays thin and an engine can be tested without the CLI.

# How a run flows

1. **Configuration**: `internal/config` loads the user state (`~/.config/dotfiles/config.yaml`), merges the selected profile (minimal, full, server) and detects the system. Older settings are rewritten to their current names at load.
2. **Apply**: `dot apply` hands the resolved config to the modules in `internal/module`, in a fixed order. Each module checks what differs, then applies it through `internal/exec`, which honors `--dry-run`. Templates come from `internal/template`. A file is backed up before it is overwritten (`internal/fileutil`).
3. **AI agents**: `internal/aisettings` writes shared agent instructions and MCP entries and reports skill link status. `internal/aitooling` installs selected agents and asuite. It delegates family tool management to asuite and selected skill deployment to askill. `internal/aipolicy` resolves work policies, and `internal/aimemory` audits the agents' own memory.
4. **Sync**: `internal/syncer` drives rsync for `dot sync` (workspace to a local or SSH mirror) and `dot peer` (two machines). Each store lives under `<workspace>/.dotfiles/<store>/` with its own filters, baseline and scheduler.
5. **Heavy work**: `internal/admission` and `internal/resourceguard` give each repository one heavy-job slot by default (`admission.slots` raises the count up to eight). Builds and tests started through `dot admit` wait for it; heavy work started outside it holds no slot and is only caught by a process scan that defers new admissions.

The files `dot` may write are listed in [BOUNDARIES.md](../BOUNDARIES.md), and accepted design limits in [CEILINGS.md](../CEILINGS.md).

# Packages

| Package | Role |
|---|---|
| `cmd/dot` | Entry point: runs the cobra tree and maps errors to exit codes |
| `internal/admission` | Per-repository heavy-job slot and the host health gate behind `dot admit` |
| `internal/aigateway` | Host enrollment, pinned OmniRoute installs, and user service lifecycle |
| `internal/aihandoff` | Small development notes shared between local agents |
| `internal/aimemory` | Audit of the agents' native memory stores, and the reversible archive |
| `internal/aidecisions` | Records immutable model selections by scope and checks their local profile and evaluation references |
| `internal/aideploy` | Compares deployment bindings with gateway listings and agent settings, asks the bound routes which model answers when requested, and stores dated receipts. The internal promotion runner checks the confirmed fingerprint under the gateway lock, journals each operation and settles interrupted writes by reading their results without replaying them. |
| `internal/aieval` | Imports, stores, compares and exports host-local AI evaluation records, and runs cold and warm service trials plus bounded load cases against a serving endpoint; repository trials run controls and judge model changes in disposable local Docker containers |
| `internal/aiprofiles` | Imports, stores and exports host-local model profiles |
| `internal/aimodels` | Reports the endpoint and model each agent is configured to use |
| `internal/aipolicy` | Resolves portable work preferences against local capabilities |
| `internal/aischedule` | The opt-in weekly AI maintenance LaunchAgent |
| `internal/aiserving` | Replaces the instance behind a serving service and restores the state from before; no command uses it yet |
| `internal/aiserving/servingtest` | Fake serving runtime and clock, for tests only |
| `internal/aisession` | Supervises native agent processes at turn boundaries |
| `internal/aisettings` | Shared agent instructions and MCP entries, read-only skill diagnostics, AI settings backup and restore |
| `internal/aitooling` | Installs and updates selected agents and asuite, delegates family tool management to asuite and selected skill deployment to askill |
| `internal/appsettings` | Backup and restore of macOS application settings |
| `internal/claudecfg` | Sole owner of `~/.claude/settings.json`, its lock and its write |
| `internal/clean` | Finds and removes regenerable junk directories for `dot clean` |
| `internal/cli` | The cobra commands: flags, output and exit codes |
| `internal/config` | User state, profiles, system detection and the merged config |
| `internal/config/catalog` | The embedded macOS app catalog for `dot apps` and `dot init` |
| `internal/container` | Apple `container` syntax on every host (`dot container`) |
| `internal/exec` | Command runner with dry-run, and Homebrew helpers |
| `internal/fileutil` | Backups, locks, downloads and archive extraction for the files `dot` installs |
| `internal/ghauth` | GitHub CLI authentication for repository clones |
| `internal/gittransport` | Probes SSH and HTTPS to GitHub and writes the git transport mode (`dot git transport`) |
| `internal/guard` | Claude Code safety hooks: careful warnings and the edit freeze |
| `internal/module` | The apply modules: shell, git, packages, terminal, fonts, AI and the rest |
| `internal/noindex` | Finds build and cache directories and worktrees that Spotlight can index |
| `internal/profilesnap` | Versioned snapshots of the dotfiles profile (`dot profile`) |
| `internal/remote` | Mirrors a checkout to an ssh host and runs a command there (`dot remote`) |
| `internal/resourceguard` | Worker limits and supervised child processes for admitted jobs |
| `internal/secrets` | The age-encrypted secrets store |
| `internal/sliceutil` | Small generic slice helpers |
| `internal/snapstore` | Shared snapshot directory layout for the backup commands |
| `internal/syncer` | rsync engine for `dot sync` and `dot peer`: stores, filters, baselines, schedulers |
| `internal/template` | Embedded templates rendered into config files |
| `internal/toolversion` | Version ranges and family tool manifests |
| `internal/tunnel` | Cloudflare Tunnel SSH setup (`dot tunnel`) |
| `internal/ui` | Terminal styles, report and diagnostic rendering, and prompt primitives |
| `internal/ui/configure` | Init and reconfigure wizard, configuration summary and system detection |
| `internal/watchdog` | Runaway-process reaper, WARP heal and host health alerts |
| `internal/workspace` | Project registry and tmux layouts behind `dot open` and `dot hub` |
| `internal/ws` | Directory operations on the workspace and its mirror (`dot ws`) |
| `tools/gendocs` | Regenerates `docs/commands` from the cobra tree |

# Key design

- **Module interface**: `Check()` → `Apply()` — idempotent, dry-run aware
- **Profile inheritance**: YAML `extends` chain with field-level merging
- **go:embed**: Profiles, templates, and scripts compiled into the binary
- **SHA256 hash**: Skip writes when content unchanged, backup before overwrite
- **Non-fatal errors**: Module failures logged, remaining modules continue
- **Platform build tags**: Platform-specific code (xattr, launchd, systemd) via `//go:build`

---

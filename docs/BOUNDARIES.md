# Maru / agent-skills / dotfiles Boundary

`dotfiles` owns environment, AGENTS fan-out, policy overlays, versioned tool
installs, and selected agent orchestration. Maru owns its office
workspace app state. agent-skills (`askill`) owns generic skill sources and
deployment. Dot checks askill's capabilities before delegating selected skill
setup to it. Native, plugin, and system bundles remain owned by their installers.

The selectable agent environments are Claude, Codex, Kimi, Qwen, Grok,
OpenCode, Genspark Gencode, pi and Antigravity. Dot manages no add-ons:
ripwire, Open Code Review and GSD stay owned by their own installers, and
alean installs the ripwire engine it verifies. Project memory is
amem. asuite installs it. Dot manages registration as
described under `~/.copilot/mcp-config.json` below. claude-mem is retired, and dot neither
reads nor writes what is left of it.
Selection limits managed writes; it does not hide existing globally
discoverable skills from unselected agents. Gencode and pi install through
the managed npm prefix; Antigravity installs `agy` under `~/.local/bin` and
self-updates, so update operations defer rather than reinstall.

## dotfiles May Write

- `~/.claude/CLAUDE.md`
- `~/.claude/settings.json` (HUD statusLine block tagged `# dot-hud`, and only
  when dot owns the existing entry or `--force` is passed; `dot guard`
  PreToolUse hook entries tagged `# dot-guard`; and managed hook commands
  tagged `# dot-hook:<name>`). Entries owned by other tools are never touched.
  Notably NOT dotfiles-managed: `skillOverrides`, `permissions`,
  `enabledPlugins`, or hook entries outside `# dot-guard` and
  `# dot-hook:<name>`. Those belong to Claude Code's own UI (`/skills`,
  `/config`) or to whichever tool installed them.
- `~/.claude/hooks/<name>.sh` for each source in
  `~/.config/dotfiles/claude/hooks`, deployed with mode 0755. Dot never
  touches or deletes other files in `~/.claude/hooks`.
- `~/.config/dotfiles/claude` for private hook sources and
  `hooks-deployed.json`, which records the last deployed content hashes.
- `settings.json` in each discovered Orca profile home and in each configured
  `modules.ai.claude_config_dirs` directory, only for the managed
  `# dot-hook:<name>` commands. Other hooks entries and unmanaged files in
  `~/.claude/hooks` are never touched or deleted.
- `~/.claude/settings.local.json` when explicitly included in auth/local flows
- `~/.claude/.dot-lock` — a PID lock directory serializing writers of
  `~/.claude/settings.json`, held only for the duration of a
  `claudecfg.Mutate` call and removed on every exit path; never taken on a
  read
- `~/.claude/statusline-dot.py`
- `~/.claude/keybindings.json`
- `~/.config/claude/**`, except its `settings.json` when that file is a Claude
  profile's: the default profile of the home this run manages (`~/.claude`
  under that home, whatever `--home` or `$DOTFILES_HOME` selects), the
  directory `$CLAUDE_CONFIG_DIR` names when the run takes no explicit home,
  and every `modules.ai.claude_config_dirs` entry. A symlinked spelling of a
  profile directory or of the file itself, whether or not the profile has
  written that file yet, a hard link to the file, and a differently cased
  spelling of either on a case-insensitive volume name the same profile. That file is Claude Code's: `dot apply` does not render its
  settings template over it, and `dot apply --dry-run`, `dot diff` and
  `dot status` do not report that render as pending. The managed
  `# dot-hook:<name>` entries above still apply
- `~/.config/git/gitignore.global` — the global git excludes file
  (`core.excludesFile`), deployed whole by the `git` module from
  `internal/template/templates/git/gitignore.global`. The legacy
  `~/.config/git/ignore` it supersedes is removed by `dot apply`, and only
  when the file still matches the last managed content byte for byte; a
  locally edited copy is left alone
- `~/.config/git/github-transport.inc` — the GitHub transport mode (an ssh
  or https `url.*.insteadOf` block) that the managed `~/.config/git/config`
  includes when a GitHub user is configured. `dot git transport` rewrites it
  atomically when its probe picks the other mode; `dot apply` writes ssh mode
  only when the file is missing and never replaces an existing mode
- `~/.bunfig.toml` and `~/.config/pnpm/npmrc` are managed by the `node` module.
  With `XDG_CONFIG_HOME` set to an absolute directory inside the selected home,
  the bunfig is `$XDG_CONFIG_HOME/.bunfig.toml` instead, the path Bun reads
  once that variable is set; a value outside the home is reported and the home
  file is managed instead. The module creates missing files and reports a
  bunfig whose first line is not dot's header rather than replacing it. If a
  file dot owns differs from its template, the module backs up the existing
  file before replacing it in full. Both files and the pnpm directories must
  stay inside the selected home. The module refuses symbolic links and hard
  links at either file.
- With an explicit home, state reads and writes to
  `~/.config/dotfiles/config.yaml` stay inside that home. The state file
  must be a regular file with a single link if it exists.
- `~/.config/shell/30-ai.sh`
- `~/.maru/settings.json` and `~/.maru/sites.json` only during explicit AI
  backup/restore operations
- the global AGENTS fan-out targets, one per registered tool:
  `~/.claude/CLAUDE.md`, `~/.grok/rules/dotfiles.md`, `~/.codex/AGENTS.md`,
  `~/.kiro/steering/AGENTS.md`, `~/.kimi-code/AGENTS.md`,
  `~/.pi/agent/AGENTS.md`, `~/.qwen/AGENTS.md`, `~/.gemini/GEMINI.md`,
  `~/.copilot/copilot-instructions.md`, `~/.aider.conf.md`, and
  `~/.config/opencode/AGENTS.md`. Each is a whole file rendered from the
  agents SSOT. The Grok file contains only the blocks omitted from Claude.
  When those blocks disappear, dot removes the unchanged rules file and
  requires `--force` and a backup to remove an edited one. Other files in
  `~/.grok/rules/` and Grok's `config.toml` are outside this grant.
  Registering a tool adds a target here or the boundary test fails. Session transcripts
  (`~/.pi/agent/sessions/**`, `~/.qwen/projects/**/chats/**`) are
  read-only scan surfaces (`amem ingest` reads them; dot never does) and are
  never written. Selected Codex and Kimi targets honor `CODEX_HOME` and
  `KIMI_CODE_HOME`; OpenCode honors `OPENCODE_CONFIG_DIR`, then
  `XDG_CONFIG_HOME/opencode`. Explicit `--home` isolates these destinations
  from ambient profile overrides.
- `~/.qwen/settings.json` — only the additive `context.fileName` entry required
  to discover AGENTS.md; preserve existing filenames and unrelated settings

Dot-owned state trees:

- `~/.local/share/dotfiles/ai/policy/`: private owned Claude launch overlays,
  preference ownership receipts and mutation locks. Only the overlay's
  `permissions.defaultMode`, exact knowledge-tool `permissions.allow`, model
  and effort fields are generated; native
  `~/.claude/settings.json` retains its original ownership limits. Apply and
  rollback refuse foreign edits and symlink paths. These are machine-local
  derivatives of portable `modules.ai.policy`, not shared policy sources.
- `$CODEX_HOME/dot-policy-*.config.toml` (or `~/.codex/` without an override):
  dedicated generated native profiles containing model, effort, approval,
  sandbox settings and per-tool approval leaves for registered vmem, amem
  and ares bindings (ares: read tools only). They do not register servers or copy command/URL/auth
  definitions. Only files recorded in the local policy ownership receipt
  may be replaced or removed. Existing `config.toml`, legacy inline profiles,
  MCP server definitions and authentication stay untouched. Explicit `--home`
  ignores ambient profile locations.
- `~/.local/share/dotfiles/ai/sessions/`: private session receipts and curated
  checkpoints. Receipts contain no raw prompts or model output. Native session
  history remains agent-owned. A managed process may write its normal native
  session history; dot never copies it between providers or machines.

- `~/.config/dotfiles/agents`: the shared agents instruction SSOT
  (`AGENTS.md`), written by `dot ai agents init|pull|author|edit` (edit
  scaffolds a missing SSOT), by `dot apply` (scaffolds it on a fresh
  machine), by `dot ai restore|import`, and by `dot ai coauthor-guard`.
  `dot ai agents apply` alone updates the family instruction blocks using
  `asuite blocks --json`. It backs up the SSOT to
  `backup/agents-ssot/<timestamp>/` first and warns without changing the
  returned blocks if asuite is missing or the report or markers are malformed.
  Retired claude-mem cleanup also runs when asuite is missing.
  Dot also maintains the selected setup continuity
  policy block (backed up before upgrading an existing SSOT). This dir is synced between
  machines, so it holds no machine state
- `~/.local/share/dotfiles`: dot's machine-local data tree, holding the
  append-only AI audit log (`ai/events.jsonl`, one record per `dot ai`
  mutation), the agents apply state (`agents/state.json`, the
  last-applied hash of each target on this machine), and the timestamped
  backup trees (`backup/agents*/<timestamp>/...`) taken before agents
  SSOT and target edits. The apply state is written by every agents
  apply: `dot ai agents apply`, `dot apply`, `dot ai coauthor-guard
  apply --apply-agents`, and `dot ai restore
  --reapply-agents`. If saving the state fails after changing the Grok
  rules file, `agents/state.json.grok-pending` holds the written hash or
  a removal marker until the next successful Grok apply.

- `~/.local/share/dotfiles/ai/handoffs/<canonical-git-common-dir-hash>.jsonl`
  — append-only local curated development handoffs shared across project
  worktrees. Records preserve producer claims, UTC time, commit/worktree and
  artifact digests. Show marks stale evidence for revalidation; neither command
  expands raw transcript collection or publishes records externally.
- `~/.local/share/dotfiles/shims/container` — the `container` shim (POSIX
  sh, mode 0755) and `~/.local/share/dotfiles/container/state.json` — this
  host's own choice: the chosen backend, its binary and version, or that the
  host declined. Both are written by `dot container setup`, and by `dot apply`
  when `modules.container` is enabled and the host chose yes (a no writes only
  the declined `state.json`). The file stays out of the synced config, so the
  synced opt-in never installs a backend on a host that did not choose it. The shim
  directory goes on PATH through the shell module's `00-exports.sh`. Setup
  also removes `~/.config/shell/45-container.sh`, only when it still matches
  the old hand-written workaround byte for byte
- `~/.local/share/dotfiles/asuite/bin/asuite` is written by
  `dot ai suite install` after verifying the release archive's SHA-256 and the
  binary's version. The installer refuses to replace a non-regular destination.
  Release files are staged under `~/.local/share/dotfiles/asuite/.staging-*`.
  The installer writes a sibling `.asuite-*` temporary file and atomically
  renames it into place.
- `~/.local/bin/asuite` and `~/.local/bin/ast` are created by
  `dot ai suite install` as symlinks to the managed binary above. Dot preserves
  existing entries at either path and reports conflicts. A symlinked
  `~/.local/bin` is followed to its directory and new links use absolute
  targets. Both names are shared: a link to the suite store launcher
  (`<suite home>/bin/asuite`) or its alias (`<suite home>/bin/ast`) is also
  valid after asuite adoption, and dot never repoints an accepted link.
- `~/.local/share/dotfiles/tools/dot/` is written by standalone `dot update`
  and `dot rollback`: verified release binaries in `<version>/bin/dot`, the
  previously installed binary (a `snapshot-<sha256>` directory for a development
  build), `.staging-<version>-*` directories renamed into place, and relative
  `current`/`previous` links moved by temporary symlink + rename. Existing version
  files are never overwritten; activation prunes versions other than current and
  previous only when the shared family retention rule finds no process using
  them. Unknown process ownership or failed process inspection keeps them. `dot update` replaces
  the running flat standalone executable with a link through `current` (only
  without an explicit `--home`) and
  writes `~/.local/bin/dot` as a relative link through it; a conflicting PATH
  install is refused. Homebrew Cellar files are never written. `dot rollback`
  switches saved links and applies the same retention rule. With `--home X`,
  update and rollback write only X's install tree and PATH entry, leaving the
  invoking user's standalone executable intact. Guard hooks keep `current` unresolved (or use the
  owning Homebrew `opt/<formula>/bin/dot`), so no settings rewrite is needed
  during activation
- `dot ai models labels set`, `unset` and `adopt` can write the
  `dotfiles/ai-locations.yaml` map in the selected config directory.
  They replace the map atomically at mode 0600 and follow a symlink to
  its target. `labels list` and dry runs read local files only.
- `dot ai models names --apply` can replace or add one `name` field
  per existing model entry in Qwen `settings.json`, pi `models.json`,
  jcode `config.toml` and OpenCode's merged JSON/JSONC configs. It can
  also edit provider names in pi and OpenCode. Each replacement follows
  symlinks to the target and creates one owner-only `.bak-<timestamp>`
  copy alongside the target. Reports and dry runs only read these files.
- `dot ai models providers rename opencode` can rename a provider key in
  the V1 OpenCode config, edit its display name and update model references
  and provider-filter entries. Each changed file is replaced atomically
  through any symlink and backed up beside its target. The location map
  and plugin directories are read-only for this command.
- `dot ai gateway replace-model` can update Qwen `model.name` and
  `modelProviders` entry IDs, pi `settings.json`'s `defaultModel` and
  `models.json` IDs, jcode provider `default_model` fields and model IDs,
  and V1 OpenCode model references and provider `models.<key>.id` fields.
  These edits require an exact match with the selected gateway's URL.
  `dot ai gateway move` can update Qwen
  `model.baseUrl` and entry `baseUrl`, pi provider/model `baseUrl`, jcode
  provider `base_url`, V1 OpenCode provider `options.baseURL`, and the
  selected `ai.gateways.<name>.url` in dotfiles config. These changes use
  atomic writes and owner-only backups beside the targets. The replacement
  flows can also update the selected location-map entries and run a model
  probe after successful writes.
- `dot ai gateway use` can update Qwen `model.baseUrl` and `modelProviders`
  entry `baseUrl`, pi provider/model `baseUrl`, jcode provider `base_url`,
  and V1 OpenCode provider `options.baseURL`. It changes exact matches to
  other configured gateways' URLs or alternate URLs. Each changed config
  is replaced atomically, with an owner-only recovery copy beside the target.
  The command writes a change record under `ai/gateway/changes/`, the local
  gateway choice in `state.json`, and the published URLs in `endpoint.json`.
- `~/.local/share/dotfiles/ai/models.json` is the only state file written
  by `dot ai models --probe`. It stores machine-local observations and
  the last 50 changes, outside the AI backup and sync sets. It contains
  no keys. After the requests finish, a successful run locks the directory
  containing `models.json` while it reloads, merges and saves the state.
  The command reads the Qwen, pi, jcode and OpenCode model
  configs and the optional `~/.config/dotfiles/ai-locations.yaml` map.
  For a probe, it looks up the configured environment variable. If unset,
  it reads that name from the Qwen home's `.env` (normally
  `~/.qwen/.env`) or the jcode provider's `env_file`. Only jcode has a
  fallback. If the configured name is `ZHIPU_API_KEY` and the readable
  file has no usable value for it, `dot` checks `ZAI_API_KEY` in the
  environment and then in the same file. The jcode filename must match
  `[A-Za-z0-9_.-]+`. Its directory is `$JCODE_HOME/config/jcode/` when
  overridden. Otherwise it is `~/Library/Application Support/jcode/` on
  macOS or `$XDG_CONFIG_HOME/jcode/` (default `~/.config/jcode/`) on Linux.
  For a whole-value OpenCode `{file:path}` key, a probe reads the named
  regular file (up to 4 MiB). A leading `~/` uses the selected home and a
  relative path starts in the OpenCode config directory. OpenCode
  provider `options.headers` values are resolved the same way and sent
  with the probe. Only `--probe` without `--dry-run` runs a pi `!command`
  key through `/bin/sh -c` with stdin closed and stderr discarded, bounded
  by `--timeout` and 64 KiB of output. With `--home` or `DOTFILES_HOME`,
  the shell uses the selected home as its working directory, `HOME` and
  the base for pi and XDG configuration. The helper retains the caller's
  permissions and other environment variables. Header values,
  the command text and its output never reach the report, its JSON, the
  state or a log. The command never edits agent configs, or writes or
  backs up the map, env files or OpenCode key file.
- `~/.local/share/dotfiles/ai/eval/` stores imported evaluation records,
  run journals, and quarantine data outside the backup and sync sets, with
  owner-only files and directories. `dot ai eval import` and `dot ai eval
  run --send` (and its `--close` recovery) write the store. For a plan with
  repository cases, `run --controls` creates only the run lock in the store.
  Both `--controls` and `--send` use disposable local Docker containers.
  Recovery removes only containers labeled for the plan. It discards a
  repository trial journal without a start note and stores a started run.
  Generated changes enter the sandbox over standard input. Only an explicit
  `--keep-private` stores the model reply and patch with the run.
  dot reads the Git objects of the named repository, and writes neither to it
  nor its files to the host. Dry runs,
  plan, status, show, compare and export leave it untouched. Export writes
  only its explicit `--output` file when supplied and omits private case
  content by default. Trial plans are written only to the explicit
  `--output` file (mode 0600, never inside the store); `plan` sends nothing
  and `run` without an action flag previews only. Warm-up requests and load
  requests go to the same `<base>/chat/completions` endpoint and are
  bounded by the plan's request count and token budget.
- `dot ai eval select` and `dot ai eval decisions import` lock and atomically
  replace `~/.local/share/dotfiles/ai/decisions.json` (0600), outside backup
  and sync. The transient lock is `.decisions.lock` in that directory. An
  import that is refused or has nothing new leaves the file as it was. Dry
  runs, `decisions list` and `decisions show` create nothing.
  `decisions export` writes only the new file (0600) that `--output` names and
  refuses an existing one. These commands never change a profile, service,
  gateway or client.
- `dot ai eval adopt` appends dated receipts by atomically replacing
  `~/.local/share/dotfiles/ai/adoptions.json` (0600) under the transient
  `.adoptions.lock` in that directory, outside backup and sync. It reads
  gateway management data with GET and discovers agent settings without
  executing key commands. It changes no configuration or decision.
  `--send` also sends one model request per bound combo and expected route
  with the key from the variable that the deployment file names. No key,
  variable name or reply text is stored.
  `--dry-run` writes nothing. `adoptions` reads only local receipts.
- The promotion runner holds the gateway change lock and atomically
  replaces `~/.local/share/dotfiles/ai/promotions.json` (0600), outside backup
  and sync. It uses the existing model and combo writers with snapshots and
  the agent config writer with adjacent backups. It records an adoption
  receipt only after a matching configuration comparison. `promote --confirm`
  applies only a matching ready plan and changes no service. Only `--send`
  adds inference requests, one per distinct bound combo and expected route
  per gateway, including fallbacks. It checks request settings before applying
  the plan and sends only after the comparison matches. The journal records
  the checks without keys, variable names, URLs or reply text.
  `rollback --confirm` restores only the recorded combo steps and
  client files after checking all digests, gateway snapshots and adjacent
  config backups. The writers back up the displaced state. Added models
  stay listed. Either confirmation may settle interrupted journal entries
  under the lock before refusing a change. `promotions` reads the journal
  offline. Listing and both dry runs create no files or locks.
- `~/.local/share/dotfiles/ai/model-profiles.json` stores imported model
  profiles outside the backup and sync sets, as one owner-only file. Only
  `dot ai models profiles import` and `dot ai models profiles set` write
  the catalog under the same lock. Dry runs, list, show, convert
  and export leave it untouched. Export and convert write only their
  explicit `--output` file when supplied, and only to a new file.
- `~/Library/LaunchAgents/io.dotfiles.omniroute.plist` and
  `~/.config/systemd/user/dot-omniroute.service` are the OmniRoute service
  files installed by `dot ai gateway setup` on macOS and Linux, respectively.
  Linux setup reads systemd lingering status and leaves enabling it to
  the operator. Dot does not write OmniRoute's autostart files.
- `~/.local/share/dotfiles/ai/gateway/state.json` records host enrollment,
  the service bind, any pending install reconciliation, and the latest
  lifecycle events. It stays outside the
  synced configuration. The LaunchAgent writes OmniRoute output to
  `~/.local/log/dotfiles/omniroute.out.log` and `omniroute.err.log`.
  The Linux service sends its output to the journal. `dot ai gateway logs`
  prints lifecycle events and raw log locations. Gateway upgrades delegate
  recovery backups to OmniRoute, which owns those backup files.
- `~/.local/share/dotfiles/ai/gateway/**` holds dot-owned gateway records.
  `backups/<timestamp>-<change>.json` is the snapshot each route write
  (`dot ai gateway node set-url`, `combo set`, `model add`) takes before
  sending its change to the gateway's management API. Route commands send
  HTTP requests themselves and never run `omniroute`, whose startup writes
  OmniRoute state under `DATA_DIR`. Snapshots drop every field whose
  name can carry a credential (keys, tokens, headers, passwords) and the
  userinfo and query of URLs. Dot never restores a snapshot on its own.
  Replacement receipts under `changes/<id>.json` record the action, gateway,
  completion status and backup paths. They store no config bytes or credentials.
- `~/.local/share/dotfiles/ai/tooling-state.json` — private machine-local
  installation receipts: adopted provider/path/version/status/check time.
  Native provider files remain native-installer owned.
- `~/.local/share/dotfiles/ai/update-schedule.json`,
  `update-schedule.lock`, `update-schedule.out.log` and
  `update-schedule.err.log` in that directory — selected maintenance schedule
  state, nonblocking state-update lock and launchd run diagnostics
- `~/Library/LaunchAgents/com.dotfiles.peer.plist`: the peer scheduler,
  written by `dot peer setup` on the coordinator and removed by `dot peer
  setup --off`, a handover, a fence demotion and a peer `dot sync owner
  --set`/`--clear` that takes the coordinator role from this Mac.
- `~/Library/LaunchAgents/com.dotfiles.git-transport.plist` — the macOS
  user LaunchAgent that runs `dot git transport` at load and every interval,
  written by `dot git transport setup` and removed by `dot git transport
  uninstall`, with its log at `~/.local/log/dotfiles-git-transport.log`.
- `~/Library/LaunchAgents/com.dotfiles.ai.update.plist` — the macOS user
  stable-update job, owned by `dot ai update schedule enable|disable`
- `dot admit`, the selected-tooling updates and `dot ai update schedule
  enable` hold their slots in the admission state root below (the same slots
  as `dot admit`, #162). Since #515 dot's own installs and updates read and
  write the pressure history only in the `dot update` full maintenance gate,
  the scheduled `dot ai update` pass and the host check before a Homebrew
  formula upgrade in an interactive `dot ai update`;
  `dot admit` still does on every run. The former
  `/tmp/dotfiles-resource-<uid>/` store is no longer written.
- `/tmp/dot-ssh-<uid>/` — the owner-only socket directory for
  `remote.ssh_reuse: true`: one OpenSSH master socket (`<hash>.sock`) and
  one start lock file (`<hash>.lock`) per configured host name. Written only by remote commands that change
  the host; `dot remote status`, `dot remote job check`, `dot remote prune`
  without `--yes`, `--dry-run` and `--plan` never create it.
  Masters exit 60 seconds after their last session (ControlPersist).

Third-party files dot edits (each entry states what dot writes there and
under what condition; everything else in the file belongs to its owning
tool):

- `~/.config/git/config` — the `[hook "coauthor-guard"]` table
  (`command = ~/.config/git/hooks/commit-msg`, `event = commit-msg`),
  applies a warn or block mode and the installed git supports config-based
  hooks (2.54+). Configured hooks run in addition to `.git/hooks/*` and any
  repo-local `core.hooksPath`, so neither is touched; a `core.hooksPath`
  dot does not manage is left alone and is preserved across the git
  module's wholesale template rewrite of this file, while a leftover
  dot-managed one (`~/.config/git/hooks` from the pre-2.54 wiring) is
  removed as migration. dot never sets a global `core.hooksPath`. The same
  table is also rendered by the git module's `git/config.tmpl` when
  `modules.git.coauthor_guard` is set. No other table or key is touched.
- `~/.config/git/hooks/commit-msg` — the coauthor-guard hook script,
  written by `dot ai coauthor-guard` when the guard mode is warn or
  block
- `~/.claude-mem` — retired and no longer touched: dot reads and writes nothing
  there. Removing it, its plugins and its MCP entries is the person's own step;
  `dot` carries no command for it (docs/guides/agents.md carries the commands
  the native CLIs take). Archive it only once it is quiet: the bridge and sync
  agents stopped and the sessions that load them quit, so no process writes
  into the store while its data is being moved.
- Agent native memory stores: `<Claude config dir>/projects/*/memory/**`,
  `$CODEX_HOME/memories/**`, `~/.qwen/memories/**`,
  `~/.qwen/projects/*/memory/**`, the `MEMORY.md` indexes under
  `~/.grok/memory-v2/**`, and jcode's store through `jcode memory stats`.
  `dot ai memory audit` only reads them, for diagnostics. `dot ai memory
  archive --apply` may move whole files inside them: a Claude or Qwen file to
  `_archive/` in the same memory directory, a Codex file to
  `$CODEX_HOME/memories-archive/`, never a Codex generated file
  (`memory_summary.md`, `MEMORY.md`, `raw_memories.md`, `rollout_summaries/`)
  and never a store's index. dot never edits or deletes memory content or
  index files, and never writes jcode's store. Qwen memories stay excluded
  from backup and restore.
- `~/.config/dotfiles/agents/memory-markers.yaml` — the retired terms the
  audit checks. dot only reads it; the person writes it. Untracked, and synced
  between machines by `dot peer` with the rest of `~/.config/dotfiles`.
- `~/Library/LaunchAgents/com.dotfiles.claude-mem-bridge.plist` and
  `~/Library/LaunchAgents/com.dotfiles.claude-mem-sync.plist` — retired
  LaunchAgents. dot no longer writes either. Removing an installed pair is the
  person's own step, and the order matters: quit the Claude and Codex sessions
  that load the bridge, then unload a loaded agent before deleting its plist
  (`launchctl bootout gui/$(id -u) ~/Library/LaunchAgents/<name>.plist`), so
  no launchd job is left pointing at a file that is gone. dot writes no
  LaunchAgent for amem, which has no resident process.
- `~/.claude/plugins/marketplaces/thedotmack` — the claude-mem marketplace
  checkout. dot no longer refreshes it, and removing it is the person's own
  step: `claude plugin marketplace remove` and `claude plugin uninstall`, and
  the Codex ones through `codex plugin remove` and `codex plugin marketplace
  remove`, never by editing their files directly. dot prints no lines and
  writes nothing in the active Claude profile's `settings.json`
  (`$CLAUDE_CONFIG_DIR`, else `~/.claude`): that file is Claude Code's, the
  claude-mem keys in it are the person's to clear, and dot never touches a
  Claude profile other than the active one.
- the Homebrew service `sh.brew.container`
  (`~/Library/LaunchAgents/sh.brew.container.plist`) — created by
  `brew services start container`, which `dot container setup` runs on macOS
  when brew reports the service unregistered; dot never writes the plist.
  On Linux, setup may run `apt-get install`/`pacman -S` for docker or podman,
  `systemctl enable --now docker` and `usermod -aG docker`, through sudo and
  only when no docker or podman is present and the user accepts (or passes
  `--yes`); an existing docker is never changed
- `~/Library/LaunchAgents/com.dotfiles.watchdog.reap.plist` — the user
  LaunchAgent that runs the watchdog reaper on its configured interval,
  written and loaded by `dot watchdog setup` and removed by
  `dot watchdog uninstall` (macOS only)
- `/Library/LaunchDaemons/com.dotfiles.watchdog.warp.plist` — the root
  LaunchDaemon that runs the WARP heal pass, installed with sudo by
  `dot watchdog setup` when `watchdog.warp` is enabled and removed by
  `dot watchdog uninstall` (macOS only). Trust note: the daemon executes
  the same user-installed `dot` binary (with `--home` pinned to the
  installing user). On the single-user Macs dot targets that user already
  holds sudo, so the user-writable binary is not a privilege boundary;
  hardening it would need a root-owned copy refreshed on every dot
  update, which is a documented non-goal for now. The kickstart target is
  re-validated against Cloudflare's WARP daemon label shape at run time,
  so a local edit of `warp.json` cannot redirect the root daemon at an
  arbitrary service
- `~/.config/monit/monitrc` — the monit control file rendered by
  `dot watchdog setup` when `watchdog.monit` is enabled (mode 0600, which
  monit requires of its control file), and removed by
  `dot watchdog uninstall` (macOS only)
- `~/Library/LaunchAgents/com.dotfiles.monit.plist` — the user LaunchAgent
  that runs monit in the foreground against that control file, written and
  loaded by `dot watchdog setup` and removed by `dot watchdog uninstall`
  (macOS only)
- `/Library/Application Support/dot/screensharing-heal` — the root-owned
  helper (mode 0755) that runs `launchctl kickstart -k
  system/com.apple.screensharing`; installed with sudo by
  `dot watchdog setup` when `watchdog.monit.screensharing` heals, exec'd by
  monit through passwordless sudo when the VNC handshake on 127.0.0.1:5900
  fails, and removed only by the interactive-only uninstall prompt. Root
  ownership is the security property: the monit agent runs as the user, so
  the file sudo executes must not be user-writable
- `/etc/sudoers.d/dot-watchdog-screensharing` — the sudoers drop-in (mode
  0440) granting the installing user passwordless exec of exactly that
  helper path and nothing else; validated with `visudo -c -f` before it
  goes live, and removed only by the interactive-only uninstall prompt
- `~/Library/Logs/dot/monit.log` — monit's own log, written by the monit
  agent (plus the unit's launchd stdout/stderr logs beside it)
- `~/.local/state/dot/watchdog/` — the watchdog machine state: the resolved
  config snapshot (`watchdog.yaml`) the scheduled reaper reads, the
  cross-run CPU history (`samples.json`), the WARP heal bookkeeping
  (`warp.json`: consecutive failures, reconnect attempts, last daemon
  restart, resolved WARP daemon label), and the pre-hardening power values
  (`power.json`) that uninstall restores from; written by
  `dot watchdog setup`, every `dot watchdog reap`/`dot watchdog warp`
  pass, and removed only by the interactive uninstall prompt
- `~/Library/LaunchAgents/com.dotfiles.beszel-agent.plist` — the user
  LaunchAgent that runs the Beszel external-monitoring agent, sourcing the
  secrets-managed env file before exec'ing the brew-installed agent binary;
  written and loaded by `dot watchdog setup` when `watchdog.beszel` is
  enabled, and removed (the plist only, never the env file) by
  `dot watchdog uninstall` (macOS only)
- `~/.config/beszel/agent.env` — the Beszel agent env file (hub
  HUB_URL/KEY/TOKEN/LISTEN), secrets-managed: an age-encrypted archive ↔
  plaintext pair registered in the `dot secrets` entry table, so
  init/backup/restore cover it like the SSH key and shell secrets. Watchdog
  setup only probes its presence — it never reads, renders, or removes the
  file — and the beszel plist sources it at agent start
- `~/.config/dot/telegram.env` — the Telegram alert channel env file
  (TELEGRAM_BOT_TOKEN/TELEGRAM_CHAT_ID), a secrets-managed archive ↔
  plaintext pair like the Beszel env. The watchdog notifier reads it lazily
  when `watchdog.notify.telegram.enabled` is on, so a rotated credential
  takes effect on the next scheduled run without re-running setup; a missing
  or incomplete file disables the channel silently
- `<workspace>/.dotfiles/peer/alert-state.json` — the peer sync alert
  episode position (failing since, last sent), written atomically by
  `dot peer sync` only when Telegram alerting is enabled and a transition or
  reminder actually sends, and removed when a recovery sends. `--dry-run`
  never writes it
- `<workspace>/.dotfiles/peer/log/sync.log` and `sync.log.1`..`.3` — the peer
  run log. A scheduled `dot peer sync` rotates it past 10 MB (renames, keeping
  three old files), then appends dated start and exit lines and the run's
  output; launchd's redirect of the job's output points at the same file
- `<workspace>/.dotfiles/peer/alert.lock/` — the PID lock serializing peer
  alert reporting across overlapping runs (the sync run lock is already
  released by the time the outcome is reported)
- `~/.local/state/dot/admission/` — the resource-admission controller state:
  the slot directories (`slots/`, one per repo and slot index plus the shared
  maintenance slots and a background slot per running `dot peer sync` or
  `dot sync push`, each holding a `lease.json` with the owner pid/start,
  heartbeat and deadline; index 0 uses the unsuffixed class-hash name and
  higher indexes add a `-N` suffix, for the configured capacity up to eight and
  the overflow slots a `slot` bypass takes past it), the heavy-work pressure
  history (`history.json`), the verified
  native dot-update pressure and quiet-swap history (`history-prebuilt.json`,
  no longer written since #515; an existing file is left in place),
  the temporary override (`override.json`, written atomically under the root
  lock only by `dot admit relax` with `set_at`, `expires_at`, `ignore` and
  `set`, read by every gate
  evaluation and by status, and removed by `dot admit relax --clear` or by the
  gate that first sees it expired), and the per-scope notify dedup marks
  (`notify/`). `history.json` is written
  by `dot admit` gate evaluations and, through the same controller, by the
  `dot update` full maintenance gate, the scheduled `dot ai update` pass and
  the host check before an interactive Homebrew formula upgrade; slot
  acquire/heartbeat/release and defer notification also update this state.
  `dot admit status` reads pressure history without changing it.
  The root is the real user's (`$HOME`), never a `--home` or CODEX_HOME
  override, so one repository has one slot per user. Slots are removed by
  their owner's release or by stale-owner recovery; both pressure-history
  files and notify marks are small JSON files with no scheduled cleanup
- `~/Library/Logs/dot/watchdog.log` — the watchdog JSON-lines event log
  (`dot watchdog log` tails it), plus the reaper unit's launchd
  stdout/stderr logs beside it
- the power-management keys `sleep` (charger profile), `autorestart`, and
  `womp` via `pmset`, and `restartfreeze` via `systemsetup` — written only
  by `dot watchdog setup --headless`, after the prior values are saved to
  `power.json`, and restored by `dot watchdog uninstall` under the
  interactive-only restore prompt. No other pmset/systemsetup key is
  touched.
- `~/.kimi-code/mcp.json` — dot backs it up and restores it, and writes
  nothing into it: a leftover `claude-mem` entry is the person's to clear. Its
  `amem` entry belongs to `amem setup kimi`, never to dot
- `~/.gemini/config/mcp_config.json` — the Antigravity CLI (agy) shared MCP
  config: dot backs it up and restores it, and writes nothing into it. amem is
  set up per repository by `amem setup agy`, never in this global file
- `~/.qwen/settings.json` — dot backs it up and restores it, and writes no
  server entry into it; the `amem` entry belongs to `amem setup qwen`, and
  every key — Qwen's model, provider, auth, and UI settings — is the
  person's. Notably NOT dotfiles-managed: `~/.qwen/.env` (secrets),
  `~/.qwen/projects/**/chats/**`, `~/.qwen/memories/**`, and
  `~/.qwen/usage_record.jsonl` are machine state dot neither backs up
  nor restores
- `~/.copilot/mcp-config.json` — the `amem` entry under
  `mcpServers` plus `"type": "local"` and `"tools": ["*"]`, written by
  `dot ai mcp install amem`, and the same shape of `vmem` and `ares` entries,
  written by `dot ai mcp install vmem` and `dot ai mcp install ares`; every
  other server entry is preserved. The `ares` entry in Claude Code, Codex,
  Kimi, Qwen, pi,
  jcode and Antigravity configs belongs to `ares setup`, never to dot
- `~/.codex/config.toml` — the `tui.status_line` setting, patched by
  `dot ai hud apply`; the write is an atomic rename because Codex
  rewrites this file continuously. No other key is touched.
- `<workspace repo>/.git/index` and the repo's `HEAD` ref — moved
  together by `dot peer git realign --apply` through git's lockfile
  protocol (compare-and-swap `update-ref`, fast-forward only onto a
  strict descendant, the old value recorded in the reflog for undo;
  `--candidate-refs` only adds candidates, which must be strict
  descendants too).
  Only `--rescue` moves a branch sideways: HEAD's commits are first kept
  on a new `rescue/<yymmdd>-<branch>` ref (create-only; not while a
  branch named `rescue` blocks it; a pushed one also skips names the
  push remote's remote-tracking refs hold) and pushed where git pushes
  the branch (pushRemote, pushDefault, then its remote; only after
  `git ls-remote` shows the remote branches the rescue rests on
  unchanged since the last fetch, checked before anything is written;
  a branch mismatch's own upstream counts only when it visibly moved,
  not when it is deleted there, untracked here or unreadable)
  unless
  `--no-push` (a Git LFS repo, one the check cannot read, one whose
  push remote has a `rescue` branch, or one whose history has a commit
  with a rewritten twin in a remote branch's history, the history a
  rewrite took out, or where that cannot be checked, is rescued only
  with `--no-push`);
  then the branch, or for a branch mismatch the default
  branch (created with `branch.<name>.remote` and `.merge` pointing at
  origin's, or fast-forwarded; never while a linked worktree has it
  checked out, or is rebasing or bisecting it; HEAD re-pointed after
  re-checking it under the index lock), moves under the same protocol.
- `<workspace repo>/.gitmodules`: restored from the index by
  `realign --apply` only when it equals an older committed version or is
  missing (peer sync never carries it), then `git submodule sync` for the
  URLs it moves (`.git/config` and the submodule's default remote URL: its
  branch's remote, else origin), only in submodules the run names and that
  are not locked or mid-operation, each rewritten remote URL printed with
  its undo. With `--apply --fetch` a submodule whose gitlink commit is
  missing (and is a checkout of its own, never a directory git resolves to
  the parent) gets `git fetch --no-recurse-submodules` under git
  submodule's protocol rules (`GIT_PROTOCOL_FROM_USER=0`), after
  `remote set-url origin` when its URL moved (both URLs compared as git
  resolves them, `url.<base>.insteadOf` included); the old URL is put back
  if that fetch fails. Under the same flags a submodule that lacks a commit
  one of its parent's tied candidates records (and that the run does not
  leave alone) gets the same fetch from its current origin, once per run,
  before those candidates are compared.
- `<workspace repo>/.git` remote-tracking refs, `FETCH_HEAD` and objects:
  `dot peer git fetch` and `realign --apply --fetch` run `git fetch
  --no-recurse-submodules <remote>` in every repo they visit (linked
  worktrees and locked, staged, conflicting or in-progress repos excluded)
  before judging any, where `<remote>` is HEAD's
  branch's remote, else origin; a submodule fetches under git submodule's
  protocol rules (`GIT_PROTOCOL_FROM_USER=0`). HEAD, the index, branches
  and the worktree are not written by this fetch, and `--dry-run` skips it.
  Every git command these runs start runs no hook of the repo it works
  in: `core.hooksPath=/dev/null`, `core.fsmonitor=false`,
  `hook.<event>.enabled=false` for the events they fire (git 2.55), and
  `hook.<name>.enabled=false` for each hook the repo's config defines
  (git 2.54) (a push to a local-path remote still runs that remote's
  receive hooks). Otherwise the worktree is never written by git; preview
  (`dot peer git status`, default `realign`, `--dry-run`) writes nothing;
  linked worktrees and locked, staged, conflicting or in-progress
  repositories are never touched.
- home paths the operator lists in the peer store's
  `home-paths-tracked.txt`, on both machines: regular files and symlinks
  (including dangling links and links to directories) may be created,
  replaced or removed by the baseline-aware tracked pass of `dot peer sync`.
  Link targets are fingerprinted as strings and are never followed; symlink
  ancestors observed by preflight are refused. This is the existing path-based
  transport, with the concurrent-directory mutation window documented in
  `docs/CEILINGS.md`. Simultaneous conflicting edits and
  accepted deletions preserve the receiving payload under
  `~/.dot-peer-conflicts/<timestamp>/from-peer/`. The peer store's
  `baseline-home.manifest`, `baseline-home.peer-target` and `tombstones.log`
  record the tracked transaction. Existing provenance, propagation policy,
  deletion caps and dry-run restrictions apply to regular files and links.
  This allowance requires explicit tracked-path selection; it does not grant
  skill installation or ownership of a link's target tree. The additive
  `home-paths.txt` list does not authorize deletion propagation.
  Explicitly selected tool skill roots may participate in this peer filesystem
  transport. This is a transport exception to the direct-write prohibition
  below, not generic skill deployment: sources, installer bundles, registry
  entries and per-target ownership remain managed by their existing owners.
- host files the operator lists under `host_merge` in the peer config (for
  example `~/.claude.json`), on both machines: before the additive
  host-path pass of a two-way `dot peer sync`, the entries of the listed
  top-level JSON keys from both copies are merged into the newer copy,
  which is written here (atomic rename, mode and owner kept, a symlink
  refused) and pushed to the peer with its mtime from a private copy. The
  additive pass of every run excludes the listed files; a create-only pass
  (`rsync --ignore-existing`, regular files only) copies one that exists on
  one machine only to the other and does not replace a copy there (see the
  host_merge ceiling for rsync's own window). A `--push-only` or `--pull-only`
  run merges nothing and holds a file on both machines. Other keys are the
  newer copy's; an unlisted file is only ever copied whole, as before.
  Never a file under a tool skill root (refused before a run starts), or
  one the additive host pass does not move.
- launchd jobs and apps named by the operator in the peer profile's
  `hooks` (`.dotfiles/peer/config.yaml`): the jobs of their existing
  `~/Library/LaunchAgents/<label>.plist` disabled and booted out, or
  re-enabled and bootstrapped, apps quit or opened, only as listed: by
  `dot peer setup` (on_activate, also on a refresh), `dot peer setup --off`
  (on_deactivate), a handover (on_deactivate here, last), a fence demotion
  (on_deactivate) and a peer `dot sync owner --set/--clear` that takes the
  coordinator role from this Mac (on_deactivate). The disable and enable
  write those labels' entries in launchd's per-user override database
  (`launchctl disable/enable gui/<uid>/<label>`), so a bootout survives a
  reboot; only labels dot disabled are enabled again. dot never writes
  those plists or the apps' files; an unset `hooks` touches nothing.
- `<workspace>/.dotfiles/peer/hooks-disabled.txt`: the launchd labels the
  role hooks disabled, one per line, so `on_activate` re-enables only those.

### Remote hosts

`dot remote` writes on the host it is pointed at, never on that host's system
paths. On this machine it writes the admission leases under the existing state
root (one per mirror path and one per host) and, beside that root, one listing
per mirror it has sent to:
`~/.local/state/dot/remote-sent/<host>--<mirror key>.sent`, holding the paths
that run sent, so the next run deletes exactly the ones the checkout no longer
has. The file opens with the identity of the mirror it describes (ssh
destination, remote root, relative path, local checkout), is replaced by rename,
and one written for another mirror is read as no record rather than acted on.
The listing stays on this machine rather than on the host because two machines
can share one mirror, and a listing written by the other machine must never
drive deletions here. A run or verify with `--correlate` also keeps one record,
`~/.local/state/dot/remote-evidence/<handle>.json` (0600 in a 0700 directory,
replaced by rename). It holds the caller's ID, the operation, the plan ID, a
SHA-256 of the command, the result and times, never an argument, an environment
value or the ssh destination. The next record deletes those older than 30 days.
Every remote path is either anchored at the remote user's
`$HOME` or carries the host's `prefix`. The `remote:` block configures host roots,
image names and runtime name prefixes:

- `~/dot-remote` (`root`) — the mirrors: one directory per mirrored checkout, at
  `<root>/<path relative to remote.local_root>`, fed by rsync and read back only
  when a run has no record of that mirror and has to reconcile it; inside a
  mirror a run also removes, over ssh and by name, a directory the checkout now
  has as a file or a symlink
- `~/dot-remote/.dot-remote` — one record per mirror, named by the mirror key
  and holding the mirror's relative path, so `dot remote status` can size a
  mirror whose path is nested rather than guessing from the root's top-level
  directories; plus one `<mirror key>.claim` directory per mirror while a run
  holds it, whose `owner` file holds the machine name, pid, start time and the
  local checkout path of that run
- `~/dot-remote-git` (`git_root`, mode 700) — one bare repository per
  repository, `<name>-<hash>.git`, created once by `verify`; a verify pushes
  its commit to `refs/verify/<mirror key>/<sha>-<nonce>`, one ref per run, and
  the base branch beside it to that ref plus `-base`, and deletes both when it
  ends; no branch in the bare repository is written
- `~/dot-remote-src` (`src_root`) — the third-party clones `src` makes and
  analyzes; `src` creates the directory and writes nothing else there itself
- `~/.dot-artifacts-<random>` (mode 700) holds only the files selected for one
  `run` or `verify --dirty` invocation. It mounts read-only at `/dot-artifacts`
  and is removed when the invocation ends. The upload uses a private file in
  the local system temporary directory, removed once staging finishes.
- the image, named `<prefix>:latest` for a Dockerfile the host builds or the
  configured `image.ref` for one it pulls
- the cache volumes `<prefix>-<cache>`, one per `caches` entry, and the
  containers `<prefix>-<mirror key>` a run creates and removes,
  `<prefix>-verify-<mirror key>` a verify does, and `<prefix>-src-<name>`
  (`<prefix>-src-root` without a name) a src job does; verify/src containers
  carry an ownership label derived from this machine, admission store and job
  scope, so
  only the same local lease holder reclaims its running leftover
- `<jobs root>/<name>` for each `dot remote job` (`jobs.<profile>.root`,
  absolute or under the remote `$HOME`, default `~/dot-remote-jobs/<profile>`):
  `in/` fed by rsync with the job's input files and `out/` written by the job,
  deleted once the command and the collection both succeed and kept otherwise;
  the profile image `<prefix>-<profile>:latest` (or its `image.ref`) and the
  job containers `<prefix>-job-<profile>_<name>`

`dot remote job` writes on this machine only the `-o` directory it collects
`out/` into (same-named files are overwritten, others left alone),
`<local.root>/<name>` for a job that falls back to running here (default
`~/.local/state/dot/remote-jobs/<profile>/<name>`: `in/` holds symlinks to the
inputs; removed on success, kept on failure), and its `remote-job:<host>/<profile>`
lease under the admission state root.

`dot remote prune` deletes only with `--yes`; without it it lists. With `--yes`
it removes, on the host: a mirror directory under `root` and its record in
`<root>/.dot-remote`, under the mirror's own claim and only when the local
checkout is gone, no run holds that mirror or one nested in it, and no path
component below `root` is a symlink, nor is `<root>/.dot-remote` itself; leftover `refs/verify/` refs in the bare
repositories under `git_root`, unless the repository path is a symlink or does
not resolve directly under `git_root`, a verify of that key runs under any
prefix, or this machine holds a lease on the checkout; and stopped containers whose names are
one of dot's own forms (`<prefix>-<mirror key>`, `<prefix>-verify-<mirror key>`,
`<prefix>-src-<name>`, `<prefix>-job-<profile>_<name>`). On this machine it
removes the sent listing of each mirror it removed. Kept job directories under
a profile's `root` are listed and never removed.
Because those forms are told apart by their text, two hosts entries that reach
one host must not use prefixes where one is the other plus `-verify`, `-src` or
`-job` (for example `a` and `a-verify`): prune for `a` could not tell `a`'s
verify containers from `a-verify`'s run containers.

A run never copies anything back, and it removes the container it started on
every exit path except a SIGKILL: after a kill the next run of that path
removes the container left behind. The container name is derived from the
mirror's relative path, so a run removes the container a killed run, an older
dot, or another machine left under that mirror's name, before it syncs.

The exclusion two machines need is the claim directory, not those checks. A run
takes `<mirror key>.claim` with a `mkdir` before it syncs and releases it on
every exit path, so the winner of a race is the only machine allowed into that
mirror. A claim whose owner record names another machine, or another checkout,
defers the run; one that names this machine *and* this checkout is a leftover of
a dead run - the local path lease this run holds proves that - so it is replaced
and the container under the mirror's name is removed. A container that cannot be
removed keeps the claim in place, since that mirror still has a container in it.

## dotfiles Must Not Write Directly

- Legacy family-tool prefixes under `~/.local/share/dotfiles/tools/<id>/`
  are read-only to dot. To migrate tools previously installed by dot, use
  `dot admit --class maintenance -- asuite install <ids> --adopt` with those IDs.
  The standalone dot install tree is documented separately above.
- `~/.agenthub/releases`, where `ahub upgrade` keeps project daemons.
- any tool skill root outside the explicit peer filesystem transport above,
  including resolved alternate profiles and roots such as `~/.claude/skills/**`,
  `~/.codex/skills/**`, `~/.agents/skills/**`, `~/.gemini/skills/**`,
  `~/.gemini/antigravity/skills/**`, `~/.kimi-code/skills/**`,
  `~/.qwen/skills/**`, `~/.pi/agent/skills/**`, `~/.grok/skills/**`, and
  `~/.config/opencode/skills/**`
- `$AGENTHUB_HOME/skills/**` (default `~/.agenthub/skills/**`), legacy skill
  directories under `~/.maru/skills/**`, or a configured
  `modules.ai.skills.ssot_path`
- `~/.maru/env/**`

Dot may scan skill directories for diagnostics. Backups and restores exclude
skill trees. Dot calls `askill capabilities --json` before delegating selected
deployment through `askill setup <host> --skills <csv>`. Missing support defers
deployment. Dot keeps foreign entries intact and delegates only the selected
skills without retargeting. Automatic updates never enroll generic skill
sources. An explicitly selected native installer retains
ownership of its own bundle.

## asuite Owns

asuite manages family tool installs, updates, rollbacks and status. Dot
bootstraps the manager with `dot ai suite install` and checks the installation
with `dot ai suite doctor`. Adoption can replace existing family tool
entries in `~/.local/bin`, including regular files.

- The family store: asuite's suite store (default `~/.agenthub/suite`) and the
  legacy prefixes `~/.local/share/dotfiles/tools/<id>/` that asuite adopts.
  `~/.local/share/dotfiles/tools/dot/` stays dot's own install tree.
- `~/.local/bin/<bin>` entries for family tools. The `asuite` and `ast`
  entries are shared with `dot ai suite install`, which creates either one only
  when it is missing and accepts asuite's store launcher (`bin/asuite`) or
  alias (`bin/ast`) respectively. Dot never repoints an existing entry.
- Host MCP entries for family tools in host configs, except the Copilot
  entries `dot ai mcp install` writes. Agent-suite owns
  `~/.kiro/settings/mcp.json`. Dot reads it for AI settings backups. Restore
  and import skip the live write and report where to find the archived copy.
- Console plugin manifests for family tools.

The agents source (`~/.config/dotfiles/agents`) and its fan-out files stay
dot's. `dot ai suite doctor` reads host configs and `~/.local/bin` to report
asuite's version, family tools still served from the legacy store and host
entries that still name a path inside it; it writes nothing.

## Maru Owns

- `~/.maru/**`, including office workspace app state, settings, and `sites.json`.
  The explicit AI backup and restore flows above may write the two portable
  settings files.
- Legacy data under `~/.maru/skills/**` remains Maru app state. Existing
  Maru-created links into `~/.maru/skills` in Claude, Codex, Kimi, Qwen, Grok,
  and OpenCode profiles stay Maru-owned until `STAIxBWLB/maru#668` lands.

## agent-skills Owns

- `$AGENTHUB_HOME/skills/**` (default `~/.agenthub/skills/**`), including source
  configuration, active links, and deployment receipts.
- Generic skill symlinks in selected agent roots advertised by the installed
  askill release. Native, plugin, and system entries retain their existing owners.

## Conflict Rule

If this boundary changes, update the matching Maru boundary document
(`STAIxBWLB/maru/docs/BOUNDARIES.md`) and the workspace rule at
`~/workspace/work/_meta/rules/skills-ssot.md`.

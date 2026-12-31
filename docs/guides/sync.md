# Sync and peer

## Sync secret policy

`dot sync` excludes credential-bearing paths by default, including `.ssh`,
`.gnupg`, common cloud and package-manager credentials, and private-key and
keystore extensions. An operator can explicitly re-include these paths in
`allow.txt`; status and dry-run previews show every such sensitive override.
The `.agenthub/suite/secrets` store is excluded by default. A matching
`allow.txt` pattern opts it into the workspace mirror, and the same pattern in
the peer profile's `allow.txt` opts it into the peer workspace pass. These
entries appear as sensitive overrides in status and dry-run output.

## Filter rules

`exclude.txt`, `ignore.txt`, `allow.txt` and `include.txt` hold one rsync
pattern per line, in the `dot sync` and the `dot peer` profile alike.

- A pattern without a slash is compared with the last part of a path. In
  `allow.txt`, `x` brings back a file or directory named `x`, not the files in
  that directory; write `/path/x/**` for those. A pattern with `**` can match
  across directories.
- No rule in `allow.txt` brings back a Google Drive metadata file (`.gdoc`,
  `.gsheet`, `.gjam` and the like) or a directory with such a name: it is only a
  link to a Drive document. `dot sync filters show` lists the extensions.
- `include.txt` ignores the case of ASCII letters only. In a pattern with
  wildcards, the letters inside brackets and the character after a backslash
  keep their case.
- Wildcards compare bytes, so one `?` does not match a Korean syllable. Write
  `\[` for a literal bracket in a pattern that has wildcards. A pattern without
  `*`, `?` and `[` is plain text.
- A line that starts with `#` is a comment, and in `exclude.txt` and
  `ignore.txt` also one that starts with `;`.
- `dot` refuses a rule by name, before it plans or transfers anything, when it
  is a lone `!`, which clears the built-in secret excludes, or starts with
  `- `, `-_`, `+ ` or `+_`: `dot` reserves those, because rsync can read them
  as instructions. For a name that starts with one of those signs, write `[-]`
  or `[+]`. It also refuses a class inside brackets such as `[[:alpha:]]`,
  which depends on the locale, a NUL byte, and a rule of 1024 bytes or more,
  which rsync ignores with a warning. A rule in `include.txt` reaches that limit
  earlier, because every letter outside brackets is sent as four bytes (`a` as
  `[aA]`). In `exclude.txt` and `ignore.txt` it refuses a line that starts or
  ends with a space or tab or holds a carriage return (save those files with LF
  line endings).
- One run uses the rules it read at its start for the plan and the transfer. An
  edit during a run counts from the next one.
- `dot sync fetch`, and a mirror push that does not propagate deletions, run
  with any rsync while your rules use only plain names, single `*` and `?`. A
  rule with a `[`, a backslash or a `**` needs rsync 3.x (`brew install rsync`),
  because openrsync, the one macOS ships, can read it differently. Without
  rsync 3.x `dot` names the rule and its file and stops before it transfers
  anything. `include.txt` counts only in a push in include mode. A push that
  propagates deletions always needs rsync 3.x, whatever the rules are.
- `dot sync fetch` brings only what you name. A rule in `allow.txt` still lets a
  secret below a requested directory through, but it adds nothing from beside
  the requested paths. rsync skips symlinks, so on a local mirror `dot` reports a
  link, or a path below one, as skipped.

After an edit, `dot peer diff --list` must plan no deletion that you did not
make.

## Sync backups and conflicts

`dot sync push` keeps a copy under the mirror's `.sync-conflicts/<timestamp>/`
only when something could be lost: a propagated deletion, or an overwrite of a
mirror copy that changed after the last push. It also keeps one, to be safe,
when a file turns into a directory or link, or when it cannot prove the old
copy matched the last push. A routine update leaves no backup, and a mirror file the cloud rewrote with the same bytes and only a new
timestamp is not a conflict. `dot sync status` shows `Conflicts: N live` (the
conflicts the last push refused on) apart from `Backups: M directories
(size)`, and `dot sync status --json` carries `liveConflictCount` and
`backupBytes` next to `conflictCount` (retained backup directories). Old
backups stay until `dot sync conflicts prune`.
A directory in a peer conflict store that is not a dot timestamp (a backup made by
hand, say) is listed as a warning and never pruned, provided its name starts with
a letter or digit and holds only letters, digits, `.`, `_` and `-`; any other
name still fails the listing.

## Peer profile

Use a real folder for the workspace root on each Mac. If the root itself is a symbolic link, the worktree scan skips the checkout while rsync can still copy it. `dot peer status --json` and `dot peer diff` refuse that root. A peer sync checks which Mac is in charge before refusing to copy through the link. After a takeover, the old coordinator steps down when a regular `dot peer sync` reaches the new coordinator, even if its own root is a link. A named copy asks you to run `dot peer sync` without a path to finish that handover. A preview makes no changes.

Set `modules.gdrive_sync.local_path` in `~/.config/dotfiles/config.yaml` to the real folder. On the other Mac, update the path in `target` in `<workspace>/.dotfiles/peer/config.yaml` to match. Upgrade dot on both Macs so the other Mac reports the link. A link in a parent folder is fine. Links inside the workspace stay out of the copy.

Changing the path in `target` also changes which destination the baseline must match. The coordinator holds deletions on either Mac until a complete two-way sync with no pending deletions saves a baseline for the new target. Repeating the sync with the same deletions leaves them on hold.

1. Run `dot peer diff --list` on the coordinator. Check that the new target is the intended workspace and review each held deletion.
2. For each missing file, copy the surviving version back to the same relative path on the Mac missing it. Preserve the modification time. Leave the surviving copy in place.
3. Run `dot peer sync` on the coordinator without a path or direction flags. Once it completes, you can delete any files you still want removed and review the next sync with `dot peer diff --list`.

`dot peer` keeps its settings in `<workspace>/.dotfiles/peer/config.yaml`, one per machine (the store is gitignored). Keys besides those `dot peer init` writes:

Tracked home paths in `home-paths-tracked.txt` include regular files and symlinks,
including dangling links and links to directories. Links are compared by the
SHA-256 of their target string and are never followed. Link deletion and
retargeting use the same baseline, tombstones, conflict quarantine and
`max_delete` limit as regular files. Workspace payloads remain regular-file-only.
Populated-directory versus link replacements stop during planning; resolve the
node-type conflict explicitly before retrying. Pathnames containing control
characters retain the existing inventory restrictions. Ancestor preflight and
destination revalidation catch changes observed before transfer; the existing
path-based rsync protocol does not make checks atomic with a different process
replacing directories during the operation (see `docs/CEILINGS.md`).
Upgrade both peers before relying on link deletion propagation. Existing home
baselines contain no link history: the first complete sync records the current
links using the normal first-seen reconciliation rules; it cannot infer links
deleted before that baseline was recorded. Delete an unwanted link after this
first sync to propagate its removal. If both peers hold different previously
untracked targets, normal conflict quarantine preserves the losing copy.

| Key | Description |
|-----|-------------|
| `host_merge` | Host files (relative to `$HOME`) whose listed top-level JSON keys are merged from both Macs before the additive host pass of a two-way `dot peer sync`, e.g. `host_merge: {.claude.json: [mcpServers, projects]}`: every entry either copy has survives, the newer copy wins an entry both have and every other key. Without it the newer file wins whole; `dot peer diff --list` marks such hot files and warns about entries newest-wins would drop. The merge is a union: an entry removed on one Mac comes back from the other, so remove it on both. It applies to files the additive host list (`home-paths.txt`) covers, not tracked ones or files under a tool skill root. A listed file never goes through newest-wins: a regular file on a single Mac is created on the other where it is absent (rsync `--ignore-existing`), one on both is merged. A copy it cannot merge (a symlink, a directory, not a JSON object) stops a two-way run before anything moves, and `peer diff --list` shows why. A `--push-only` or `--pull-only` run merges nothing: it holds a listed file present on both Macs and says so. The config is per machine and only the coordinator's applies: set it on both Macs so it survives a handover, and upgrade dot on both first, since an older dot drops the key when it saves. |
| `owner_aliases` | Earlier names of the owner, written by `dot sync owner --rename <old> <new>` (in every profile, the mirror's too) so a Mac still answering to the old name keeps its role during a rename. Only the Mac being renamed records them; the coordinator retires them at the first complete peer sync where the peer records the new owner and this Mac answers to it; where the coordinator's peer run does not reach (a mirror-only workspace, or the mirror owner when another Mac coordinates the peer) they stay until the owner next changes (docs/CEILINGS.md). `--set`, `--set-self` and `--clear` always drop them; any other change to a different owner drops them. Not edited by hand. |
| `hooks` | Actions around this Mac's coordinator role, so the inactive Mac runs no jobs that write the workspace. `on_activate` runs after `dot peer setup` installs the scheduler (also the step a handover runs on the new coordinator, and the one a takeover names next); `on_deactivate` after `dot peer setup --off`, on the old coordinator in a handover, in a fence demotion before dot's own scheduler goes, and after a peer `dot sync owner --set/--clear` that takes the role from this Mac. Actions: `launchd-bootout <label-glob>` disables the jobs of `~/Library/LaunchAgents/<glob>.plist` (so a reboot does not load them again) and boots out the loaded ones, recording which it disabled; `launchd-bootstrap <label-glob>` re-enables only those and bootstraps the ones not loaded, so a job stopped outside dot (Maru's Stop) stays stopped. The glob starts with a literal prefix and never matches `com.dotfiles.peer`. Maru labels end in a hash of the workspace path (`com.maru.job.<id>.<hash>`), so `com.maru.job.*.<hash>` leaves other workspaces' jobs alone; a glob that matches no plist fails. `app-quit <App>` sends an Apple Event, which macOS allows per sending program: in a scheduled demotion that is dot itself, to be allowed under Privacy & Security > Automation when it first asks; until then the action fails and the app keeps running. `app-open <App>`. Each action has a one-minute limit. List `app-quit` of the app your terminal runs in last: quitting it ends the command. Upgrade dot on both Macs before adding hooks: a dot without hooks runs none, and an older dot also drops the key when it saves (later releases keep top-level keys they do not know, not a new sub-key of a known one; a handover to an older peer says so first). `--dry-run` lists them; results go to the output and the peer log; a failure never stops the command. Example: `on_deactivate: [launchd-bootout com.maru.job.*, app-quit Maru]`. |
| `include_submodules` | Carries submodule working trees, so uncommitted work inside a submodule reaches the other Mac. `dot peer init` sets it for the peer profile, and the cloud mirror leaves it off (submodules travel through Git there). It is coordinator config: `dot peer doctor` checks that both Macs agree. |
| `remote_dot` | Path of the `dot` binary to run on the other Mac (`~/` is that Mac's home). Unset, a peer run probes `~/.local/bin/dot`, `/opt/homebrew/bin/dot`, `/usr/local/bin/dot`, the Linuxbrew path and `command -v dot` there, and uses the newest release; a dev build is used only when nothing else is installed, with a warning. Set it to use a dev build; scheduled runs read it too. |

The regular peer sync leaves a linked worktree out, on both Macs. A folder it cannot check for one (most often a `.git` file or a Git folder that cannot be read) stops the run with that folder and the next step, unless a rule already leaves the folder out. Upgrade dot on both Macs for this, including a binary that `remote_dot` names: an older dot on the other Mac reports such a folder as a plain one, and the regular sync then pulls its files.

If a worktree's exclude rule reaches 1,024 bytes, rsync ignores it. The regular sync, its preview and `dot peer diff` stop before listing or copying files. The rule includes a leading slash and extra bytes to escape characters such as `[`, `*` and `?`. Move the worktree to a shorter path. If the old path is no longer a worktree on either Mac, remove its line from `.dotfiles/peer/worktrees.txt` on both Macs and retry. You can still copy an unrelated folder by naming it.

A plain folder whose path differs from a linked worktree only in letter case or Unicode form (`run/feature` on one Mac, the worktree `run/Feature` on the other) stops the regular sync, its preview, `dot peer diff` and a named copy that would carry it, before anything is copied and whichever disks the two Macs have: on a disk that keeps the two as one name, the copy would write into the checkout. Rename one of the two, or leave the plain folder out in `ignore.txt`. When the worktree no longer exists, delete its line from `.dotfiles/peer/worktrees.txt` on both Macs. The regular sync knows the worktrees it lists itself and not one inside a folder that a rule already leaves out: when `node_modules/feature` is a worktree on one Mac, leave `Node_Modules/` on the other out as well. For a named copy, both Macs also check each part of the path, even inside an ignored folder. For example, if one Mac has a linked worktree at `.worktrees/Topic`, naming `.worktrees/topic` or `.worktrees/topic/file.txt` stops the copy even on disks that keep the spellings apart. Name the checkout exactly to copy it. The regular sync refuses another spelling of a name it never copies (`.GIT`, `.Dotfiles`) in the same way.

If the coordinator has the marker `.dotfiles/nfd-normalized`, `dot peer diff` and `dot peer sync --dry-run` check both Macs for pending NFD renames before listing files. This includes one-way previews. A rename can change which paths match an ignore rule or a worktree. If names need to change, the preview stops and lists them by Mac, children first. It leaves both workspaces unchanged. If the other Mac cannot report the full list, run `dot update` there and check the binary selected by `remote_dot`.

To preview before syncing, rename the listed entries to NFD on the indicated Macs in the order shown and retry. When ready to sync, run `dot peer sync` on the coordinator with the same options except `--dry-run`. It renames the entries first, then syncs and can transfer or delete files. Running `dot sync names normalize` separately on the other Mac can select different names because it uses that Mac's own filters.

After both Macs finish the NFD rename, the coordinator checks both worktree lists again before it plans transfers or deletions. If a parent folder moved, the checkout stays excluded under its new path in that same run. A missing or unreadable checkout alone never removes an exclusion. If the second status check fails, the renames remain in place and the sync stops before copying files. Restore the connection or fix the reported problem and retry `dot peer sync`.

Regular peer and mirror syncs exclude `.dotfiles` and `inbox/gdrive` at the workspace root from transfers and propagated deletions in both directions, whether each is a file or a folder.

To copy work that the regular peer sync leaves out (a folder in `ignore.txt` or `exclude.txt`, a worktree, a build folder), name it: `dot peer sync <path>...`. A path starts at the workspace root, or is absolute. Preview with `--dry-run --list`; use `--push-only` or `--pull-only` for one direction.

- The file with the newer modification time wins, compared in whole seconds. The replaced copy is kept under `.sync-conflicts/<time>/` on the Mac that received the file. Two different files from the same second count as equal when their sizes match. When the sizes differ, the receiving Mac's file is replaced; a two-way run pulls first, so the other Mac's file wins and this Mac's copy is kept.
- Nothing is deleted. A file you deleted on one Mac comes back from the other on a two-way run; use `--push-only` or `--pull-only` to avoid that.
- Inside a named folder, a link on the receiving Mac where the sender has a file or a folder, and a file where the sender has a folder, is replaced and kept under `.sync-conflicts/<time>/`. The file or folder that a link points to is not touched. A named path that exists on both Macs must be the same kind on both, or the run is refused; one that the receiving Mac does not have is created. `--list` names a folder that is created empty with a trailing slash (`run/x/`), in the preview too, and writes a line break as `\n` and a backslash as `\\`. When only one of the two disks tells upper from lower case and a folder is spelled differently on each, the preview can name such a folder where the run also copies the files in it.
- `node_modules`, `.venv`, build output, caches, nested worktrees, `.git`, symlinks, sockets, named pipes and secrets inside a named folder stay out. Name such a folder itself to copy it (`<folder>/node_modules`). A worktree inside a named folder stays out in both directions, also where the regular sync never reads the folder, so naming `.worktrees` copies no worktree of either Mac: name the worktree itself to copy it. The same status request checks for other spellings of worktrees along each named path. Even a single file can be inside one. If the other Mac cannot confirm this check, run `dot update` there, including for the binary named by `remote_dot`, then retry. A folder in a named folder that the other Mac cannot check, and a worktree whose name no filter rule can carry (a line break, or a path of about 1,000 bytes), stop the run before anything is copied, unless a rule already leaves them out. `.git`, symlinks and secrets are never copied this way, in any letter case; a secret needs an `allow.txt` entry.
- When you name `inbox`, both Macs leave `inbox/gdrive` alone in any letter case, whether it is a file or a folder. This rule applies only at the workspace root. A path such as `inbox/project/inbox/GDrive` follows the usual copy rules.
- A worktree arrives as plain files without `.git`: a copy to read or run, not a checkout.
- A path you name must be valid UTF-8 so both Macs can check it. If the other Mac cannot check a folder for worktrees, the error gives the cause and what to repair. For a worktree or failed check with an invalid UTF-8 name, the other Mac reports the nearest parent it can name. The copy proceeds if its rules exclude that parent. Otherwise rename the entry on the other Mac and retry.
- If a parent folder's `.git` file cannot be read, you can still name a readable linked worktree below it or a path inside that worktree. The regular sync still stops at the parent. If the worktree is on the other Mac, run `dot update` there so it can report the worktree. Without that confirmation, a path that the regular sync might carry stays blocked.
- A path that the regular sync carries is refused. That includes a folder whose rule covers only its contents (`/folder/*` or `/folder/**`), because `allow.txt` can still open files in it. If no `allow.txt` entry can match the folder itself or something in it, add `/folder/` to `ignore.txt` and check with `dot peer diff --list` what the regular sync carries. Keep the rule you have: it can cover other folders too. Two names where one lies inside the other are refused too. Two names of one run that differ only in letter case or Unicode form (`Result.csv` and `result.csv`, or `Run/a` and `run/b`) are refused before anything is copied, whichever disks the two Macs have: rename one, or, where both Macs keep the two names apart, name them in separate runs. A name typed in another letter case than its folder lists on this Mac (`x/run` for `x/Run`) is refused with the spelling to type; only the Unicode form is taken from the disk. An unreachable peer is an error.
- The run changes no sync state: the baseline, deletion records, run history and alerts stay as they are.

A plan with more deletions than `max_delete` is refused with a digest of its exact deletion set. Review the set with `dot peer diff --list`, then run it once with `dot peer sync --approve-deletes <digest>`; a set that changed since refuses again with the new digest, and the config is never edited. Scheduled runs write dated start and exit lines to `.dotfiles/peer/log/sync.log`, which rotates at 10 MB and keeps three old files.

---

## Sync and peer operating model

If a sync preview finds a stale lock, it leaves the lock folder and its contents in place. Check that no sync is running. When you are ready to apply the changes, repeat the command without `--dry-run`. For `dot peer diff`, run `dot peer sync` with the same home. If you set `--home` or `DOTFILES_HOME`, the suggested command includes that home as `--home`.

A link loop or I/O error at `lock.pid` leaves the owner unknown and stops the run. Check that the file is readable before retrying. In this case `dot sync status` keeps the push delay warning visible if a push is overdue. A missing or empty `lock.pid`, or a permission denial when reading it, follows a different rule. Sync treats the lock as held for one hour after the lock folder's last modification. After that, a real run can reclaim it.

Both `dot sync names normalize --yes` and `dot sync names trim --yes` warn and skip the rename when another sync holds the lock. Other lock failures return an error.

`dot sync` sends a Git-aware union: root-repository tracked files plus approved untracked binary extensions, minus submodules, junk, and deny-by-default secrets. `allow.txt` records an explicit secret exception. A baseline-unknown mirror file stages under `inbox/gdrive/` for manual routing. The baseline also records every file a mirror push sent, even when rsync then stops with an error (a `--max-delete` stop comes after every transfer), so a file a live process removes while the push runs is a workspace deletion on the next push rather than a baseline-unknown mirror file. A push that leaves a planned deletion in the mirror fails. Local mirror pushes with delete propagation select rsync 3.x from PATH or the Homebrew fallback paths. Delete propagation refuses before any transfer when no modern client is available (`brew install rsync`). Pushes without deletes, and `dot sync fetch`, can still use an older client, unless a filter rule needs rsync 3.x (see Filter rules above). Status shows the selected binary path and version. A deletion can still remain after an I/O error or because a filter protects the name. `dot sync status` shows `Push stalled` when the last push run refused (a preflight block such as a missing mirror included, a pause excepted) or failed, or when the scheduler is on and no push completed within three intervals; a run that skipped files after an error (rsync exit 23) does not count as completed.

Run `dot sync names normalize --store=peer --dry-run` and then `--yes` for selected NFC-to-NFD names. It refuses invalid UTF-8, symlinks, and canonical collisions, moves deepest paths first, and rolls back completed moves on error. Names Dropbox and Windows cannot store (a segment ending in a space or period) are excluded from push plans and uploads; a mirror-only copy of such a name that the baseline proves the workspace put there (left by a rename) is a leftover, which a push with delete propagation moves into the workspace's `.sync-conflicts/<ts>/from-mirror/` when there are no more than `max_delete` of them (a budget apart from the push's own deletions). Any other mirror-only path with such a name may be a cloud file and is only listed. A push never sends symlinks, so a workspace file replaced by a symlink is treated like a deletion. With delete propagation on, the push moves the mirror copy into the same `from-mirror/` folder while the baseline proves it; an unproven copy is a conflict that only `--mode=force` moves. `dot sync names trim --dry-run` and then `--yes` renames the trailing-whitespace ones under the same preflight and rollback rules. Profiles use stores below `<workspace>/.dotfiles/<profile>/`; the peer profile shares the cloud workspace lock while other custom profiles do not.

`dot peer` is two-way peer sync, not the cloud mirror. Its deletion propagation quarantines baseline-recorded removals. Host paths split by list: entries in `home-paths-tracked.txt` get the same baseline-aware semantics (deletes propagate, simultaneous edits quarantine the losing payload under `~/.dot-peer-conflicts`), while entries left in `home-paths.txt` alone stay additive with newest-mtime wins — `.claude.json` included. Neither pass carries `~/.claude/skills/synced`, even under a listed `.claude/skills`: each Mac downloads it from the Claude account. Both lists take clean home-relative paths only (no `.` or `..` segment, no `//`). `home-paths.txt` ends a record at LF or CR, as rsync's `--files-from` does, and refuses an entry with leading or trailing space. `home-paths-tracked.txt` ends a record at LF only, trims the space around each entry (a CRLF ending included), and refuses an entry with a CR inside it, as `dot peer home-paths tracked set` does. `dot peer sync` refuses a list that breaks these rules before any workspace pull, push or name normalization. A complete two-way run drops tracked baseline records under `~/.claude/skills/synced`, even when the tracked list holds no other entry. rsync only ever reads the list `dot` writes from the validated entries. `dot peer init` and `dot peer setup` seed the tracked list, with the Claude auto-memory entry included only when both machines share the workspace path. Keep the same dot version on both machines before scheduling because older peers do not understand tombstones. The coordinator records simultaneous conflicts in `peer-conflicts.log`; an offline peer exits zero for safe scheduled laptop runs.

Both `dot peer home-paths set` and `dot peer home-paths tracked set` refuse entries at or under `.claude/skills/synced`, including aliases that resolve there. Existing lists ignore those direct entries. `dot peer sync` refuses a non-ASCII alias of a covering directory, such as `.claude/ſkills`, and names the canonical directory when it can be synced as a directory. If a symlink makes that spelling unsuitable, list the sibling paths you want to sync individually, outside the excluded directory. Use the same dot version on both Macs so each side reports the resolved paths it excludes, including aliases that exist only on the peer. When the peer has a Claude directory or a resolved skills path outside the canonical location, it checks the coordinator's selected paths for aliases before the host passes run. An outside-home link leaves unrelated selections eligible for sync. The alias check ignores a selected path with a regular file in place of a parent directory. Rsync reports the path conflict during transfer. If either machine encounters another error resolving a selected path or its skills directory during the alias check, sync stops before the host passes and names the failing path. If an alias cannot be expressed as an exclusion, list the sibling paths you want to sync individually.

Peer host passes filter `.agenthub/suite/secrets` out when a covering entry
such as `.agenthub` or `.agenthub/suite` is selected. To opt the store into the
host pass, list the store or a path under it directly in `home-paths.txt` or
`home-paths-tracked.txt`. Status and dry-run output identify these entries as
sensitive overrides. The seeded peer `allow.txt` does not include the store.

With Telegram alerting on (above), `dot peer sync` reports its outcome through the watchdog notifier's transition/rate-limit alerter: a real transfer or safety-refusal error alerts critical, a two-way run that holds destructive transitions (baseline unchanged) warns, a complete run quarantining more deletions than `quarantine_threshold` warns, and the first complete run after an episode sends one recovery message. One message fires at the ok→fail transition, then at most one reminder per `reminder_interval` while the condition persists; the episode state lives in `<workspace>/.dotfiles/peer/alert-state.json`. The designed-clean shapes — an unreachable peer, a fence demotion, a lost scheduled lock race — never alert. `--dry-run` sends nothing and writes nothing. An alert delivery failure is a stderr warning and never changes the run's exit code, error, or baseline semantics.

Peer host paths exclude `known_hosts`, `~/.maru/env`, plugin caches, `~/.codex/auth.json`, and `~/.codex/config.toml`: they are trust, absolute-runtime, or keychain-coupled state rather than portable workspace settings.

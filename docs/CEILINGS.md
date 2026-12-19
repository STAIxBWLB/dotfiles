# Accepted ceilings

This document records deliberate limits in dotfiles that are acceptable at
today's operating scale. Each section names the code boundary, why the limit is
accepted, and the concrete event that would require a different design.

## Process-wide manifest serialization

`internal/syncer/manifest.go` uses the process-wide `manifestMu` at the four
rewrite-style save sites: `SaveBaselineManifest`, `SaveImportsManifest`,
`AppendTombstones`, and `RewriteTombstones`. It does not use one lock per
manifest file, so independent manifest writes in one process serialize.

This costs nothing while `dot` is effectively single-threaded. Replace it with
per-manifest coordination if `dot` begins concurrent manifest writes.

## Guard hooks are not a sandbox

`internal/cli/guard_cmd.go` describes `dot guard freeze`: it denies editor-tool
writes outside the selected directory, but cannot stop shell writes such as
`sed` or `tee`. `internal/guard/careful.go` also deliberately splits shell
commands with a heuristic rather than parsing Bash.

The guard is a speed bump, not a security sandbox; parsing every Bash write
target is a losing arms race. Replace this limit only when the product adopts a
real sandbox or an enforcement point that covers shell execution.

## Peer first-contact trust on first use

`internal/syncer/rsyncbin.go` connects with
`StrictHostKeyChecking=accept-new` while retaining `BatchMode=yes`.
`internal/syncer/peer_commands.go` also excludes `known_hosts` from peer sync,
because it is per-machine trust state and merging it is meaningless.

Trust on first contact is standard for this personal fleet. A stricter policy
would prompt, and a prompt in a batch-mode scheduled run is unusable. Replace
it if the fleet gains managed host-key distribution or an interactive trust
enrollment flow that works before scheduling.

## Whole-file manifest writes

`internal/syncer/manifest.go` builds complete baseline and imports manifests in
memory and commits them with `atomicWrite`; it does not stream records to disk.

The simpler all-at-once write is not worth changing below six figures of files.
The upgrade trigger: replace it with an incremental index or directory-mtime
pruning when the workspace tree reaches six figures of files.

## Preview cannot prove an openrsync transfer

`internal/syncer/rsyncbin.go` documents that `dot sync push --dry-run` never
sends file data. It therefore cannot expose the openrsync protocol failure that
a real `-aHAX` transfer can hit, and `RemoteRsyncPath` probes the peer before
the transfer instead.

This is structurally different from ordinary preview limits: no preview output
can predict a protocol path it intentionally does not execute. Replace the
pre-transfer probe only if rsync provides a non-mutating protocol negotiation
that validates the same data-transfer capability.

## Newer state schema field shapes

`internal/config/state.go` peeks `schema_version`, warns that a file came from
a newer `dot`, names `dot update`, and returns the decode error when an unknown
newer field shape is incompatible with this binary. The binary must not pretend
to understand a newer state document whose fields no longer decode into its
current types.

This ceiling protects data rather than guessing at an unsafe migration. Replace
it only when the state format supplies a backwards-compatible representation or
a versioned migration that this binary can prove is lossless.

## Stale per-profile scheduler units

Scheduler artifacts are resolved once, per profile, at the config resolution
point, and `internal/syncer/sync_cmd_ops.go` reads that resolved layout off the
Config, so a unit installed for a non-default profile now lands at a
per-profile path. A
unit written by a binary from before that change sits at the default path
instead, and `dot` does not remove it: it can keep firing beside the corrected
unit, against the same tree.

Cleanup is withheld rather than attempted because it cannot be done safely yet.
Removing the stale unit means enumerating profile names that no longer appear
in any config, and a scheduler subcommand that deletes service-manager
artifacts has to carry its own dry-run and idempotence contract before it can
be trusted to guess at them. A preview that removes a unit is the failure this
would introduce.

Replace this limit when scheduler cleanup gains that contract, or when the
scheduler records the profile it was installed for so historical units can be
identified without enumeration. Until then, operators upgrading across the
per-profile change remove the stale default-path unit by hand.

## Local home quarantine is not listed by `dot sync conflicts`

The tracked host-path pass (`internal/syncer/peer_home_tracked.go`)
quarantines on both sides: the receiving machine's
`~/.dot-peer-conflicts/<ts>/from-peer/`. `dot sync conflicts` and its prune
cover the remote home root over ssh (the "remote home" tree in
`internal/syncer/sync_conflict_ops.go`), but the LOCAL home root is not a
conflict tree: `ConflictTrees` walks only the workspace and the mirror, and
`ListConflicts` only understands a `.sync-conflicts` directory name.

Accepting this is deliberate for now: the local copies are the coordinator's
own pre-delete payloads, small and few at current operating scale, and making
the conflicts walker understand a second root name is a wider change than the
feature needs. Replace this limit when the conflicts listing learns
named-root trees; until then, prune `~/.dot-peer-conflicts` by hand.

## Unplanned peer switch window

`internal/syncer/peer_handover.go` implements `dot peer takeover`: the Mac
becoming active installs the replica the last coordinator pushed after its
last complete run and adopts ownership with a higher epoch. Anything the old
coordinator changed after that run — unpushed commits and uncommitted work —
never reaches the new coordinator's baseline. When the old Mac returns, the
first run reconciles precisely and the active Mac's simultaneous edits win,
but the pre-replica-gap edits are simply absent.

This is accepted: the alternative (machine-to-machine Git transport,
checkpoints, or `refs/peer/*`) was rejected by the owner on 2026-09-27 for
conflict and loss risk. The window is one sync interval, and the workspace
rule of pushing on every commit keeps it small. Replace this limit only if a
safe machine-to-machine state channel is ever designed.

## Tracked-home directory mutation window

`internal/syncer/peer_home_tracked.go` validates local and peer ancestors before
inventory, transfer and quarantine, and revalidates local destinations before
receiving planned changes. It retains the existing path-based rsync and rename
protocol: a different process under the same user can replace a checked
directory after the check and before the filesystem operation. Preflight is
not a descriptor-based containment boundary or an atomic lock shared with native
installers. This window also existed for regular tracked-home files.

The personal peer fleet uses owner-controlled home trees. Static symlink
ancestors and observed stale destinations fail closed, while native writers
do not participate in dot's transaction lock. Replace this transport with
descriptor-anchored local operations and a corresponding remote protocol if
directory replacement during sync is observed, or if multi-user/adversarial
filesystem containment becomes a requirement.

## Replacing a home file keeps a check-then-rename window

`internal/fileutil/home.go` (`replaceHomeFile`) writes a changed home file
beside the target and puts it in place from there. A file `dot` creates is
published with a hard link (`publishNewHomeFile`), which refuses a target
another process created after the check, so creation keeps the
`O_CREATE|O_EXCL` guarantee it had before the temporary file existed. A file
`dot` replaces is renamed over instead: `os.Root` has only `Rename`, which
replaces whatever holds the name, and neither it nor the portable filesystem
interfaces offer a rename that requires the name to still denote the inode that
was read. `unchangedHomeFile` re-checks the target immediately before the
rename, so a file another process creates or rewrites inside the instant after
that check is overwritten by the replacement.

The window is one rename within one directory, over a file `dot` manages in the
owner's own home, and the replacement content is what that owner's config
renders to. Replace this ceiling when a caller has to apply into a home other
processes write concurrently, or when an atomic compare-and-swap rename is
available on every platform `dot` supports: the replacement then publishes
only against the inode that was read.

## host_merge read-merge-write race

`internal/syncer/peer_host_merge.go` (`mergePeerHostFiles`) reads both copies
of a `host_merge` file, merges them and writes the result on both machines,
pushing the merged bytes from a private copy. The additive pass of every
run excludes these files by config, and the create-only pass that copies a
regular file on one Mac only does not replace a copy (a one-way run holds a
file on both). An app that rewrites the file between the last
check and the write (Claude Code saving `~/.claude.json` while `dot peer
sync` runs, often from inside a Claude session) loses that rewrite. A
running app that later saves a stale copy changes only its own Mac, and the
next two-way run's merge brings the missing entries back there.

No lock exists that Claude Code honors for `~/.claude.json`. The merge
re-reads both copies right before it writes, then re-checks the local
file's size and mtime and reads the peer's copy again just before the
write; a file saved in between is decided again from the new copy (three
attempts, then the run stops before the additive pass). What is left is
the local write itself on this Mac, and on the peer the time from that
second read to the push (one ssh connection and a one-file rsync). The
create-only pass leaves a copy that appeared during the run alone except in
the milliseconds between rsync's existence check and its rename of the
received file over the path.
Replace this if the app gains a lock or an atomic update protocol, or if
lost entries are reported in practice.

## Owner aliases outside the coordinator's peer run

`internal/syncer/sync_store_ops.go` (`RenameOwner`, `RetireOwnerAliases`)
keeps a renamed owner's earlier names in `owner_aliases` so a Mac still
answering to the old name keeps its role mid-rename. Only the Mac being
renamed records them (the other Mac's migration step records none), and only
the coordinator retires them, at a complete peer sync. Where that run does
not reach (a workspace with no peer profile, or the mirror owner when
another Mac coordinates the peer) they stay until the owner next changes, and
after an offline rename they stay until the other Mac runs its printed
`--local-only` step (each peer sync past the fence says so), so
a Mac that later answers to a retired name (a reinstall that comes back as
the default `<Name>s-MacBook-Pro`) passes the mirror owner guard there.

A reused default name on a reinstalled Mac of the same user is the only
trigger. Replace this if mirror-only workspaces gain a point where both
Macs are known to record the new owner, or if a reused name is seen in
practice.

## Unknown config keys, top level only

`internal/syncer/local_store.go` (`keepUnknownConfigKeys`) keeps the
top-level keys of a profile's `config.yaml` that the running dot does not
know, so an older dot saving the file (a handover's adopt on the peer, a
stale binary) no longer drops them. A key nested under one it knows (a new
sub-key of `hooks` or `propagation`) is still dropped by that save. A key
retired from `LocalConfig` later stays in the file until it is deleted
explicitly, and a new key that depends on a known one (the way
`owner_aliases` depends on `owner`) is carried unchanged when an older dot
changes the known key, so the newer dot must check it against that key on
load. A top-level merge key (`<<`) is not carried: the known keys it set
are written by the struct, and an unknown key it alone supplied is lost
(the anchored source key stays). An alias used as a key counts as the key
it names. A kept value whose aliases loop, or expand past 10,000 nodes,
refuses the save. Releases from before #196 drop every unknown key.

Replace this when a struct-valued key gains a sub-key that must survive an
older dot's save, or when a key is retired.

## Rescue reads the newest 50 upstream commits

`internal/syncer/gitrescue.go` (`rescueChainLimit`, `bestOnChain`) scores
only the newest 50 commits on the upstream or default branch's first-parent
chain when it looks for a `--rescue` target. A branch whose files match a
commit older than that stays diverged or unclassified, with the suggestion
to rebase or merge by hand; nothing moves. Every commit read costs a content
comparison, and a peer sync delivers recent work, so the match is near the
tip.

Replace this if a real workspace reports a rescue target further back, by
raising the cap or bisecting the chain by content.

## Rewrite twins by author, date and subject

`internal/syncer/gitrescue.go` (`rewriteTwins`) recognises a history
rewrite by twins: a different commit with the same author, author date and
subject, which `git filter-repo`, a rebase or an amend keep (#216). The
`rewritten-upstream` class, the refusal of a pushed rescue, and the
ahead-unpushed warning (#219) rest on it. A rewrite that also changes
authorship or dates, or one that leaves no twin (a commit dropped on its
own), is not seen: the repo stays `diverged` or `ahead-unpushed`, and its
suggestion can name a push. The check runs offline on refs this repo has
fetched: a rewrite not yet fetched is caught before a rescue push by the
remote check (#220) when it moved the upstream or, for a branch mismatch,
origin's default branch or HEAD's own upstream (not a separate push
remote), but an `ahead-unpushed` repo is still told to push. A branch
mismatch's upstream deleted on the remote is let through, since that is how
a squash merge ends; a rewrite of it shows as twins only if this Mac
fetches it before the remote drops it.

The other side: a twin says two histories share a commit's metadata, not
which one is the rewrite. A cherry-pick, a rebase-merge whose branch is
still on the remote, or the tracking ref of a branch the remote dropped
(fetched without `--prune`) also makes one, so such a repo's rescue is
refused unless `--no-push`, and an `ahead-unpushed` one is warned instead of
told to push; the warning names both readings and asks to check which remote
branch holds each twin before any push. Reading both whole histories
is the cost, paid for `ahead-unpushed` repos and those a rescue is suggested
for.

Replace this if a rewrite tool that rewrites dates is used, or a missed
rewrite is reported: compare trees or patch ids instead of metadata.

## Replica bootstrap trust

A takeover validates the pushed replica (`<workspace>/.dotfiles/peer/replica/`
with `meta.yaml`) by per-file sha256, a reverse-target check against this
profile, and a generation counter (`<workspace>/.dotfiles/peer/replica-generation`)
that must not go backwards. The FIRST takeover on a store that has never
recorded a generation accepts whatever the replica says: there is no local
evidence to compare against, and the channel that wrote the replica is the
same ssh trust the sync itself runs on.

Accepting a first-seen replica is deliberate: rejecting it would make every
first unplanned switch impossible, which is the exact moment takeover exists
for. The generation counter closes the stale-replica hole from the second
switch onward. Replace this limit if the replica gains a signature or a
second, independent provenance channel.

## Container translation table

`internal/container/translate.go` translates a finite set of Apple
`container` verbs and run/create flags into the docker dialect. It finds the
image with a fixed list of Apple options that take a value: an option it does
not know is read as a boolean, so the scan can stop early and leave a later
`-c` or `-a` untranslated, which docker reads as `--cpu-shares` or
`--attach`. Unknown verbs and flags pass through untouched, and short-flag
clusters (`-c4`) are not split. `volume prune` keeps docker's scope, which
removes anonymous volumes only, while Apple's removes every volume no
container references. The table tracks Apple's CLI by hand.

Replace this when upstream ships a Linux build, or when daily use needs a
verb or flag the table misses: add the row and its test.

## Container DNS injection

`internal/container/host.go` (`InjectDNS`) adds `--dns` for every
`modules.container.dns` server on each shim call, because apple/container has
no default-DNS property (apple/container#1449) and Cloudflare WARP's resolver
blocks the vmnet DNS proxy (apple/container#402). A user `--dns` or
`--no-dns` among the options suppresses it, so a `--dns` value given to
another option also does. On Linux it covers `run` and `create` only.

Replace this when apple/container#1449 lands: set the property in setup and
drop the injection.

## Cwd as the owner of busy unshaped work

`internal/admission/uncovered.go` attributes uncovered heavy work to a
repository by the process's cwd. A process caught only by the CPU rule counts
as host load when its cwd lies outside every repository (#294) or when a
completed probe cannot read its cwd and `ps` confirms another user owns the
process (#608). These exceptions only clear the unknown-ownership check.
Install, update, upgrade, sync and CI work still block the maintenance slot
in both cases (#611).

With an unobserved cwd, a build, test or install shape still blocks for any
owner. CPU-only work also blocks if the caller owns it or the UID is unknown.
If the cwd is readable but Git identity lookup fails, ownership remains
unknown and the job blocks. On macOS, one unreadable PID leaves other
readable cwds intact. If the probe times out, is killed or returns truncated
output, every job in the batch blocks admission, regardless of its owner. A
root caller can read every cwd, so `lsof` exiting 1 with no record at all is
not a completed probe there either: every job in the batch blocks that
attempt, and every later attempt while `lsof` keeps failing the same way
(#616). The same exit and silence also appear when every probed process has
already exited, and telling those apart would mean reading `lsof`'s stderr.
Those processes are gone from the next scan, so a job that merely finished
costs one refused attempt; a refusal that repeats is the accepted cost of
never trusting an empty answer about a root caller's batch.

So unshaped work that builds or tests a repository from a directory outside it,
such as a Gradle daemon under `~/.gradle`, a VM process running a container
build, or a script runner started from `~`, is not deferred. A single such
process can also stay under the pressure thresholds on a many-core host. Native
compiler children (`rustc`, `clang`, `swift-frontend`, `ld`) are still
name-shaped and still block. Revisit this when such unshaped builds cause a
missed deferral: attribute work through the process tree's repository
arguments, or add the tool's name to the shape rules.

## Admission slot cap per scope

`internal/admission/slots.go` caps one scope's slot capacity at
`MaxSlotsPerScope` (8) and a `slot` bypass adds at most `MaxOverflowSlots` (8)
more, so a repository or the maintenance class holds at most 16 leases.
`admission.slots.heavy_per_repo` and `admission.slots.maintenance` reject
anything outside 1-8 (`internal/admission/policy.go`).

The cap bounds the acquire loop: `AcquireWithOptions` walks indexes from 0 and
creates or stats each slot directory in turn, so an unbounded capacity would
make a contended acquire proportional to the configured number. Sixteen
concurrent heavy leases is far past any real build and test mix on a workstation
or a GPU host, and the pressure gate defers new work long before that many are
useful. Revisit this if a shared host needs more concurrent leases: raise the
constant and replace the ordered scan with an index bitmap.

## Cross-machine remote runs per host

`internal/remote` counts a host's runs in the admission store's per-host scope
(`HostScope`, one scope per host name) against `remote.hosts.<name>.max_runs`,
and the store lives in this machine's state root. Two machines pointing at one
host therefore hold two independent counts and can each start `max_runs` jobs;
nothing on the host enforces the total.

What the host does enforce is one run per mirror, and it enforces it as a claim
rather than as a check. Every mirror has a claim directory under the record
directory (`<root>/.dot-remote/<MirrorKey>.claim`): a run takes it with `mkdir`
before it syncs and releases it on every exit path, so the winner of a race is
the only machine allowed into that mirror. The loser defers, is told whose claim
it found, and is handed the command that clears it. A container found running
besides the claim is reported the same way, and one found stopped is removed
before the sync.

The claim's name comes from the mirror's path relative to `remote.local_root`
(`MirrorKey`), not from this machine's absolute path: two machines that mirror
the same relative checkout to one host contend for one claim and one container
name, and a different local path landing on the same relative path is one mirror
on that host, by design.

A claim is only reclaimed by the machine that left it, and only for the same
checkout. The machine name and the checkout path in the owner record, plus the
local path lease the new run holds, are what prove the previous owner dead, so
that case is taken over automatically and every other claim - another machine's,
or another clone's on this machine - is reported instead of removed: nothing here
can prove that run is gone. A person clears it with the command the defer prints.
Revisit this when two machines sharing one host regularly collide: move the
liveness proof onto the host itself (an owner pid there and a heartbeat file
under `<root>`), which also gives the load probe a place to record what it saw,
and let the claim's own staleness decide a takeover instead of a person's
judgement.

A claim also outlives the run that could not remove its container, on every path
that removes one: the takeover before the sync, and the last act of an
interrupted or dropped-connection run. That keeps this machine's next run of the
same checkout as the one that retries, instead of a person clearing a claim whose
container is still inside the mirror. The cost is a claim that stays until that
next run or a person removes it.

## What a remote run may delete from a mirror

A mirror cannot tell a file the checkout dropped from a build output the host
made, so the deletion set cannot be read off the mirror. `internal/remote`
records what this machine sent to each mirror (one file per host and mirror key,
in this machine's state directory, opening with the identity of the mirror it
describes) and the next run deletes exactly the recorded paths that are gone
from disk, through `--delete-missing-args`, which touches nothing it does not
name. The ignore files are not read for this, because a filter file cannot carry
git's semantics: rsync takes `.gitignore`'s patterns as plain excludes, so a `!`
negation is lost and a stale pattern protects a file git lists.

Two limits follow. A mirror this machine has no record for - its first run, a
state directory that was lost, or a record written for another mirror - is
reconciled once instead of subtracted from: the run lists what the mirror holds
(files and symlinks, not following a link), drops every path this checkout still
has and everything `git check-ignore` covers, and deletes the rest, so the stale
tree of an older checkout goes and the host's build outputs stay. A run that
cannot read that listing deletes nothing and records nothing, so the reconcile
happens again next time rather than being spent on a record that never described
the mirror. The listing is over ssh and is the one part of a run that grows with
the mirror's size; the built-in exclude names are pruned from the walk so
`node_modules` and `target` are not read file by file. And the record is this
machine's own view: a file another machine sent is not this machine's to delete,
so a mirror shared by two machines is cleaned by each of them for its own files
only. Revisit this when a mirror is written by something other than `dot
remote`, or when the record has to be shared between machines: the subtraction
then has to name the sending machine per path.

A record that cannot be written is made unusable rather than left as it was,
because the older listing describes a send this run did not make: a file sent
now and lost from the checkout before the next run would never enter a deletion
list. The run removes the record and empties it when the state directory refuses
the removal, and the next run reconciles, which is a whole listing of the mirror
in place of one subtraction; when both the removal and the emptying are refused,
the warning names the record file to delete, since that is the run's own limit
reached and only a person can clear it.

One exception to that protection, accepted with it: a path the checkout turns
from a directory into a file or a symlink is sent with `--force`, because rsync
cannot otherwise replace a non-empty directory, and the previous behaviour was a
run that failed on that change and on every run after it. Everything the host
built under that path goes with the directory, since a build output under a path
that is now a file has nowhere to live. `--force` acts only on the path being
replaced; every other file the checkout left alone keeps the host's copy. Where
that directory holds a name on the exclude list, rsync protects it on the
receiving side as well, so the run removes the directory itself over ssh first,
only for a listed file or symlink it did not send under that name last time,
never for a path rsync itself would not send under the exclude list (a dry run
answers that, and a listed name the dry run cannot print as itself - a backslash
or a control character - costs one dry run of its own), never through a symlink
on the mirror, and only when the mirror holds a real directory there. A path
that is not a checkout has no listing to compare against: its one plain pass
meets the same refusal, so the run takes the path from rsync's own line naming
the directory, keeps it only when the checkout now has a file or a symlink
there, and runs the pass once more; a name rsync printed in its escaped form is
left alone, since the line does not spell a path rsync can be given back. A
directory the checkout deletes outright is the other shape, and there the files
it sent go while a build output beside them stays, with rsync's "some files
vanished" (24) accepted on that pass alone. A failed pass prints at most five
lines of stderr above rsync's summary, so a tool that reports more loses the
earlier ones, and the error names `--dry-run` as the way to see the plan.

## Verify/src container recovery

`verify` and `src` identify their containers with a label derived from the
invoking machine name, admission store root and local lease scope. A process holding the same
local lease can remove a matching running leftover; a foreign, missing or
unreadable label never authorizes that removal. This relies on machine names
being distinct when two machines use identical admission store paths.
Changing the machine name or state root requires manual cleanup of an old
running container. The runtime still arbitrates simultaneous creation of
the same container name; verify refs remain unique per run.

Accepted because it recovers a locally killed process without guessing
whether another machine is alive. Revisit if machine-name collisions or
stronger cross-machine identities are required.

## Prune and another machine's verify

`internal/remote/prune.go` removes a leftover `refs/verify/<key>/...` ref only
while no container whose name ends in `-verify-<key>` runs on the host, under
any prefix (two prefixes on one account share `git_root`, and a ref is named by
the mirror key alone), and this machine holds no lease on that checkout. A
verify pushes its refs before its container starts, so a verify started by
another machine, or under another prefix, in that gap (push done, container not
yet running) can have its ref removed, and that verify then fails at its fetch.
Nothing is lost: the commit is still in the checkout, and the verify is simply
run again.

Accepted because the gap is a few seconds, two machines verifying one checkout
on one host is rare, and closing it needs a host-side claim for verify like the
one `run` takes. Revisit if a verify is reported failing at its fetch while a
prune ran, by having verify take the mirror claim around push and fetch.

The same window covers mirrors: claims are per exact mirror path, so a run of a
nested or parent mirror that another machine starts between prune's listing and
its `rm -rf` is not excluded either. Same cause, same revisit trigger.

## Git transport is re-probed only on a schedule

`internal/gittransport/gittransport.go` decides the GitHub transport (ssh or
https) when `dot git transport` runs, and `internal/cli/git_transport_cmd.go`
schedules that run only through a macOS LaunchAgent. Git resolves
`url.*.insteadOf` before a transport starts, so a fetch that hits a blocked
SSH endpoint fails until the next probe, up to one interval later. Linux hosts
have no schedule and switch only when the command is run by hand.

The block this answers is rare and lasts hours, so a ten-minute lag is
acceptable. Revisit it if a Linux host needs the switch unattended (add a
systemd user timer), or if git gains a per-request transport fallback.

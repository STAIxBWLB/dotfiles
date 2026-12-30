## dot peer doctor

Check that a peer sync would work before running one

### Synopsis

Probe everything that silently breaks a peer transfer.

Checks, and why each exists:
  local rsync    a non-login shell finds macOS openrsync before Homebrew's
                 3.x; openrsync escapes non-ASCII names in the inventory
  reachability   an offline peer must be a clean no-op, not a failure
  peer dot       the newest release among the peer's dot installs; a stale
                 build at ~/.local/bin/dot must not shadow it
  remote rsync   macOS 26 ships openrsync, which cannot receive -aHAX from a
                 3.x client — and --dry-run never surfaces it, because a dry
                 run ships no file data
  clock skew     "newer wins" is only meaningful if the clocks agree
  disk headroom  the receiving side has to hold the payload
  keychain       tokens there cannot be transferred, and cannot even be
                 verified over ssh — a reminder, not a failure

Then both machines are compared, each check with the command that fixes it
and the Mac to run it on: rsync on each side; names not in NFD, judged by
the sync's own rules; which machine is the coordinator, their owner
epochs and whether their profiles point at each other, as the sync's fence
decides it (a takeover's pending fence settles at the lower epoch's next
run); a scheduler only on the coordinator; a takeover replica on the other
Mac that a takeover would accept; the config only the coordinator's copy
applies (max_delete, propagation, filter files, host_merge,
include_submodules, filter_mode) where it differs, and a host_merge that
would stop the coordinator's sync. The doctor writes nothing on either Mac.

If the coordinator has the NFD marker, pending renames on either Mac stop
both dot peer diff and dot peer sync --dry-run. Without the marker, the
coordinator refuses to sync if it has non-NFD names. A pull can bring in
such names and stop the next sync.

```
dot peer doctor [flags]
```

### Examples

```
  dot peer doctor
  dot peer doctor --self
```

### Options

```
  -h, --help[=true|false]   help for doctor
```

### Options inherited from parent commands

```
      --ascii[=true|false]     use ASCII markers regardless of locale
      --color string           color output: auto, always or never (default "auto")
      --config string          path to custom config YAML
      --dry-run[=true|false]   show what would be done without executing
      --home string            override home directory (for admin setup of other users)
      --verbose[=true|false]   show library and debug logs on stderr
      --yes[=true|false]       unattended mode (skip all prompts)
```

### SEE ALSO

* [dot peer](dot_peer.md)	 - Sync the workspace directly to another machine over SSH


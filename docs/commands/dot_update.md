## dot update

Update dot binary to the latest or a selected version

### Synopsis

Download and install the latest dot release from GitHub, or select an exact
stable release with --version X.Y.Z (including a downgrade). Standalone installs
keep versioned binaries and activate them through current; dot rollback restores
the previous binary without downloading. Homebrew owns its versions, so
--version and dot rollback are unavailable for Homebrew installs.

A Homebrew install, cask or formula, is upgraded through the brew that owns it
instead: when the installed tap recipe matches the verified native release, dot
verifies the release before brew upgrade. Stale or changed tap metadata takes
the standard Homebrew upgrade, after brew update; a formula install that brew
update moves to the cask is then updated as the cask. A pinned formula is left
alone. Updates take the host-wide maintenance slot but are not deferred for host
load.
Use --homebrew to target an existing Homebrew install from a standalone dot
binary. --check only reports the latest version and which path an update would
take, and why the verified-prebuilt path is skipped when it is. --wait 30m
waits for a busy maintenance slot instead of deferring at once.

```
dot update [flags]
```

### Examples

```
  dot update
  dot update --check
```

### Options

```
      --check[=true|false]      only check for updates without installing
  -h, --help[=true|false]       help for update
      --homebrew[=true|false]   target the installed Homebrew dot cask or formula
      --version string          install this exact stable release (X.Y.Z or vX.Y.Z), including downgrades
      --wait duration           wait up to this long for the maintenance slot instead of deferring (e.g. 30m)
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

* [dot](dot.md)	 - User environment & workspace management tool


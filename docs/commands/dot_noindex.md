## dot noindex

Report build dirs and worktrees Spotlight can index

### Synopsis

Report regenerable directories and linked git worktrees that sit where
macOS Spotlight indexes them. Nothing is written.

Spotlight skips any path with a dot-prefixed component and any directory
whose name ends in .noindex, judged on the real path. The
.metadata_never_index marker, chflags hidden and tmutil addexclusion no
longer keep it out (macOS 27), so the fix is where the directory lives:

  - move it under a dot-prefixed directory (a repo's .worktrees/, ~/.cache),
    using git worktree move for a linked worktree so Git keeps track of it;
    recreate a Python virtualenv as .venv instead, since its scripts keep
    the old path, or
  - keep the real directory dot-prefixed or *.noindex and leave a visible
    symlink at the old path where an app expects a fixed one.

System Settings > Spotlight > Search Privacy also excludes a path in
place, added by hand. The Cleanup and indexing section of the dotfiles
maintenance guide gives the commands for each way, including the repair
step after a plain mv.

With no arguments this scans the default roots: project trees
(~/workspace, ~/Sites, ~/orca, ...) are walked for node_modules, target,
dist, venv, `__pycache__` and linked worktrees, and cache trees
(~/node_modules_store, ~/Library/Caches) are judged at the top. Pass
paths to walk those instead. build/ and out/ are not reported: that is
where finished deliverables land, and they should stay findable.

```
dot noindex [path...] [flags]
```

### Examples

```
  dot noindex
  dot noindex ~/workspace --verbose
```

### Options

```
  -h, --help[=true|false]      help for noindex
  -v, --verbose[=true|false]   list every directory found
```

### Options inherited from parent commands

```
      --ascii[=true|false]     use ASCII markers regardless of locale
      --color string           color output: auto, always or never (default "auto")
      --config string          path to custom config YAML
      --dry-run[=true|false]   show what would be done without executing
      --home string            override home directory (for admin setup of other users)
      --yes[=true|false]       unattended mode (skip all prompts)
```

### SEE ALSO

* [dot](dot.md)	 - User environment & workspace management tool
* [dot noindex uninstall](dot_noindex_uninstall.md)	 - Remove the LaunchAgent older releases installed


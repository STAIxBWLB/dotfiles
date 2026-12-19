## dot noindex

Report build dirs and worktrees Spotlight can index

### Synopsis

Report regenerable directories and linked git worktrees that sit where
macOS Spotlight indexes them. Nothing is written.

Spotlight skips any path with a dot-prefixed component and any directory
whose name ends in .noindex, judged on the real path. The
.metadata_never_index marker, chflags hidden and tmutil addexclusion no
longer keep it out (macOS 27), so the fix is where the directory lives:

  - move it under a dot-prefixed directory (a repo's .worktrees/, ~/.cache);
    move a linked worktree with git worktree move so Git keeps track of
    it (after a plain mv: git -C REPO worktree repair NEW_PATH); recreate
    a Python virtualenv as .venv instead of moving it, since its scripts
    keep the old path, or
  - keep the real directory dot-prefixed or *.noindex and leave a visible
    symlink where an app expects a fixed path, for example:
    (cd ~/orca && mv workspaces .workspaces && ln -s .workspaces workspaces)

System Settings > Spotlight > Search Privacy also excludes a path in place.
It has to be added by hand there; sudo mdutil -P /System/Volumes/Data
shows the list.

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


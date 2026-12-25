## dot remote verify

Verify an exact commit in a fresh host checkout

### Synopsis

Push PATH's exact commit (HEAD, or with --dirty a throwaway commit of the
working tree) to an owner-only bare repository on the host, check it out fresh
in a container next to the base branch, and run COMMAND there. Without a
command, the matching remote.projects entry's 'verify' runs. The real git
history lets a repo's own gate (diff against main, commit checks) run unchanged.

--dirty stages the working tree (tracked files plus untracked ones no ignore
rule covers) in a throwaway index and writes a commit object on top of HEAD:
the checkout's index, branches and refs are untouched. The base is
remote.projects.<path>.base, or the remote's default branch. The pushed ref is
deleted when the job ends. verify and run of one checkout exclude each other.

--plan --json prints the resolved launch environment without acquiring a slot.
For an execution, --json writes one completion receipt to stderr after cleanup.
--correlate ID also keeps local evidence of the command and prints its handle on
the next line; 'dot remote evidence' checks it.

```
dot remote verify [<path>] [--dirty] [-- <command> [<arg>...]] [flags]
```

### Examples

```
  dot remote verify
  dot remote verify --dirty -- make test
```

### Options

```
      --allow-large-input[=true|false]   allow this invocation to exceed --max-input-bytes
      --artifact stringArray             send one build artifact separately from the checkout (repeatable; verify requires --dirty)
      --correlate string                 keep local evidence of this command under your ID and print its handle (requires --json)
      --dirty[=true|false]               verify the working tree as it is, not HEAD (index and refs untouched)
      --expect-plan string               require a plan ID or saved plan JSON before launch (mismatch exits 78)
  -h, --help[=true|false]                help for verify
      --json[=true|false]                emit a JSON plan or completion receipt and preserve JSON deferrals
      --max-input-bytes int              limit estimated checkout and artifact bytes (0 means unlimited)
      --plan[=true|false]                print the launch plan without claiming a slot (requires --json)
      --timings[=true|false]             emit one JSON phase timing record to stderr
```

### Options inherited from parent commands

```
      --ascii[=true|false]     use ASCII markers regardless of locale
      --color string           color output: auto, always or never (default "auto")
      --config string          path to custom config YAML
      --dry-run[=true|false]   show what would be done without executing
      --home string            override home directory (for admin setup of other users)
      --host string            remote host to use (default: the matching project's host, then remote.default)
      --verbose[=true|false]   show library and debug logs on stderr
      --wait duration          retry a held lease for this long before deferring (default 0: defer at once)
      --yes[=true|false]       unattended mode (skip all prompts)
```

### SEE ALSO

* [dot remote](dot_remote.md)	 - Run builds and tests in a container on an ssh-reachable host


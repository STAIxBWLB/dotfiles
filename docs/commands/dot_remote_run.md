## dot remote run

Mirror a checkout and run a command on the host

### Synopsis

Mirror the checkout at PATH (default: the current directory) and run CMD in
a container with the mirror at /work/<PATH relative to remote.local_root>. One
CMD argument is a shell script; several are an argv. Caches named in the host's
'caches' block are mounted, so dependency downloads survive between runs.

Everything the command writes stays on the host: the mirror keeps build
outputs between runs and nothing comes back. PATH must be below
remote.local_root, and may not be that root or $HOME.

-p PORT publishes the container's PORT on the host's 127.0.0.1 only and
forwards local 127.0.0.1:PORT to it over the run's own ssh connection, for the
life of the run (repeatable). A port already taken here fails the run.

--cgroup gives the command a writable cgroup v2 subtree, its path in
DOT_REMOTE_CGROUP: the container starts as root with CAP_SYS_ADMIN and a private
cgroup namespace only to set the subtree up, then drops to the image's own user
with every capability removed before the command runs. The host must use
cgroup v2 and let the runtime grant CAP_SYS_ADMIN with AppArmor unconfined.

--plan --json prints the resolved launch environment without acquiring a slot.
For an execution, --json writes one completion receipt to stderr after cleanup.
--correlate ID also keeps local evidence of the command and prints its handle on
the next line; 'dot remote evidence' checks it.

```
dot remote run [<path>] -- <command> [<arg>...] [flags]
```

### Examples

```
  dot remote run -- make test
  dot remote run ~/workspace/work/app -- cargo test
```

### Options

```
      --allow-large-input[=true|false]   allow this invocation to exceed --max-input-bytes
      --artifact stringArray             send one build artifact separately from the checkout (repeatable; verify requires --dirty)
      --cgroup[=true|false]              delegate a writable cgroup v2 subtree to the command (path in DOT_REMOTE_CGROUP)
      --correlate string                 keep local evidence of this command under your ID and print its handle (requires --json)
      --expect-plan string               require a plan ID or saved plan JSON before launch (mismatch exits 78)
  -h, --help[=true|false]                help for run
      --json[=true|false]                emit a JSON plan or completion receipt and preserve JSON deferrals
      --max-input-bytes int              limit estimated checkout and artifact bytes (0 means unlimited)
      --plan[=true|false]                print the launch plan without claiming a slot (requires --json)
  -p, --port ints                        publish PORT on the host loopback and forward it to local 127.0.0.1:PORT (repeatable)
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


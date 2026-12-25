## dot remote evidence

Check that a launch passed with this plan and command

### Synopsis

Check the evidence that 'dot remote run' or 'dot remote verify' kept with
--json --correlate ID. HANDLE is the handle of the dot.remote.correlation/v1
line that launch printed. The check reads only this machine's state and never
contacts a host. Evidence belongs to the user who launched, so --home does not
select it, and --config is refused.

It exits 0 only when the launch passed and its operation, plan and command are
the ones given here. Another operation, plan or command exits 78 and names what
differs. An unknown handle, or a launch that did not pass or never reported,
exits 1. Give COMMAND as it ran: one argument is a shell script, several are an
argv, and a verify without a command ran the project's 'verify' value as one
argument.

The answer says nothing about the source. Compare the commit or tree yourself.

```
dot remote evidence <handle> --operation run|verify --expect-plan <id|file> -- <command> [<arg>...] [flags]
```

### Examples

```
  dot remote verify --json --expect-plan ./plan.json --correlate ci-42 -- make test
  dot remote evidence 0123456789abcdef0123456789abcdef --operation verify --expect-plan ./plan.json -- make test
```

### Options

```
      --expect-plan string   the plan ID or saved plan JSON of the launch
  -h, --help[=true|false]    help for evidence
      --operation string     the operation that was launched: run or verify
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


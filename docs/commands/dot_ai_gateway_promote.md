## dot ai gateway promote

Show what would have to change to match a decision

### Synopsis

Show the operations that would make the configured gateways and
clients match a decision, in the order they would be applied. The plan
is read-only: gateways are read with GET only and no config file is
written. --dry-run shows the plan; --confirm applies the operations of
a ready plan whose fingerprint matches, and journals the run. Exactly
one of --dry-run and --confirm is given. A plan adds at most one model
per node, so use dot ai gateway model add first if a node needs more
and rerun the dry run. An equal fingerprint means an equal plan on
equal state and grants nothing.

```
dot ai gateway promote [flags]
```

### Examples

```
dot ai gateway promote --decision coding-v1 --deployment deployment.json --dry-run
```

### Options

```
      --confirm string         apply the ready plan with this fingerprint
      --decision string        decision ID (required)
      --deployment string      deployment JSON file (required)
      --dry-run[=true|false]   plan without applying anything
  -h, --help[=true|false]      help for promote
      --json[=true|false]      emit a dot.ai.gateway.promote/v1 report
```

### Options inherited from parent commands

```
      --ascii[=true|false]     use ASCII markers regardless of locale
      --color string           color output: auto, always or never (default "auto")
      --config string          path to custom config YAML
      --gateway string         gateway name (service commands prefer local enrollment; other commands prefer the host choice)
      --home string            override home directory (for admin setup of other users)
      --verbose[=true|false]   show library and debug logs on stderr
      --yes[=true|false]       unattended mode (skip all prompts)
```

### SEE ALSO

* [dot ai gateway](dot_ai_gateway.md)	 - Manage an OmniRoute gateway


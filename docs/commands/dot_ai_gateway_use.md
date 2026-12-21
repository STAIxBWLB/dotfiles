## dot ai gateway use

Switch this host's agents to a configured gateway

```
dot ai gateway use <gateway> [flags]
```

### Examples

```
dot ai gateway use local --dry-run
```

### Options

```
      --force[=true|false]   switch without requiring a successful gateway health check
  -h, --help[=true|false]    help for use
      --json[=true|false]    emit a dot.ai.gateway.use/v1 report
```

### Options inherited from parent commands

```
      --ascii[=true|false]     use ASCII markers regardless of locale
      --color string           color output: auto, always or never (default "auto")
      --config string          path to custom config YAML
      --dry-run[=true|false]   show what would be done without executing
      --gateway string         gateway name (defaults to the host choice, then ai.gateways.default; lifecycle commands require local enrollment)
      --home string            override home directory (for admin setup of other users)
      --verbose[=true|false]   show library and debug logs on stderr
      --yes[=true|false]       unattended mode (skip all prompts)
```

### SEE ALSO

* [dot ai gateway](dot_ai_gateway.md)	 - Manage an OmniRoute gateway


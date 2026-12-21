## dot ai gateway endpoint

Show the machine gateway endpoint record

```
dot ai gateway endpoint [flags]
```

### Examples

```
dot ai gateway endpoint --json
```

### Options

```
  -h, --help[=true|false]    help for endpoint
      --json[=true|false]    emit the dot.ai.gateway.endpoint/v1 record
      --write[=true|false]   publish the current machine selection from config and host state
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


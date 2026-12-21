## dot ai gateway replace-model

Replace a model in combos and agent configs

```
dot ai gateway replace-model <old-model-id> <new-model-id> [flags]
```

### Examples

```
dot ai gateway replace-model g1/old g1/new --dry-run
```

### Options

```
      --dry-run[=true|false]   show the complete plan without writing or probing
  -h, --help[=true|false]      help for replace-model
      --name string            display name for the replacement model
```

### Options inherited from parent commands

```
      --ascii[=true|false]     use ASCII markers regardless of locale
      --color string           color output: auto, always or never (default "auto")
      --config string          path to custom config YAML
      --gateway string         gateway name (defaults to ai.gateways.default; start, stop, restart and logs use the gateway enrolled on this machine)
      --home string            override home directory (for admin setup of other users)
      --verbose[=true|false]   show library and debug logs on stderr
      --yes[=true|false]       unattended mode (skip all prompts)
```

### SEE ALSO

* [dot ai gateway](dot_ai_gateway.md)	 - Manage an OmniRoute gateway


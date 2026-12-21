## dot ai gateway replace-server

Change a node URL or drop its targets from combos

```
dot ai gateway replace-server <node> [flags]
```

### Examples

```
dot ai gateway replace-server gpu1 --url https://standby.example/v1 --dry-run
```

### Options

```
      --drop-from-combos[=true|false]   remove the node from combos instead of changing its URL
      --dry-run[=true|false]            show the complete plan without writing or probing
  -h, --help[=true|false]               help for replace-server
      --location string                 new label for the node's existing location entries
      --url string                      replacement node URL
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


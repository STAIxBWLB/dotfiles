## dot ai gateway combo

Change a gateway combo

```
dot ai gateway combo [flags]
```

### Examples

```
dot ai gateway combo set coding gpu1/qwen3 gpu2/qwen3
```

### Options

```
  -h, --help[=true|false]   help for combo
```

### Options inherited from parent commands

```
      --ascii[=true|false]     use ASCII markers regardless of locale
      --color string           color output: auto, always or never (default "auto")
      --config string          path to custom config YAML
      --dry-run[=true|false]   show what would be done without executing
      --gateway string         gateway name (defaults to ai.gateways.default; start, stop, restart and logs use the gateway enrolled on this machine)
      --home string            override home directory (for admin setup of other users)
      --verbose[=true|false]   show library and debug logs on stderr
      --yes[=true|false]       unattended mode (skip all prompts)
```

### SEE ALSO

* [dot ai gateway](dot_ai_gateway.md)	 - Manage an OmniRoute gateway
* [dot ai gateway combo set](dot_ai_gateway_combo_set.md)	 - Replace a combo's ordered targets


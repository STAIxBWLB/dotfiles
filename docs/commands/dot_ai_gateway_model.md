## dot ai gateway model

Change gateway models

```
dot ai gateway model [flags]
```

### Examples

```
dot ai gateway model add gpu1 qwen3-coder --context 131072
```

### Options

```
  -h, --help[=true|false]   help for model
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
* [dot ai gateway model add](dot_ai_gateway_model_add.md)	 - Add a manual model to a node


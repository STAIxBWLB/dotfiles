## dot ai gateway model add

Add a manual model to a node

```
dot ai gateway model add <node> <model-id> [flags]
```

### Examples

```
dot ai gateway model add gpu1 qwen3-coder --context 131072
```

### Options

```
      --context int            context window in tokens
      --dry-run[=true|false]   show the change without applying it
  -h, --help[=true|false]      help for add
      --json[=true|false]      emit the write result as JSON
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

* [dot ai gateway model](dot_ai_gateway_model.md)	 - Change gateway models


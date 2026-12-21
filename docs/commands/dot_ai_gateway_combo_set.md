## dot ai gateway combo set

Replace a combo's ordered targets

```
dot ai gateway combo set <combo> <target>... [flags]
```

### Examples

```
dot ai gateway combo set coding gpu2/qwen3 gpu1/qwen3 --dry-run
```

### Options

```
      --dry-run[=true|false]   show the change without applying it
  -h, --help[=true|false]      help for set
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

* [dot ai gateway combo](dot_ai_gateway_combo.md)	 - Change a gateway combo


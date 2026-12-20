## dot ai gateway node disable

Disable a node

```
dot ai gateway node disable <node> [flags]
```

### Examples

```
dot ai gateway node disable gpu1
```

### Options

```
      --dry-run[=true|false]   show the change without applying it
  -h, --help[=true|false]      help for disable
      --json[=true|false]      emit the write result as JSON
```

### Options inherited from parent commands

```
      --ascii[=true|false]     use ASCII markers regardless of locale
      --color string           color output: auto, always or never (default "auto")
      --config string          path to custom config YAML
      --gateway string         gateway name (defaults to ai.gateways.default or the enrolled service)
      --home string            override home directory (for admin setup of other users)
      --verbose[=true|false]   show library and debug logs on stderr
      --yes[=true|false]       unattended mode (skip all prompts)
```

### SEE ALSO

* [dot ai gateway node](dot_ai_gateway_node.md)	 - Change a gateway provider node


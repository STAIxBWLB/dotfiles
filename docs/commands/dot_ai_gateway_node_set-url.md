## dot ai gateway node set-url

Point a node at a new base URL

```
dot ai gateway node set-url <node> <url> [flags]
```

### Examples

```
dot ai gateway node set-url gpu1 http://10.0.0.5:8000/v1
```

### Options

```
      --dry-run[=true|false]   show the change without applying it
  -h, --help[=true|false]      help for set-url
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

* [dot ai gateway node](dot_ai_gateway_node.md)	 - Change a gateway provider node


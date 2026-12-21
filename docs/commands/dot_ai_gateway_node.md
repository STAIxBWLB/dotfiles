## dot ai gateway node

Change a gateway provider node

```
dot ai gateway node [flags]
```

### Examples

```
dot ai gateway node set-url gpu1 http://10.0.0.5:8000/v1 --dry-run
```

### Options

```
  -h, --help[=true|false]   help for node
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
* [dot ai gateway node set-url](dot_ai_gateway_node_set-url.md)	 - Point a node at a new base URL


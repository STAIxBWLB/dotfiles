## dot ai gateway move

Move a gateway URL and its client references

```
dot ai gateway move <gateway> [flags]
```

### Examples

```
dot ai gateway move lab --url https://gateway.example/v1 --dry-run
```

### Options

```
      --dry-run[=true|false]   show the complete plan without writing or probing
  -h, --help[=true|false]      help for move
      --url string             new gateway URL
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


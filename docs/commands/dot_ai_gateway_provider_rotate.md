## dot ai gateway provider rotate

Replace a provider key on the gateway and test it

```
dot ai gateway provider rotate <name> [flags]
```

### Examples

```
dot ai gateway provider rotate claude-credits
```

### Options

```
      --dry-run[=true|false]   show the change without reading the key or writing
  -h, --help[=true|false]      help for rotate
```

### Options inherited from parent commands

```
      --ascii[=true|false]     use ASCII markers regardless of locale
      --color string           color output: auto, always or never (default "auto")
      --config string          path to custom config YAML
      --gateway string         gateway name (service commands prefer local enrollment; other commands prefer the host choice)
      --home string            override home directory (for admin setup of other users)
      --verbose[=true|false]   show library and debug logs on stderr
      --yes[=true|false]       unattended mode (skip all prompts)
```

### SEE ALSO

* [dot ai gateway provider](dot_ai_gateway_provider.md)	 - Manage cloud API-key providers on a gateway


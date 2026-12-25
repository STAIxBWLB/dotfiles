## dot ai gateway provider remove

Delete a provider connection from the gateway

### Synopsis

Delete one Anthropic or OpenAI API-key connection. The key stays valid at
the provider. The gateway renumbers sibling priorities, prunes combo lists
when another ID remains, keeps pins and route IDs, deletes proxy assignments
and quota history and attempts to delete stored model data. Review the
effects with --dry-run. The snapshot contains metadata only.

For other IDs in affected steps, dot shows the connection name, provider,
on/off state and stored test status when available. It does not check
whether these connections can serve the step.

```
dot ai gateway provider remove <name> [flags]
```

### Examples

```
dot ai gateway provider remove claude-credits --dry-run
```

### Options

```
      --dry-run[=true|false]   show the change without reading the key or writing
  -h, --help[=true|false]      help for remove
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


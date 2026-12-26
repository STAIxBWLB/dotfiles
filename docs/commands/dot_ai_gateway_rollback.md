## dot ai gateway rollback

Undo the operations of one promotion

### Synopsis

Undo the operations of one promotion, in reverse order.
--dry-run prints the checks and writes nothing;
--confirm writes the undo steps. Exactly one is given.

```
dot ai gateway rollback <id> [flags]
```

### Examples

```
dot ai gateway rollback <id> --dry-run
```

### Options

```
      --confirm[=true|false]   write the undo steps
      --dry-run[=true|false]   print the checks without writing
  -h, --help[=true|false]      help for rollback
      --json[=true|false]      emit a dot.ai.gateway.promotion/v1 report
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

* [dot ai gateway](dot_ai_gateway.md)	 - Manage an OmniRoute gateway


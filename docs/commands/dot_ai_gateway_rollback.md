## dot ai gateway rollback

Undo the operations of one promotion

### Synopsis

Use --dry-run to check all objects without writing. Use --confirm
to repeat the checks and restore client backups and combo snapshots
in reverse order. Added models stay listed. Undo newer changes first.
An interrupted rollback can be checked and run again.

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


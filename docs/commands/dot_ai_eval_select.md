## dot ai eval select

Record an offline model selection for a whole scope

### Synopsis

Record one dot.ai.decision/v1 file without changing any service.
You decide whether each run tested the chosen profile and whether its
results justify the choice. Keep private details out of reasons because
decisions show prints them.

```
dot ai eval select <file> [flags]
```

### Examples

```
dot ai eval select decision.json --dry-run
```

### Options

```
      --dry-run[=true|false]      check the decision without writing it
  -h, --help[=true|false]         help for select
      --historical[=true|false]   record for lookup only, without filling references or making the decision current
      --json[=true|false]         emit a dot.ai.decision.select/v1 report
```

### Options inherited from parent commands

```
      --ascii[=true|false]     use ASCII markers regardless of locale
      --color string           color output: auto, always or never (default "auto")
      --config string          path to custom config YAML
      --home string            override home directory (for admin setup of other users)
      --verbose[=true|false]   show library and debug logs on stderr
      --yes[=true|false]       unattended mode (skip all prompts)
```

### SEE ALSO

* [dot ai eval](dot_ai_eval.md)	 - Manage local AI evaluation records


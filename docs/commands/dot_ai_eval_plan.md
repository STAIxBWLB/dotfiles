## dot ai eval plan

Resolve a trial into a reviewed plan, sending nothing

```
dot ai eval plan <trial-file> [flags]
```

### Examples

```
dot ai eval plan trial.json --output trial.plan.json
dot ai eval plan trial.json --output trial.plan.json --json
```

### Options

```
  -h, --help[=true|false]   help for plan
      --json[=true|false]   emit a dot.ai.eval.plan.summary/v1 JSON report
      --output string       write the plan to a new owner-only file (required)
```

### Options inherited from parent commands

```
      --ascii[=true|false]     use ASCII markers regardless of locale
      --color string           color output: auto, always or never (default "auto")
      --config string          path to custom config YAML
      --dry-run[=true|false]   show what would be done without executing
      --home string            override home directory (for admin setup of other users)
      --verbose[=true|false]   show library and debug logs on stderr
      --yes[=true|false]       unattended mode (skip all prompts)
```

### SEE ALSO

* [dot ai eval](dot_ai_eval.md)	 - Manage local AI evaluation records


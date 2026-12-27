## dot ai eval decisions import

Add the decisions of an export file

### Synopsis

Add the decisions of a dot.ai.decisions.export/v1 file, all of them or none.
Times and checksums stay as recorded, and a decision that is already here is
left alone. Import the evaluation runs and model profiles first: a decision
whose run or profile is missing here is still added, and the report names what
is missing.

```
dot ai eval decisions import <file> [flags]
```

### Examples

```
dot ai eval decisions import decisions.json --dry-run
```

### Options

```
      --dry-run[=true|false]   check the file without writing anything
  -h, --help[=true|false]      help for import
      --json[=true|false]      emit a dot.ai.decisions.import/v1 report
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

* [dot ai eval decisions](dot_ai_eval_decisions.md)	 - Inspect and move offline model selections


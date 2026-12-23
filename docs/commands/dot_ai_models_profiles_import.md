## dot ai models profiles import

Import a dot.ai.profiles/v1 JSON file

```
dot ai models profiles import <file> [flags]
```

### Examples

```
dot ai models profiles import profiles.json --dry-run
```

### Options

```
      --dry-run[=true|false]   report the outcome without writing the catalog
  -h, --help[=true|false]      help for import
      --json[=true|false]      emit a dot.ai.profiles.import/v1 JSON report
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

* [dot ai models profiles](dot_ai_models_profiles.md)	 - Import, set, list, show and export host-local model profiles


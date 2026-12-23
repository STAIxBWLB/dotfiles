## dot ai models profiles export

Export deterministic dot.ai.profiles/v1 JSON

```
dot ai models profiles export [<profile-id>...] [flags]
```

### Examples

```
dot ai models profiles export --output profiles.json
```

### Options

```
  -h, --help[=true|false]   help for export
      --output string       write a new owner-only file instead of stdout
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

* [dot ai models profiles](dot_ai_models_profiles.md)	 - Import, set, list, show and export host-local model profiles


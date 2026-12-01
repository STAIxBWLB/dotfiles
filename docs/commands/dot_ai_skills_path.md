## dot ai skills path

Show skills SSOT and target skill roots

```
dot ai skills path [flags]
```

### Examples

```
  dot ai skills path
```

### Options

```
  -h, --help[=true|false]   help for path
      --provider string     skills SSOT provider: askill, maru or path (defaults to maru without config)
      --ssot string         skills SSOT root path (askill: ~/.agenthub/skills; maru: ~/.maru/skills)
      --tool string         comma-separated managed targets (claude,codex); auto-detected when omitted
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

* [dot ai skills](dot_ai_skills.md)	 - Diagnose AI Markdown skills (read-only)


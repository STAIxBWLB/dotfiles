## dot ai models profiles

Import, set, list, show and export host-local model profiles

### Synopsis

Model profiles record what was known about a model on a variant:
routes, roles, declared capabilities, judgments, observations and limitations.
They say nothing about current health. All profile commands are
offline and read no agent configuration.

### Options

```
  -h, --help[=true|false]   help for profiles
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

* [dot ai models](dot_ai_models.md)	 - Compare configured models with the last observed backends
* [dot ai models profiles convert](dot_ai_models_profiles_convert.md)	 - Convert a judgments CSV into a dot.ai.profiles/v1 file
* [dot ai models profiles export](dot_ai_models_profiles_export.md)	 - Export deterministic dot.ai.profiles/v1 JSON
* [dot ai models profiles import](dot_ai_models_profiles_import.md)	 - Import a dot.ai.profiles/v1 JSON file
* [dot ai models profiles list](dot_ai_models_profiles_list.md)	 - List catalog profiles in ID order
* [dot ai models profiles set](dot_ai_models_profiles_set.md)	 - Store a changed copy that supersedes a current profile
* [dot ai models profiles show](dot_ai_models_profiles_show.md)	 - Show one catalog profile


## dot ai models profiles set

Store a changed copy that supersedes a current profile

### Synopsis

Copy a current profile under a new ID. Replace all routes, update roles
by task or append a judgment dated today in UTC. The original remains
available. For model IDs containing commas use export and import.

```
dot ai models profiles set <profile-id> --new-id <new-id> [flags]
```

### Examples

```
dot ai models profiles set lab-a --new-id lab-a-v2 --role task=coding,role=primary
```

### Options

```
      --clear-roles[=true|false]    remove all roles
      --clear-routes[=true|false]   remove all routes
      --dry-run[=true|false]        report the outcome without writing the catalog
  -h, --help[=true|false]           help for set
      --json[=true|false]           emit a dot.ai.profiles.set/v1 JSON report
      --judgment string             append task=TASK,fit=FIT with --reason
      --new-id string               required ID of 1-64 characters from a-z, 0-9, dot, underscore and hyphen, starting with a letter or digit
      --reason string               reason for the new judgment
      --role stringArray            set task=TASK,role=primary or task=TASK,role=fallback,order=N (repeatable)
      --route stringArray           replace routes with gateway=NAME,model=ID[,fallback=none|local|any][,restricted=true|false] (repeatable)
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


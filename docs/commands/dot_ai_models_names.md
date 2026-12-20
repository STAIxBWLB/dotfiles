## dot ai models names

Compare or apply configured display names

```
dot ai models names [flags]
```

### Examples

```
dot ai models names --check
  dot ai models names --apply --dry-run
```

### Options

```
      --apply[=true|false]   update managed names in existing agent config entries
      --check[=true|false]   exit 1 when a managed name is missing or differs
  -h, --help[=true|false]    help for names
      --json[=true|false]    emit a dot.ai.models.names/v1 report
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


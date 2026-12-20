## dot ai models labels unset

Remove selected fields or the entire entry

```
dot ai models labels unset <key> [flags]
```

### Examples

```
dot ai models labels unset vendor/model --location
```

### Options

```
  -h, --help[=true|false]            help for unset
      --location[=true|false]        remove the location label
      --name[=true|false]            remove the model display name
      --provider-name[=true|false]   remove the provider display name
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

* [dot ai models labels](dot_ai_models_labels.md)	 - Read or edit offline model labels


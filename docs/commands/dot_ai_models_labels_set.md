## dot ai models labels set

Set selected fields on a map entry

```
dot ai models labels set <key> [flags]
```

### Examples

```
dot ai models labels set vendor/model --location "Shared lab"
```

### Options

```
  -h, --help[=true|false]      help for set
      --location string        set the location label
      --name string            set the model display name
      --provider-name string   set the provider display name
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


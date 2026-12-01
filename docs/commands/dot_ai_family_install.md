## dot ai family install

Install and activate family tools

```
dot ai family install <id>... | --all [flags]
```

### Examples

```
  dot ai family install amem
  dot ai family install --all
```

### Options

```
      --adopt[=true|false]   replace existing ~/.local/bin entries for the selected tools
      --all[=true|false]     install every tool in the asuite catalog
  -h, --help[=true|false]    help for install
      --version string       exact X.Y.Z version to install, with one id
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

* [dot ai family](dot_ai_family.md)	 - Manage agent family tools through asuite


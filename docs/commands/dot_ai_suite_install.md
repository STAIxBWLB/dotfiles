## dot ai suite install

Install or update asuite from a verified release

### Synopsis

Install or update the verified asuite binary and link asuite and ast in
~/.local/bin.

```
dot ai suite install [flags]
```

### Examples

```
  dot ai suite install
```

### Options

```
      --allow-downgrade[=true|false]   replace a newer installed asuite with --version
  -h, --help[=true|false]              help for install
      --version string                 release version to install (defaults to the configured minimum)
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

* [dot ai suite](dot_ai_suite.md)	 - Manage the asuite binary


## dot ai gateway install

Install or upgrade the selected OmniRoute release

```
dot ai gateway install [flags]
```

### Examples

```
dot ai gateway install --version 3.8.53
```

### Options

```
      --allow-downgrade[=true|false]   allow installation of an older release
  -h, --help[=true|false]              help for install
      --version string                 install this stable X.Y.Z release
```

### Options inherited from parent commands

```
      --ascii[=true|false]     use ASCII markers regardless of locale
      --color string           color output: auto, always or never (default "auto")
      --config string          path to custom config YAML
      --dry-run[=true|false]   show what would be done without executing
      --gateway string         gateway name (defaults to ai.gateways.default; start, stop, restart and logs use the gateway enrolled on this machine)
      --home string            override home directory (for admin setup of other users)
      --verbose[=true|false]   show library and debug logs on stderr
      --yes[=true|false]       unattended mode (skip all prompts)
```

### SEE ALSO

* [dot ai gateway](dot_ai_gateway.md)	 - Manage an OmniRoute gateway


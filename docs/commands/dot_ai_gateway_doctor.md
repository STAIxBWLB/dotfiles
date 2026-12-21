## dot ai gateway doctor

Check gateway routes, bridges and agent configs

### Synopsis

Check gateway routes, bridges and agent configs.

Doctor reads the last stored connection test results and sends no write
to the gateway. With --test it first runs a connection test on every
active connection, and OmniRoute writes each test result on the gateway.

```
dot ai gateway doctor [flags]
```

### Examples

```
dot ai gateway doctor
  dot ai gateway doctor --test
```

### Options

```
  -h, --help[=true|false]   help for doctor
      --json[=true|false]   emit the findings as JSON
      --test[=true|false]   first run a connection test on every active connection; OmniRoute writes each test result on the gateway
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


## dot ai gateway doctor

Check gateway routes, bridges and agent configs

### Synopsis

Check gateway connections, bridges and agent configs.

Doctor shows each connection's current stored status with its last-tested
time and fails on a failing or inactive connection. It sends no write to
the gateway. A plain priority combo, taken as one OmniRoute accepts, is
judged by its first step for a fresh text chat request: doctor fails when
that step has a failing, inactive or missing connection. A combo of another
shape, with a setting that could choose another first target, or whose first
step the gateway does not list or has hidden models under its provider, is
reported as undetermined and does not fail doctor. With
--test it first runs a connection test on every active connection, and
OmniRoute writes each test result on the gateway; only --test reports a
test as passed or failed.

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
      --test[=true|false]   first run a connection test on every active connection; OmniRoute writes each test result on the gateway, and a test can change routing (a failure can start a cooldown, a pass can clear one)
```

### Options inherited from parent commands

```
      --ascii[=true|false]     use ASCII markers regardless of locale
      --color string           color output: auto, always or never (default "auto")
      --config string          path to custom config YAML
      --dry-run[=true|false]   show what would be done without executing
      --gateway string         gateway name (service commands prefer local enrollment; other commands prefer the host choice)
      --home string            override home directory (for admin setup of other users)
      --verbose[=true|false]   show library and debug logs on stderr
      --yes[=true|false]       unattended mode (skip all prompts)
```

### SEE ALSO

* [dot ai gateway](dot_ai_gateway.md)	 - Manage an OmniRoute gateway


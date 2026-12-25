## dot ai gateway doctor

Check gateway routes, bridges and agent configs

### Synopsis

Check gateway connections, bridges and agent configs.

Doctor shows each connection's stored status and last test time. A failing
or inactive connection fails doctor even if a combo can use another one.

For a fresh text chat request, doctor checks the first target of a priority
combo. On the pinned release with hiddenMembers, doctor follows composite
tiers only if the fallback chain covers every tier and step exactly once.
It then skips steps marked hidden for chat.

In flatten mode doctor can follow one level of nested priority combos
on that release. Both combos must list hiddenMembers and have no tiers.
Each child contributes its own visible model steps. A hidden reference,
execute mode or deeper nesting leaves the verdict undetermined.

On that release with hiddenMembers, a connectionId pin or a nonempty
allowedConnectionIds list limits the first visible step to those connections.
The combo passes this check if at least one allowed connection exists under
the target provider and is neither failing nor inactive. Connections outside
the restriction cannot satisfy it. With both restrictions set, or with a
restriction on another release or without hiddenMembers, the verdict is
undetermined.

An unrestricted first step fails if its provider has no connections or any
connection is failing or inactive. Unsupported shapes are undetermined and
do not fail doctor.

By default doctor sends no writes. With --test it first tests every active
connection and OmniRoute stores each result. Only --test reports a test
as passed or failed.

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


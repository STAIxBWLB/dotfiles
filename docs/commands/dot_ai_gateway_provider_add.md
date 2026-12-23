## dot ai gateway provider add

Register a configured provider and test its key

### Synopsis

Register a configured provider on the gateway and test its key.

The gateway runs the test. For Anthropic it sends a one-token message billed
to the key. For OpenAI it lists models, so it cannot see an empty balance.
OmniRoute also tests a new connection by itself, so an Anthropic key may be
billed for two such messages.

add refuses a key that another connection of the provider seems to hold,
because OmniRoute would reset the settings of that connection.

```
dot ai gateway provider add <name> [flags]
```

### Examples

```
dot ai gateway provider add claude-credits --gateway personal
```

### Options

```
      --dry-run[=true|false]   show the change without reading the key or writing
  -h, --help[=true|false]      help for add
```

### Options inherited from parent commands

```
      --ascii[=true|false]     use ASCII markers regardless of locale
      --color string           color output: auto, always or never (default "auto")
      --config string          path to custom config YAML
      --gateway string         gateway name (service commands prefer local enrollment; other commands prefer the host choice)
      --home string            override home directory (for admin setup of other users)
      --verbose[=true|false]   show library and debug logs on stderr
      --yes[=true|false]       unattended mode (skip all prompts)
```

### SEE ALSO

* [dot ai gateway provider](dot_ai_gateway_provider.md)	 - Manage cloud API-key providers on a gateway


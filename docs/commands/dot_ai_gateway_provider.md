## dot ai gateway provider

Manage cloud API-key providers on a gateway

### Synopsis

Manage cloud API-key providers on a gateway.

Entries live under ai.gateways.<name>.providers and name a key source, never
a key. dot sends the key only in the body of the management request. These
commands need a token with the admin scope.

```
dot ai gateway provider [flags]
```

### Examples

```
dot ai gateway provider add claude-credits --dry-run
```

### Options

```
  -h, --help[=true|false]   help for provider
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
* [dot ai gateway provider add](dot_ai_gateway_provider_add.md)	 - Register a configured provider and test its key
* [dot ai gateway provider remove](dot_ai_gateway_provider_remove.md)	 - Delete a provider connection from the gateway
* [dot ai gateway provider rotate](dot_ai_gateway_provider_rotate.md)	 - Replace a provider key on the gateway and test it


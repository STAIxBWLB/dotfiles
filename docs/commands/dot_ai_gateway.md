## dot ai gateway

Manage an OmniRoute gateway

```
dot ai gateway [flags]
```

### Examples

```
dot ai gateway status
```

### Options

```
      --gateway string      gateway name (service commands prefer local enrollment; other commands prefer the host choice)
  -h, --help[=true|false]   help for gateway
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

* [dot ai](dot_ai.md)	 - AI CLI/config helpers and settings backup/restore
* [dot ai gateway combo](dot_ai_gateway_combo.md)	 - Change a gateway combo
* [dot ai gateway doctor](dot_ai_gateway_doctor.md)	 - Check gateway routes, bridges and agent configs
* [dot ai gateway endpoint](dot_ai_gateway_endpoint.md)	 - Show the machine gateway endpoint record
* [dot ai gateway install](dot_ai_gateway_install.md)	 - Install or upgrade the selected OmniRoute release
* [dot ai gateway logs](dot_ai_gateway_logs.md)	 - Show gateway lifecycle events and raw log locations
* [dot ai gateway model](dot_ai_gateway_model.md)	 - Change gateway models
* [dot ai gateway move](dot_ai_gateway_move.md)	 - Move a gateway URL and its client references
* [dot ai gateway node](dot_ai_gateway_node.md)	 - Change a gateway provider node
* [dot ai gateway promote](dot_ai_gateway_promote.md)	 - Preview or apply a confirmed gateway and client plan
* [dot ai gateway promotions](dot_ai_gateway_promotions.md)	 - List confirmed promotions from the journal
* [dot ai gateway provider](dot_ai_gateway_provider.md)	 - Manage cloud API-key providers on a gateway
* [dot ai gateway replace-model](dot_ai_gateway_replace-model.md)	 - Replace a model in combos and agent configs
* [dot ai gateway replace-server](dot_ai_gateway_replace-server.md)	 - Change a node URL or drop its targets from combos
* [dot ai gateway restart](dot_ai_gateway_restart.md)	 - Restart the enrolled gateway service
* [dot ai gateway rollback](dot_ai_gateway_rollback.md)	 - Undo the operations of one promotion
* [dot ai gateway routes](dot_ai_gateway_routes.md)	 - List gateway nodes, combos and listed models
* [dot ai gateway setup](dot_ai_gateway_setup.md)	 - Enroll this host and start OmniRoute
* [dot ai gateway start](dot_ai_gateway_start.md)	 - Start the enrolled gateway service
* [dot ai gateway status](dot_ai_gateway_status.md)	 - Show the version pin, service bind and health
* [dot ai gateway stop](dot_ai_gateway_stop.md)	 - Stop the enrolled gateway service
* [dot ai gateway use](dot_ai_gateway_use.md)	 - Switch this host's agents to a configured gateway


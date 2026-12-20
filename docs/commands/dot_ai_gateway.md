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
      --gateway string      gateway name (defaults to ai.gateways.default or the enrolled service)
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
* [dot ai gateway install](dot_ai_gateway_install.md)	 - Install or upgrade the selected OmniRoute release
* [dot ai gateway logs](dot_ai_gateway_logs.md)	 - Show gateway lifecycle events and raw log locations
* [dot ai gateway restart](dot_ai_gateway_restart.md)	 - Restart the enrolled gateway service
* [dot ai gateway setup](dot_ai_gateway_setup.md)	 - Enroll this host and start OmniRoute
* [dot ai gateway start](dot_ai_gateway_start.md)	 - Start the enrolled gateway service
* [dot ai gateway status](dot_ai_gateway_status.md)	 - Show the version pin, service bind and health
* [dot ai gateway stop](dot_ai_gateway_stop.md)	 - Stop the enrolled gateway service


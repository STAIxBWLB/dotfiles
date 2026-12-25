## dot ai eval adopt

Compare a decision with the configured gateways and clients

### Synopsis

Read gateway management data with GET and inspect local agent settings.
Without --send only configuration is compared and no model request is sent.
A match records a dated receipt. An observation records any result without
adopting it.

With --send, dot also asks each bound combo and each expected route once when
everything else matches, and checks which model answered. Requests can cost
money, and one is sent to each fallback too. The deployment file needs
requests and served entries.

```
dot ai eval adopt <decision-id> [flags]
```

### Examples

```
dot ai eval adopt coding-v1 --deployment deployment.json --dry-run
  dot ai eval adopt coding-v1 --deployment deployment.json --send
```

### Options

```
      --deployment string      deployment JSON file (required)
      --dry-run[=true|false]   compare without writing a receipt
  -h, --help[=true|false]      help for adopt
      --json[=true|false]      emit a dot.ai.adoption/v1 report
      --observe[=true|false]   record an observation even for a historical decision or a mismatch
      --send[=true|false]      send one model request per bound combo and expected route. Requests can cost money
```

### Options inherited from parent commands

```
      --ascii[=true|false]     use ASCII markers regardless of locale
      --color string           color output: auto, always or never (default "auto")
      --config string          path to custom config YAML
      --home string            override home directory (for admin setup of other users)
      --verbose[=true|false]   show library and debug logs on stderr
      --yes[=true|false]       unattended mode (skip all prompts)
```

### SEE ALSO

* [dot ai eval](dot_ai_eval.md)	 - Manage local AI evaluation records


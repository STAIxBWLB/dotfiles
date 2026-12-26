## dot ai gateway promote

Preview or apply a confirmed gateway and client plan

### Synopsis

Use --dry-run to preview the ordered changes without writing.
Use --confirm FINGERPRINT to recheck and apply a ready plan under
the gateway change lock. Each change is recorded for rollback.
A plan adds at most one model per node. If a node needs more,
use dot ai gateway model add first and repeat the dry run.
A matching configuration does not verify a running model.

With --confirm --send, dot checks the deployment's requests and served
entries before applying changes. Once the configuration matches, it sends
one request per distinct bound combo and expected route on each gateway.
Requests can cost money. Each fallback gets a request too.

```
dot ai gateway promote [flags]
```

### Examples

```
dot ai gateway promote --decision coding-v1 --deployment deployment.json --dry-run
```

### Options

```
      --confirm string         apply the ready plan with this fingerprint
      --decision string        decision ID (required)
      --deployment string      deployment JSON file (required)
      --dry-run[=true|false]   plan without applying anything
  -h, --help[=true|false]      help for promote
      --json[=true|false]      emit dot.ai.gateway.promote/v1 for preview or dot.ai.gateway.promotion/v1 for apply
      --send[=true|false]      verify served models after --confirm (requests can cost money)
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

* [dot ai gateway](dot_ai_gateway.md)	 - Manage an OmniRoute gateway


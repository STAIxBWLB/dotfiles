## dot ai models recommend

Recommend a model from stored profiles for a task

### Synopsis

Filter current profiles by task, capabilities and configured routes.
Rank by task role, fit, judgment specificity, date and profile ID.
Without --refresh this reads local records only and does not check health.
With --refresh it then asks the gateways of the listed candidates for their
health and listed models. That adds notes and never changes the recommendation
or order.
A listed model may still not answer. Use dot ai models --probe to test that.
With --scope the current decision of that scope takes the place of stored
roles for the whole answer; without --scope the decision store is not read.
Exit 1 if no profile qualifies, with --scope if none of the profiles selected
by the decision does, or if the request is refused. Only a refusal prints no
report.

```
dot ai models recommend --task <task> [flags]
```

### Examples

```
dot ai models recommend --task coding --locality local --tools
```

### Options

```
      --allow-restricted[=true|false]   include restricted routes
      --as-of string                    reference date YYYY-MM-DD (default today in UTC)
      --concurrency int                 minimum measured concurrency for timing observations
      --gateway string                  require a route on this configured gateway
  -h, --help[=true|false]               help for recommend
      --input-modality stringArray      require an input modality (text, image, audio or video, repeatable)
      --json[=true|false]               emit a dot.ai.models.recommend/v1 JSON report
      --limit int                       maximum candidates to list (1-20) (default 5)
      --locality string                 require local or cloud (local also requires local or no route fallback)
      --max-age int                     maximum age in days for measurements used by filters (default 90)
      --max-first-output float          maximum measured seconds to first output
      --min-context int                 minimum declared context in tokens
      --min-output-rate float           minimum measured output tokens per second
      --no-fallback[=true|false]        require routes without fallback and omit fallback order
      --output-modality stringArray     require an output modality (text, image, audio or video, repeatable)
      --refresh[=true|false]            ask the gateways of the listed candidates for health and listed models
      --scope string                    use the current decision of this scope instead of stored roles
      --streaming[=true|false]          require declared streaming support
      --task string                     required task (coding, bug-fix, review, long-context or general)
      --tools[=true|false]              require declared tool support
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

* [dot ai models](dot_ai_models.md)	 - Compare configured models with the last observed backends


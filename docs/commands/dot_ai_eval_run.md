## dot ai eval run

Preview a plan, run controls, send requests or close a run

### Synopsis

Without an action flag, run checks the plan and shows what it would do.

  --send      runs repository controls, sends requests and stores the run
  --controls  runs repository commands in disposable local containers
  --close     closes an interrupted run and forcibly removes any
              repository containers for this plan

```
dot ai eval run <plan-file> [flags]
```

### Examples

```
dot ai eval run trial.plan.json
dot ai eval run trial.plan.json --controls
dot ai eval run trial.plan.json --send
dot ai eval run trial.plan.json --close
```

### Options

```
      --close[=true|false]          close an interrupted run from its journal without sending; for repository cases, remove its containers
      --controls[=true|false]       run the controls of the repository cases in disposable local docker containers, sending and storing nothing
  -h, --help[=true|false]           help for run
      --json[=true|false]           emit a JSON report
      --keep-private[=true|false]   store prompts, replies and patches privately, excluding load and warm-up replies
      --send[=true|false]           run repository controls before sending the plan's requests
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

* [dot ai eval](dot_ai_eval.md)	 - Manage local AI evaluation records


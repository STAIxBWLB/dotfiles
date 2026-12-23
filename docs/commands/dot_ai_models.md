## dot ai models

Compare configured models with the last observed backends

### Synopsis

Show configured model IDs, labels and the most recent observations for
Qwen, pi, jcode and OpenCode. By default this command reads local files only.

To label a location, add a provider ID, resolved model ID or configured
server (for example https://llm.example) under locations in
~/.config/dotfiles/ai-locations.yaml. The first matching key in that order wins.

--probe sends one chat completion with max_tokens set to 1 for each distinct
endpoint, model, key and header set. This can incur charges. The request
carries the provider headers OpenCode's config sets (options.headers), and a
pi key written as !command is read by running that command, only with --probe
and never with --dry-run. Header values, the command and its output are never
printed or saved. Successful observations and
the last 50 changes are kept locally. --dry-run skips probes and writes.

```
dot ai models [flags]
```

### Examples

```
  dot ai models
  dot ai models --probe --timeout 20s
  dot ai models --history --json
```

### Options

```
  -h, --help[=true|false]      help for models
      --history[=true|false]   include the last 50 recorded changes
      --json[=true|false]      emit a dot.ai.models/v1 JSON report
      --probe[=true|false]     send a potentially billable request to each configured route
      --timeout duration       time limit per probe (default 20s)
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
* [dot ai models labels](dot_ai_models_labels.md)	 - Read or edit offline model labels
* [dot ai models names](dot_ai_models_names.md)	 - Compare or apply configured display names
* [dot ai models profiles](dot_ai_models_profiles.md)	 - Import, set, list, show and export host-local model profiles
* [dot ai models providers](dot_ai_models_providers.md)	 - Inspect and rename configured OpenCode providers
* [dot ai models recommend](dot_ai_models_recommend.md)	 - Recommend a model from stored profiles for a task


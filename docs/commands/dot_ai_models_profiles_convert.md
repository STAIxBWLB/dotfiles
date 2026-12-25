## dot ai models profiles convert

Convert a judgments CSV into a dot.ai.profiles/v1 file

### Synopsis

Turn a CSV table of judgments into a dot.ai.profiles/v1 file that
profiles import takes. The catalog is read but never written, so this is
the dry run of the migration: read the report, then run import --dry-run
and import. With --output, the document is written only to a new file,
and only when no row is unresolved. --dry-run leaves that file unwritten.

```
dot ai models profiles convert <file> --id-suffix <suffix> [flags]
```

### Examples

```
dot ai models profiles convert judgments.csv --id-suffix -converted --output converted.json
```

### Options

```
      --dry-run[=true|false]   report the outcome without writing the --output file
  -h, --help[=true|false]      help for convert
      --id-suffix string       suffix appended to the current profile ID for each converted profile
      --json[=true|false]      emit a dot.ai.profiles.convert/v1 JSON report
      --output string          also write the converted profiles to a new owner-only file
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

* [dot ai models profiles](dot_ai_models_profiles.md)	 - Import, set, list, show and export host-local model profiles


# Evaluation history examples

`dot ai eval import` reads `dot.ai.eval/v1` JSON documents and CSV files.
These examples contain synthetic records. A JSON document identifies its
schema and holds a `runs` array.

CSV is an import format. The first row is a header with at least `schema`,
`run_id`, `case_id`, `kind` and `status`. Put `dot.ai.eval/v1` in each
`schema` cell. Use one row per case and one unique case ID within a run.
Rows with the same run ID form a single run and must agree on `rerun_of`,
`cache_state`, `started_at` and any `config.<field>` columns. Separate
device labels in `config.devices` with semicolons. Name optional observation
columns as in JSON and leave absent values empty. Use JSON for aggregate
totals or private fields. CSV carries neither checksums nor provenance.

```bash
dot ai eval import docs/examples/ai-eval/history.json docs/examples/ai-eval/history.csv --dry-run
dot ai eval import docs/examples/ai-eval/history.json docs/examples/ai-eval/history.csv
dot ai eval show lab-warm
dot ai eval export --output history-export.json
```

Export leaves private case content out by default. Use `--include-private`
when you need to move that content through an owner-only output file.
Select the separate quarantine set with `--quarantined` on show or export.

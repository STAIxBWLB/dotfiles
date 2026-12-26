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

## Trial examples

`trial-cold.json` is a synthetic `dot.ai.eval.trial/v1` file for a cold
service trial against an endpoint that already serves models. A trial names
one endpoint (a configured gateway name or a URL ending in `/v1`), the model
to request, the served model names accepted as answers, output and timeout
limits, and one or more service cases: `text`, `stream`, `structured`,
`tool`, or `retrieval`. A key is named by `key_env` only; its value is read
at send time and never written into the trial, plan, or stored run.

`trial-warm.json` is the same trial with `cache_state: warm`. Before each
case's measured request the case sends one warm-up request with the same
text; the warm-up is counted in the plan's request and token budget but its
reply is not stored. `trial-load.json` uses a `load` case instead: `requests`
streamed requests bounded by `concurrency`, stored as one row that passes
only when every request completes. The plan counts the load case's requests
(and a warm-up per case for a warm trial).

`trial-repository.json` has a repository case. Replace its repository,
commits and image before you plan it, and see
[Repository cases](../../guides/agents.md#repository-cases).

Plan a trial first; planning sends nothing.

```bash
dot ai eval plan docs/examples/ai-eval/trial-cold.json --output cold-smoke.plan.json
dot ai eval run cold-smoke.plan.json
dot ai eval run cold-smoke.plan.json --send
dot ai eval status
```

`run` without `--send` previews what the plan would send and exits 0.
`run --send` makes the requests, stores the run, and removes the journal.
After Ctrl-C the run is normally stored too, and its unfinished cases count
as missing; read it with `dot ai eval show <run-id>`. Only a run that `status`
still lists has a journal left; finish that one with
`dot ai eval run <plan> --close`, which sends nothing.

For a repository trial, review the files shown by `plan` and run
`dot ai eval run trial.plan.json --controls` to check the fixture offline.
With `--send`, the controls run again before the model receives the context.
A passing result means the command succeeded in its container.

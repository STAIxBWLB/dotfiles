# Model profile examples

These examples contain synthetic records. `profiles.json` is a
`dot.ai.profiles/v1` document that `dot ai models profiles import` stores.
`judgments.csv` is a table of judgments that
`dot ai models profiles convert` turns into the same format.

```bash
dot ai models profiles import docs/examples/model-profiles/profiles.json --dry-run
dot ai models profiles import docs/examples/model-profiles/profiles.json
dot ai models profiles convert docs/examples/model-profiles/judgments.csv --id-suffix -converted --output converted.json
dot ai models profiles import converted.json --dry-run
dot ai models profiles import converted.json
dot ai models profiles export --output profiles-archive.json
```

Convert reads the catalog but never writes it. Import the example profiles
first, then convert: a name with no profile is unresolved, never guessed.

## dot.ai.profiles/v1

| Field | Value |
| --- | --- |
| `schema` | `dot.ai.profiles/v1`. |
| `profiles` | Array of profiles. |
| `id` | Required. Matches `^[a-z0-9][a-z0-9._-]{0,63}$`. |
| `model` | Required. Canonical model ID, as text. |
| `aliases` | Names under which agents or gateways request this variant. |
| `supersedes` | ID of the profile this one replaces. |
| `variant` | `revision`, `runtime_digest`, `quantization`, `cache_dtype`, `tensor_parallel`, `devices`, `placement`, `context_tokens`, `draft_model`, `reasoning`. |
| `declared` | Claims by the vendor or operator, not measured: `locality`, `input_modalities`, `output_modalities`, `tools`, `streaming`, `reasoning_controls`, `max_output_tokens`. |
| `routes` | List of `{gateway, model, fallback, restricted}`. |
| `roles` | List of `{task, role, order}`. |
| `judgments` | List of `{task, fit, reason, date, evidence}`. `task`, `fit`, `reason` and `date` are required. |
| `observations` | List of `{metric, value, cases, passed, concurrency, scope, state, observed_at, evidence}`. |
| `limitations` | List of `{text, date, evidence}`. `text` is required. |
| `provenance` | `{source_name, source_sha256, imported_at}`. Written by the first import. |

A `task` is `coding`, `bug-fix`, `review`, `long-context` or `general`. A
`fit` is `preferred`, `suitable`, `limited` or `unsuitable`. Dates are
`YYYY-MM-DD`. Evidence is either `{run, checksum}` or `{reference}`.

## Judgments CSV

UTF-8, at most 1 MiB, one judgment per row, with a header. An unknown or
repeated column refuses the file. An empty cell is an absent value.

| Column | Value |
| --- | --- |
| `name` | Required. The name the table used for the model: a profile ID, an alias, or a model ID. |
| `task`, `fit`, `reason`, `date` | Required. As in `judgments`. |
| `reference` | A text reference as evidence. |
| `run`, `checksum` | An evaluation run as evidence. Without `checksum`, convert fills in that of the accepted run. `checksum` without `run` refuses the file. |

A row can hold both a `reference` and a `run`. The judgment then has both as
evidence.

A name resolves by ID first, then by alias of a current profile, then by
model when exactly one current profile has it. A superseded ID counts
only when the current profile at the end of its chain has the same model
and variant. Rows that do not resolve, or whose task, fit, date, value or
run does not check, are reported as unresolved with a code and the file
is not written. Every row needs as many cells as the header. Add
`--dry-run` to check the table without writing the `--output` file.

A stored profile is never edited. Convert makes one new profile per
profile with a converted row: a copy with ID `<current ID><SUFFIX>`,
`supersedes` set to the current ID, and the new judgments appended in row
order. Import the result; a second convert then reports only
`already-recorded`.

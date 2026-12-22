# Combo fixtures generator (hand-run only)

`generate.mjs` produces `internal/aigateway/testdata/combo-fixtures.json`
from the hand-written `internal/aigateway/testdata/combo-scenarios.json` by
calling the pinned OmniRoute 3.8.55 release's own `handleComboChat`
(`open-sse/services/combo.ts`) with a recording dispatch that returns a
canned success. No provider is called, no resolution rule is reimplemented,
and the generator installs or downloads nothing.

Run it by hand, never from make, CI or the dot binary:

    node tools/combofixtures/generate.mjs <omniroute-package-root>

The package root is the installed `omniroute` directory whose
`package.json` version is 3.8.55; a wrong version is refused. The
scenario file and output file default to the two paths above and may be
overridden as the second and third arguments.

Each scenario runs in a fresh temporary data directory and home that are
removed afterwards, with an environment holding only what Node needs, and
with network access blocked (an attempt fails the run). The output records,
per scenario, the release version, the sha256 of the scenario file, and
either the first dispatched target (model, step id, provider, connection
id and allowed connection ids) or the rejection (HTTP status and error
code). Output is deterministic: two runs over the same scenario file
produce identical bytes.

To regenerate: edit the scenario file only, then run the generator.
Never hand-edit the fixture file or its checksum; the Go test
(`internal/aigateway/combofixtures_test.go`) fails on a version mismatch,
a checksum mismatch, or a missing result.

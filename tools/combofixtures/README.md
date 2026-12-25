# Combo fixtures generator (hand-run only)

`generate.mjs` produces `internal/aigateway/testdata/combo-fixtures.json`
from the hand-written `internal/aigateway/testdata/combo-scenarios.json` by
calling the pinned OmniRoute 3.8.55 release's own `handleComboChat`
(`open-sse/services/combo.ts`) with a recording dispatch that returns a
canned success. No provider is called. The generator installs or downloads
nothing.

The probe loads scenario nodes as OpenAI-compatible nodes and seeds one
active connection per catalog owner in a fresh database. It uses the
release's `parseModel` and database writers to store the discovered models
from `listedModels` and `catalogOwners`. Each availability check calls
`getComboPreflightModelInfo` and maps `model_not_found` to
`model_not_in_catalog` as the release's chat handler does. The release
decides when the synced catalog is authoritative. The two unlisted
scenarios exercise the same target with and without a fresh catalog
for its provider.

A scenario with a `connections` array also exercises credential selection.
The probe creates synthetic API-key connections, assigns fixed IDs before
writing the catalog and records only ID, provider, active flag and stored
status. The catalog seed remains a healthy sibling. The release applies
its combo restrictions and selects a credential for the first dispatch.
`credential.connectionId` is null when it selects none. The release skips a
pinned banned connection before dispatch (503, `ALL_TARGETS_SKIPPED`).
That fixture has a rejection and inventory but no `credential` because
selection never ran. Without the array
the fixture records dispatch or rejection only.

Run it by hand, never from make, CI or the dot binary:

    node tools/combofixtures/generate.mjs <omniroute-package-root>

The package root is the installed `omniroute` directory whose
`package.json` version is 3.8.55; a wrong version is refused. The
scenario file and output file default to the two paths above and may be
overridden as the second and third positional arguments.

Each probe has 120000 ms to load the package and resolve one scenario.
On a slower machine, pass `--timeout-ms 240000` before the package root.
The value must be a decimal integer from 1 to 2147483647. A timeout stops
generation, removes the temporary workspace and leaves the output untouched.
Run the offline generator checks by hand with
`node --test tools/combofixtures/generate.test.mjs`.

Each scenario runs in a fresh temporary data directory and home that are
removed afterwards. The probe sets `NODE_TEST_CONTEXT` so the pinned
release skips background version checks. It simulates an absent local
tsx parent pipe without opening a socket. A network call or child process launch
stops the probe even if the release catches exceptions. The guard covers the Node
APIs used by this release. Use only a trusted package.

The probe inserts raw combo rows in the temporary database so that
`getCombos` normalizes them on read. It hides models with `setModelIsHidden`
and dispatches the stored combo with the result of `getHiddenChatModels`.
The fixture records the release version and SHA-256 of the scenario file.
Each scenario includes the rows returned by `withHiddenComboMembers` under
`listed`, without timestamps, and either the first dispatched target (model, step id, provider, connection
id and allowed connection ids) or the rejection (HTTP status and error
code). Output is deterministic: two runs over the same scenario file
produce identical bytes.

For a scenario change, edit the scenario file and rerun the generator.

When moving the release pin, update `PINNED_VERSION` in `generate.mjs`
alongside `providerAliasRelease` in `internal/aigateway/provideralias_gen.go`.
Update the test package version in `generate.test.mjs` and the version
references in this note and the usage comment. Pass the unpacked npm
package for that new version to the generator. Run it twice, compare
the output bytes, then run `go test ./internal/aigateway -run TestComboFixturesMatchDoctor`.

Never hand-edit the fixture file or its checksum; the Go test
(`internal/aigateway/combofixtures_test.go`) fails on a version mismatch,
a checksum mismatch, or a missing result.

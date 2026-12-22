#!/usr/bin/env node
// Hand-run generator for internal/aigateway/testdata/combo-fixtures.json.
// It loads the pinned OmniRoute release's own TypeScript and calls its
// combo entry point (handleComboChat in open-sse/services/combo.ts) for
// each scenario in the hand-written scenario file, recording the first
// dispatch or the rejection. It reimplements no resolution rule.
// Usage: node tools/combofixtures/generate.mjs <package-root> [scenario-file] [output-file]
//   <package-root>  the installed OmniRoute package directory (must be 3.8.55)
//   scenario-file   default internal/aigateway/testdata/combo-scenarios.json
//   output-file     default internal/aigateway/testdata/combo-fixtures.json
// Never run this from make, CI or the dot binary. See README.md here.
import { spawnSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, writeFileSync, cpSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { createHash } from "node:crypto";
import { fileURLToPath, pathToFileURL } from "node:url";

const PINNED_VERSION = "3.8.55";
const HERE = path.dirname(fileURLToPath(import.meta.url));
const REPO = path.resolve(HERE, "../..");

const pkgRoot = process.argv[2];
if (!pkgRoot) {
  console.error("usage: node tools/combofixtures/generate.mjs <package-root> [scenario-file] [output-file]");
  process.exit(2);
}
const scenarioFile = process.argv[3] ?? path.join(REPO, "internal/aigateway/testdata/combo-scenarios.json");
const outputFile = process.argv[4] ?? path.join(REPO, "internal/aigateway/testdata/combo-fixtures.json");

let pkgVersion;
try {
  pkgVersion = JSON.parse(readFileSync(path.join(pkgRoot, "package.json"), "utf8")).version;
} catch {
  console.error(`refusing: no readable package.json under ${pkgRoot}`);
  process.exit(1);
}
if (pkgVersion !== PINNED_VERSION) {
  console.error(`refusing: package version ${pkgVersion}, expected pinned ${PINNED_VERSION}`);
  process.exit(1);
}

const scenarioBytes = readFileSync(scenarioFile);
const scenarios = JSON.parse(scenarioBytes.toString("utf8"));
const checksum = createHash("sha256").update(scenarioBytes).digest("hex");

const probe = path.join(HERE, "probe.mts");
const loader = path.join(HERE, "loader.mjs");
const guard = path.join(HERE, "guard.mjs");
const results = [];
for (const scenario of scenarios) {
  const work = mkdtempSync(path.join(tmpdir(), "combofixtures-"));
  const home = path.join(work, "home");
  const data = path.join(work, "data");
  const stage = path.join(work, "probe");
  try {
    cpSync(probe, path.join(stage, "probe.mts"));
    const child = spawnSync(
      process.execPath,
      ["--import", "node:module", "--import", pathToFileURL(guard).href, "--input-type=module", "-e",
       `import { register } from "node:module"; register(${JSON.stringify(pathToFileURL(loader).href)}); await import(${JSON.stringify(pkgRoot + "/node_modules/tsx/dist/esm/index.mjs")}); await import(${JSON.stringify(pkgRoot + "/open-sse/utils/setupPolyfill.ts")}); await import(${JSON.stringify(pathToFileURL(path.join(stage, "probe.mts")).href)});`],
      {
        env: {
          PATH: process.env.PATH ?? "",
          HOME: home,
          DATA_DIR: data,
          OMNIROUTE_PKG: pkgRoot,
          SCENARIO_JSON: JSON.stringify(scenario),
        },
        encoding: "utf8",
        timeout: 120000,
      },
    );
    if (child.status !== 0) {
      console.error(`scenario ${scenario.name}: probe failed (status ${child.status})`);
      console.error(child.stderr.slice(0, 2000));
      process.exit(1);
    }
    const line = child.stdout.trim().split("\n").filter(Boolean).pop();
    const outcome = JSON.parse(line);
    results.push({ name: scenario.name, ...outcome });
  } finally {
    rmSync(work, { recursive: true, force: true });
  }
}

const fixture = {
  version: PINNED_VERSION,
  scenarioChecksum: checksum,
  scenarios: results,
};
writeFileSync(outputFile, JSON.stringify(fixture, null, 2) + "\n");
console.log(`wrote ${outputFile} (${results.length} scenarios, version ${PINNED_VERSION})`);

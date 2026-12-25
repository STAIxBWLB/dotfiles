#!/usr/bin/env node
// Hand-run generator for internal/aigateway/testdata/combo-fixtures.json.
// It loads the pinned OmniRoute release's own TypeScript and calls its
// combo entry point (handleComboChat in open-sse/services/combo.ts) for
// each scenario in the hand-written scenario file, recording the first
// dispatch or the rejection. It reimplements no resolution rule.
// Usage: node tools/combofixtures/generate.mjs [--timeout-ms N] <package-root> [scenario-file] [output-file]
//   <package-root>  the installed OmniRoute package directory (must be 3.8.55)
//   scenario-file   default internal/aigateway/testdata/combo-scenarios.json
//   output-file     default internal/aigateway/testdata/combo-fixtures.json
// Never run this from make, CI or the dot binary. See README.md here.
import { spawnSync } from "node:child_process";
import { copyFileSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { createHash } from "node:crypto";
import { fileURLToPath, pathToFileURL } from "node:url";

const PINNED_VERSION = "3.8.55";
const HERE = path.dirname(fileURLToPath(import.meta.url));
const REPO = path.resolve(HERE, "../..");

const args = process.argv.slice(2);
let timeout = 120000;
if (args[0] === "--timeout-ms") {
  const value = args[1];
  if (!/^[1-9][0-9]*$/.test(value) || Number(value) > 2147483647) {
    console.error("--timeout-ms requires an integer from 1 to 2147483647.");
    process.exit(2);
  }
  timeout = Number(value);
  args.splice(0, 2);
}
if (!args[0] || args.length > 3) {
  console.error("usage: node tools/combofixtures/generate.mjs [--timeout-ms N] <package-root> [scenario-file] [output-file]");
  process.exit(2);
}
const pkgRoot = path.resolve(args[0]);
const scenarioFile = args[1] ?? path.join(REPO, "internal/aigateway/testdata/combo-scenarios.json");
const outputFile = args[2] ?? path.join(REPO, "internal/aigateway/testdata/combo-fixtures.json");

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
const loader = pathToFileURL(path.join(HERE, "loader.mjs")).href;
const guard = pathToFileURL(path.join(HERE, "guard.mjs")).href;
const tsx = pathToFileURL(path.join(pkgRoot, "node_modules/tsx/dist/esm/index.mjs")).href;
const polyfill = pathToFileURL(path.join(pkgRoot, "open-sse/utils/setupPolyfill.ts")).href;
const results = [];
for (const scenario of scenarios) {
  const work = mkdtempSync(path.join(tmpdir(), "combofixtures-"));
  const home = path.join(work, "home");
  const data = path.join(work, "data");
  const stage = path.join(work, "probe");
  try {
    mkdirSync(stage);
    const staged = path.join(stage, "probe.mts");
    copyFileSync(probe, staged);
    const child = spawnSync(
      process.execPath,
      ["--import", guard, "--input-type=module", "-e", `
        import { register } from "node:module";
        register(${JSON.stringify(loader)});
        await import(${JSON.stringify(tsx)});
        await import(${JSON.stringify(polyfill)});
        await import(${JSON.stringify(pathToFileURL(staged).href)});
      `],
      {
        cwd: work,
        env: {
          PATH: process.env.PATH ?? "",
          HOME: home,
          NODE_TEST_CONTEXT: "combofixtures", // Suppress release background version refreshes.
          TMPDIR: work,
          DATA_DIR: data,
          OMNIROUTE_PKG: pkgRoot,
          SCENARIO_JSON: JSON.stringify(scenario),
        },
        encoding: "utf8",
        timeout,
        killSignal: "SIGKILL",
      },
    );
    if (child.error || child.status !== 0) {
      let reason;
      if (child.error?.code === "ETIMEDOUT") {
        reason = `probe timed out after ${timeout} ms. Check the scenario or increase --timeout-ms.`;
      } else if (child.status === 77) {
        reason = "network access blocked or child process denied. Check the release and scenario for unexpected requests or commands.";
      } else {
        const cause = child.error?.code ?? child.signal ?? `status ${child.status}`;
        reason = `probe failed (${cause}). Check the package and scenario inputs.`;
      }
      // The release may include sensitive request data in its stderr.
      console.error(`scenario ${scenario.name}: ${reason}`);
      process.exitCode = 1;
      break;
    }
    const line = child.stdout.split("\n").find(line => line.startsWith('{"listed":'));
    const outcome = JSON.parse(line);
    results.push({ name: scenario.name, ...outcome });
  } finally {
    rmSync(work, { recursive: true, force: true });
  }
}

if (!process.exitCode) {
  const fixture = {
    version: PINNED_VERSION,
    scenarioChecksum: checksum,
    scenarios: results,
  };
  writeFileSync(outputFile, JSON.stringify(fixture, null, 2) + "\n");
  console.log(`wrote ${outputFile} (${results.length} scenarios, version ${PINNED_VERSION})`);
}

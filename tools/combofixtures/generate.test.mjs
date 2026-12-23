// Hand-run regression checks. A synthetic loader stands in for the release.
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const generator = fileURLToPath(new URL("./generate.mjs", import.meta.url));

function generate(t, source, args = [], version = "3.8.55") {
  const root = mkdtempSync(path.join(tmpdir(), "combo-test-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const loader = path.join(root, "node_modules/tsx/dist/esm");
  const scratch = path.join(root, "tmp");
  mkdirSync(loader, { recursive: true });
  mkdirSync(scratch);
  writeFileSync(path.join(root, "package.json"), JSON.stringify({ version, type: "module" }));
  writeFileSync(path.join(loader, "index.mjs"), source);
  mkdirSync(path.join(root, "open-sse/utils"), { recursive: true });
  mkdirSync(path.join(root, "open-sse/services"));
  writeFileSync(path.join(root, "open-sse/utils/setupPolyfill.ts"), "");
  writeFileSync(path.join(root, "open-sse/services/combo.ts"), `
    import assert from "node:assert/strict";
    export async function handleComboChat({ isModelAvailable, handleSingleModel }) {
      assert.equal(await isModelAvailable("lab/missing"), "model_not_in_catalog");
      assert.equal(await isModelAvailable("lab/listed"), true);
      return handleSingleModel({}, "lab/listed");
    }
  `);
  writeFileSync(path.join(root, "scenarios.json"), JSON.stringify([
    { name: "example", combo: { name: "sample" }, listedModels: ["lab/listed"] },
  ]));
  writeFileSync(path.join(root, "output.json"), "unchanged");
  const child = spawnSync(process.execPath, [generator, ...args, root, "scenarios.json", "output.json"], {
    cwd: root, env: { HOME: root, TMPDIR: scratch }, encoding: "utf8", timeout: 10000,
  });
  assert.ifError(child.error);
  assert.deepEqual(readdirSync(scratch).filter(name => name.startsWith("combofixtures-")), []);
  return { child, output: readFileSync(path.join(root, "output.json"), "utf8") };
}

function run(t, ...args) {
  const { child, output } = generate(t, ...args);
  assert.notEqual(child.status, 0);
  assert.equal(output, "unchanged");
  return child.stderr;
}

test("a caught fetch attempt cannot produce a fixture", t => {
  // A data URL cannot send traffic even if the guard regresses.
  const source = `
    try { await fetch("data:,fixture"); } catch {}
    console.log(JSON.stringify({ rejection: { status: 400 } }));
    process.exit(0);
  `;
  assert.match(run(t, source), /network access blocked/);
});

test("a failed probe cleans its workspace", t => {
  assert.match(run(t, "process.exit(3)"), /status 3/);
});

test("a timed-out probe cleans its workspace and suggests a remedy", t => {
  assert.match(run(t, "await new Promise(resolve => setTimeout(resolve, 5000))", ["--timeout-ms", "100"]), /timed out.*100 ms.*--timeout-ms/);
});

test("invalid timeout and package version are refused before probing", t => {
  for (const value of ["0", "-1", "2.5", "abc", "2147483648"]) {
    assert.match(run(t, "", ["--timeout-ms", value]), /--timeout-ms.*integer/);
  }
  assert.match(run(t, "", [], "0.0.0"), /expected pinned/);
});

test("the staged probe reports catalog misses and dispatches listed models", t => {
  const { child, output } = generate(t, "");
  assert.equal(child.status, 0, child.stderr);
  const fixture = JSON.parse(output);
  assert.equal(fixture.scenarios.length, 1);
  assert.equal(fixture.scenarios[0].dispatch.model, "lab/listed");
});

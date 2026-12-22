// Hand-run regression checks. A synthetic loader stands in for the release.
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const generator = fileURLToPath(new URL("./generate.mjs", import.meta.url));

function run(t, source, args = [], version = "3.8.55") {
  const root = mkdtempSync(path.join(tmpdir(), "combo-test-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const loader = path.join(root, "node_modules/tsx/dist/esm");
  const scratch = path.join(root, "tmp");
  mkdirSync(loader, { recursive: true });
  mkdirSync(scratch);
  writeFileSync(path.join(root, "package.json"), JSON.stringify({ version }));
  writeFileSync(path.join(loader, "index.mjs"), source);
  writeFileSync(path.join(root, "scenarios.json"), '[{"name":"example"}]');
  writeFileSync(path.join(root, "output.json"), "unchanged");
  const child = spawnSync(process.execPath, [generator, ...args, root, "scenarios.json", "output.json"], {
    cwd: root, env: { HOME: root, TMPDIR: scratch }, encoding: "utf8", timeout: 10000,
  });
  assert.ifError(child.error);
  assert.deepEqual(readdirSync(scratch).filter(name => name.startsWith("combofixtures-")), []);
  assert.notEqual(child.status, 0);
  assert.equal(readFileSync(path.join(root, "output.json"), "utf8"), "unchanged");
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

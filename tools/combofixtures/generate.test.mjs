// Hand-run regression checks. A synthetic loader stands in for the release.
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const generator = fileURLToPath(new URL("./generate.mjs", import.meta.url));

function generate(t, source, args = [], version = "3.8.55", prefix = "combo-test-") {
  const root = mkdtempSync(path.join(tmpdir(), prefix));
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
  const modules = {
    "open-sse/services/model.ts": 'export const parseModel = () => ({ model: "listed" });',
    "src/lib/db/providers/nodes.ts": "export function createProviderNode(node) { globalThis.nodeID = node.id; }",
    "src/lib/db/providers.ts": "export function createProviderConnection({ provider }) { return { id: provider }; }",
    "src/lib/db/models.ts": `
      import assert from "node:assert/strict";
      export function replaceSyncedAvailableModelsForConnection(provider, connection, rows) {
        assert.equal(provider, globalThis.nodeID);
        assert.equal(connection, "example-node");
        assert.equal(rows[0].id, "listed");
        globalThis.seeded = true;
      }
    `,
    "src/sse/handlers/chat/comboPreflightModelInfo.ts": `
      export function getComboPreflightModelInfo(address) {
        if (!globalThis.seeded) throw new Error("missing catalog");
        if (address === "lab/missing") return { errorType: "model_not_found" };
        if (address === "lab/retired") return null;
        return { model: address };
      }
    `,
  };
  for (const [file, code] of Object.entries(modules)) {
    mkdirSync(path.dirname(path.join(root, file)), { recursive: true });
    writeFileSync(path.join(root, file), code);
  }
  writeFileSync(path.join(root, "open-sse/services/combo.ts"), `
    import assert from "node:assert/strict";
    import "@/lib/db/providers/nodes";
    export async function handleComboChat({ isModelAvailable, handleSingleModel }) {
      assert.equal(await isModelAvailable("lab/missing"), "model_not_in_catalog");
      assert.equal(await isModelAvailable("lab/listed"), true);
      assert.equal(await isModelAvailable("lab/registry-fallback"), true);
      assert.equal(await isModelAvailable("lab/retired"), false);
      return handleSingleModel({}, "lab/listed");
    }
  `);
  writeFileSync(path.join(root, "scenarios.json"), JSON.stringify([
    {
      name: "example", combo: { name: "sample" },
      nodes: [{ id: "example-node", prefix: "lab", name: "Example" }],
      listedModels: ["lab/listed"], catalogOwners: { "lab/listed": ["example-node"] },
    },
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

test("a caught WebSocket attempt cannot produce a fixture", t => {
  // An invalid scheme keeps this offline even without the guard.
  const source = `
    try { new WebSocket("data:,fixture"); } catch {}
    console.log(JSON.stringify({ rejection: { status: 400 } }));
    process.exit(0);
  `;
  assert.match(run(t, source), /network access blocked/);
});

test("package paths with URL delimiters preserve direct and alias imports", t => {
  const { child, output } = generate(t, "", [], undefined, "combo #? ");
  assert.equal(child.status, 0, child.stderr);
  assert.equal(JSON.parse(output).scenarios[0].dispatch.model, "lab/listed");
});

// Runs one scenario through the pinned release's handleComboChat and
// prints one JSON line: the first dispatched target, or the rejection.
// The parent (generate.mjs) owns the environment, version check and
// output; this file only drives the release entry point.
// Input (env SCENARIO_JSON): the scenario object from the scenario file.
// Output (stdout): {"dispatch": {...}} | {"rejection": {status, errorCode}}
const { handleComboChat } = await import(
  process.env.OMNIROUTE_PKG + "/open-sse/services/combo.ts"
);

const scenario = JSON.parse(process.env.SCENARIO_JSON);
const pkg = process.env.OMNIROUTE_PKG;
const { createProviderNode } = await import(pkg + "/src/lib/db/providers/nodes.ts");
const { createProviderConnection } = await import(pkg + "/src/lib/db/providers.ts");
const { replaceSyncedAvailableModelsForConnection } = await import(pkg + "/src/lib/db/models.ts");
const { parseModel } = await import(pkg + "/open-sse/services/model.ts");
const { getComboPreflightModelInfo } = await import(pkg + "/src/sse/handlers/chat/comboPreflightModelInfo.ts");

// Seed only the discovery inputs. The release decides which provider owns
// a requested address and whether its active catalog is authoritative.
for (const node of scenario.nodes) {
  await createProviderNode({ id: node.id, name: node.name, prefix: node.prefix, type: "openai-compatible" });
}
const catalogs = new Map<string, Set<string>>();
for (const address of scenario.listedModels) {
  const { model } = parseModel(address);
  if (!model || !scenario.catalogOwners[address]?.length) throw new Error("Incomplete catalog input");
  for (const provider of scenario.catalogOwners[address]) {
    if (!catalogs.has(provider)) catalogs.set(provider, new Set());
    catalogs.get(provider)!.add(model);
  }
}
for (const [provider, models] of catalogs) {
  const connection = await createProviderConnection({ provider, name: "fixture", isActive: true });
  await replaceSyncedAvailableModelsForConnection(provider, connection.id, Array.from(models, id => ({ id, name: id })));
}

async function isModelAvailable(model: string) {
  const info = await getComboPreflightModelInfo(model);
  if (!info) return false;
  return info.errorType === "model_not_found" ? "model_not_in_catalog" : true;
}

const log = { info: () => {}, warn: () => {}, error: () => {}, debug: () => {} };
let first: any = null;

const resp = await handleComboChat(
  {
    body: { model: scenario.combo.name, messages: [{ role: "user", content: "hi" }] },
    combo: scenario.combo,
    handleSingleModel: async (_body: any, modelStr: string, target?: any) => {
      if (!first) {
        first = {
          model: modelStr,
          stepId: target?.stepId ?? null,
          provider: target?.provider ?? null,
          connectionId: target?.connectionId ?? null,
          allowedConnectionIds: target?.allowedConnectionIds ?? null,
        };
      }
      return new Response(JSON.stringify({ ok: true }), {
        status: 200,
        headers: { "content-type": "application/json" },
      });
    },
    isModelAvailable,
    log,
    settings: scenario.settings ?? {},
    allCombos: scenario.allCombos ?? [],
    hiddenModelsByProvider: new Map(
      Object.entries(scenario.hiddenModelsByProvider ?? {}).map(([k, v]) => [k, new Set(v as string[])]),
    ),
  },
  scenario.scheduleTime,
);

if (first) {
  process.stdout.write(JSON.stringify({ dispatch: first }) + "\n");
} else if (resp.status >= 400) {
  let errorCode: string | null = null;
  try {
    const parsed = JSON.parse(await resp.text());
    errorCode = parsed?.error?.code ?? parsed?.code ?? null;
  } catch {}
  process.stdout.write(JSON.stringify({ rejection: { status: resp.status, errorCode } }) + "\n");
} else {
  process.stdout.write(JSON.stringify({ rejection: { status: resp.status, errorCode: null } }) + "\n");
}
process.exit(0);

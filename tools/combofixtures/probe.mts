// Runs one scenario through the pinned release's handleComboChat and
// prints one JSON line: the first dispatched target, or the rejection.
// The parent (generate.mjs) owns the environment, version check and
// output; this file only drives the release entry point.
// Input (env SCENARIO_JSON): the scenario object from the scenario file.
// Output contains the listed rows and either dispatch or rejection.
const { handleComboChat } = await import(
  "@omniroute/open-sse/services/combo.ts"
);

const scenario = JSON.parse(process.env.SCENARIO_JSON);
const { createProviderNode } = await import("@/lib/db/providers/nodes.ts");
const { createProviderConnection } = await import("@/lib/db/providers.ts");
const { replaceSyncedAvailableModelsForConnection } = await import("@/lib/db/models.ts");
const { parseModel } = await import("@omniroute/open-sse/services/model.ts");
const { getComboPreflightModelInfo } = await import("@/sse/handlers/chat/comboPreflightModelInfo.ts");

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

// Raw rows let the release normalize legacy and invalid steps on read.
const { getDbInstance } = await import("@/lib/db/core.ts");
const { getCombos } = await import("@/lib/db/combos.ts");
const { setModelIsHidden } = await import("@/lib/db/models.ts");
const { getHiddenChatModels } = await import("@/lib/hiddenChatModels.ts");
const { withHiddenComboMembers } = await import("@/lib/combos/hiddenComboMembers.ts");
const insert = getDbInstance().prepare(
  "INSERT INTO combos (id, name, data, sort_order, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)"
);
const stamp = new Date(scenario.scheduleTime ?? 0).toISOString();
for (const [index, row] of [scenario.combo, ...(scenario.allCombos ?? [])].entries()) {
  insert.run(row.id ?? row.name, row.name, JSON.stringify(row), index, stamp, stamp);
}
for (const [provider, models] of Object.entries(scenario.hiddenModelsByProvider ?? {})) {
  for (const model of models as string[]) setModelIsHidden(provider, model, true);
}
const allCombos = await getCombos();
const combo = allCombos.find(row => row.name === scenario.combo.name);
if (!combo) throw new Error("Stored combo missing");
const listed = (await withHiddenComboMembers(allCombos)).map(
  ({ createdAt, updatedAt, ...row }) => row
);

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
    combo,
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
    allCombos,
    hiddenModelsByProvider: await getHiddenChatModels(),
  },
  scenario.scheduleTime,
);

if (first) {
  process.stdout.write(JSON.stringify({ listed, dispatch: first }) + "\n");
} else if (resp.status >= 400) {
  let errorCode: string | null = null;
  try {
    const parsed = JSON.parse(await resp.text());
    errorCode = parsed?.error?.code ?? parsed?.code ?? null;
  } catch {}
  process.stdout.write(JSON.stringify({ listed, rejection: { status: resp.status, errorCode } }) + "\n");
} else {
  process.stdout.write(JSON.stringify({ listed, rejection: { status: resp.status, errorCode: null } }) + "\n");
}
process.exit(0);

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
const listed = new Set<string>(scenario.listedModels);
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
    isModelAvailable: async (model: string) =>
      listed.has(model) ? true : "model_not_in_catalog",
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

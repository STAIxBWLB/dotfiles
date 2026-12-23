// ESM loader hook that resolves the pinned OmniRoute package's path
// aliases (@/* -> src/*, @omniroute/open-sse/* -> open-sse/*) from
// open-sse/tsconfig.json, which plain tsx cannot do on its own.
// OMNIROUTE_PKG names the package root; set by the parent process.
import path from "node:path";
import fs from "node:fs";
import { pathToFileURL } from "node:url";

const PKG = process.env.OMNIROUTE_PKG;

function tryFiles(p) {
  for (const cand of [
    p,
    p + ".ts",
    p + ".tsx",
    p + ".js",
    p + ".mjs",
    path.join(p, "index.ts"),
    path.join(p, "index.tsx"),
    path.join(p, "index.js"),
  ]) {
    try {
      if (fs.statSync(cand).isFile()) return cand;
    } catch {}
  }
  return null;
}

export async function resolve(specifier, context, next) {
  let base = null;
  if (specifier.startsWith("@/")) base = path.join(PKG, "src", specifier.slice(2));
  else if (specifier === "@omniroute/open-sse") base = path.join(PKG, "open-sse");
  else if (specifier.startsWith("@omniroute/open-sse/"))
    base = path.join(PKG, specifier.slice("@omniroute/".length));
  if (base) {
    const hit = tryFiles(base);
    if (hit) return { url: pathToFileURL(hit).href, shortCircuit: true };
  }
  return next(specifier, context);
}

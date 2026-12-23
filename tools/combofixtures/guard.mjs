// Preloaded in the disposable probe only. A thrown error can be caught
// and mistaken for a release rejection. Exit before returning to the caller.
import path from "node:path";
import net from "node:net";
import dns from "node:dns";
import dgram from "node:dgram";
import { syncBuiltinESMExports } from "node:module";

function blocked() {
  process.exit(77); // Recognized by generate.mjs. Never report request data.
}

globalThis.fetch = blocked;
// Native WebSocket can connect without using the patched socket methods.
// Keep its constants and prototype available to modules that inspect them.
if (globalThis.WebSocket) {
  globalThis.WebSocket = new Proxy(globalThis.WebSocket, { construct: blocked, apply: blocked });
}
// tsx checks for its parent CLI's Unix pipe even when loaded directly.
// Simulate the absent pipe without opening any socket.
const parentPipe = path.join(process.env.TMPDIR, `tsx-${process.getuid()}`, `${process.ppid}.pipe`);
net.Socket.prototype.connect = function (options) {
  const target = Array.isArray(options) ? options[0] : options;
  if (target?.path !== parentPipe || target.port != null) blocked();
  process.nextTick(() => this.destroy(new Error("tsx parent pipe unavailable")));
  return this;
};
dgram.Socket.prototype.connect = blocked;
dgram.Socket.prototype.send = blocked;
for (const api of [dns, dns.promises, dns.Resolver.prototype, dns.promises.Resolver.prototype]) {
  for (const name of Object.getOwnPropertyNames(api)) {
    if (/^(lookup|resolve|reverse)/.test(name)) api[name] = blocked;
  }
}
syncBuiltinESMExports();

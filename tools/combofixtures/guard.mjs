// Network block for the fixture probe child. Any attempt throws, so the
// parent treats the whole run as failed. Only loopback is allowed, for
// the release's own local plumbing; provider calls are never loopback.
import net from "node:net";
import dns from "node:dns";

function blocked(what) {
  return () => {
    throw new Error("combofixtures: network access blocked (" + what + ")");
  };
}
globalThis.fetch = blocked("fetch");
net.Socket.prototype.connect = function (options, ...rest) {
  const host = typeof options === "string" ? options : options?.host ?? options?.path ?? "";
  if (host && host !== "127.0.0.1" && host !== "::1" && host !== "localhost") {
    throw new Error("combofixtures: network access blocked (socket " + host + ")");
  }
  return net.Socket.prototype.connect.call(this, options, ...rest);
};
dns.lookup = blocked("dns.lookup");
dns.resolve = blocked("dns.resolve");
dns.resolve4 = blocked("dns.resolve4");
dns.resolve6 = blocked("dns.resolve6");

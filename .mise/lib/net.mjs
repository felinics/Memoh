import { once } from "node:events";
import { connect, createServer } from "node:net";

/** Finds distinct free loopback ports. */
export async function freePorts(count) {
  const servers = Array.from({ length: count }, () => createServer().listen(0, "127.0.0.1"));
  await Promise.all(servers.map((server) => once(server, "listening")));
  const ports = servers.map((server) => server.address().port);
  await Promise.all(servers.map((server) => new Promise((resolve) => server.close(resolve))));
  return ports;
}

/** Reports whether something accepts loopback connections on the port. */
export async function isListening(port) {
  const accepts = (host) =>
    new Promise((resolve) => {
      const socket = connect({ host, port });
      socket.on("connect", () => resolve(true)).on("error", () => resolve(false));
      socket.on("connect", () => socket.destroy());
    });
  return (await Promise.all(["127.0.0.1", "::1"].map(accepts))).includes(true);
}

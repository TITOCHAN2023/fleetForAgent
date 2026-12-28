import assert from "node:assert/strict";
import { chmod, mkdtemp, rm, writeFile } from "node:fs/promises";
import net from "node:net";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";

import { launchPluginPeerProcess } from "./plugin-peer-plugin.mjs";
import { createPortForwardConfig, runPortForward } from "./port-forward.mjs";

const catalog = [{
  id: "fleet.portforward",
  version: "0.1.0",
  peer_protocols: [{
    id: "fleet.portforward.v1",
    abi: "fleet.plugin.peer.v1",
    transport: "direct_ordered",
    approval: "both_once",
    roles: { source: "listen", target: "connect" },
  }],
}];
const input = { deviceId: "pc", remotePort: "53124" };
const config = (value = input) => createPortForwardConfig(value, { operatorId: "op", catalog });

test("config carries ports only and defaults local to remote", () => {
  const value = config();
  assert.deepEqual(value.source.input, { local_port: 53124 });
  assert.deepEqual(value.target.input, { remote_port: 53124 });
  assert.equal(value.source.kind, "tool");
  assert.equal(value.target.id, "pc");
  assert.deepEqual(config({ ...input, localPort: 18000 }).source.input, { local_port: 18000 });
  for (const bad of ["0", "65536", "0.0.0.0:80", "-1", "", "1e3"]) {
    assert.throws(() => config({ ...input, remotePort: bad }), /port between/);
  }
  assert.throws(() => config({ ...input, deviceId: " " }), /device_id/);
  assert.throws(() => createPortForwardConfig(input, { operatorId: "op", catalog: [] }), { code: "plugin_unavailable" });
});

function fakePeer(outcomes, controller) {
  const ids = [];
  return {
    ids,
    async start(value) {
      ids.push(value.session_id);
      return { session_id: value.session_id };
    },
    async wait(_id, { onProgress }) {
      const outcome = outcomes.shift();
      if (!outcomes.length) controller.abort();
      if (outcome instanceof Error) throw outcome;
      onProgress({ local: { phase: "active" } });
      return { local: outcome };
    },
  };
}

test("renews with a fresh session, retries transient failures, stops on abort", async () => {
  const controller = new AbortController();
  const events = [];
  const delays = [];
  const failed = { phase: "failed", failure_code: "DIRECT_UNAVAILABLE", error: "no path" };
  const peer = fakePeer([{ phase: "completed" }, failed, failed, { phase: "completed" }, { phase: "completed" }], controller);
  await runPortForward(peer, () => config(), {
    signal: controller.signal,
    onEvent: (value) => events.push(value.event),
    sleep: async (ms) => delays.push(ms),
  });
  assert.equal(new Set(peer.ids).size, 5);
  assert.deepEqual(delays, [1000, 2000]);
  assert.deepEqual(events.filter((value) => value !== "forwarding"), ["renewing", "retrying", "retrying", "renewing"]);
});

test("does not retry a refused port or a Hub rejection", async () => {
  for (const outcome of [
    { phase: "failed", failure_code: "PORT_NOT_ALLOWED", error: "refused" },
    Object.assign(new Error("invalid source endpoint"), { status: 400 }),
  ]) {
    const peer = fakePeer([outcome, { phase: "completed" }], new AbortController());
    await assert.rejects(runPortForward(peer, () => config(), { sleep: async () => {} }));
    assert.equal(peer.ids.length, 1);
  }
});

const binary = process.env.FORWARD_TEST_PLUGIN;
test("real plugin processes forward through the Tool process runtime", { skip: !binary }, async () => {
  const dataDir = await mkdtemp(path.join(tmpdir(), "portforward-"));
  if (process.platform !== "win32") await chmod(binary, 0o700);
  const server = net.createServer((socket) => socket.pipe(socket));
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  await writeFile(path.join(dataDir, "config.json"), JSON.stringify({ allow_ports: [server.address().port] }));
  const probe = net.createServer();
  const local = await new Promise((resolve) => probe.listen(0, "127.0.0.1", () => resolve(probe.address().port)));
  await new Promise((resolve) => probe.close(resolve));
  const launch = (action, value) =>
    launchPluginPeerProcess({ path: binary, pluginId: "fleet.portforward", dataDir, action, input: value, peer: { kind: "tool", id: "x", name: "" } });
  const source = launch("listen", { local_port: local });
  const target = launch("connect", { remote_port: server.address().port });
  try {
    await Promise.all([source.open(), target.open()]);
    const pump = async (from, to) => {
      for (;;) {
        const record = await from.next();
        if (record.kind === "data") await to.writeData(record.data);
      }
    };
    const pumps = [pump(source, target), pump(target, source)].map((value) => value.catch(() => {}));
    const sent = Buffer.alloc(4 << 20, "fleet");
    const got = await new Promise((resolve, reject) => {
      const chunks = [];
      const socket = net.connect(local, "127.0.0.1", () => socket.end(sent));
      socket.on("data", (chunk) => chunks.push(chunk));
      socket.on("end", () => resolve(Buffer.concat(chunks)));
      socket.on("error", reject);
    });
    assert.ok(got.equals(sent));
    // cancel() rejects unless the process confirmed it and exited cleanly.
    await Promise.all([source.cancel(), target.cancel()]);
    await Promise.all(pumps);
  } finally {
    await source.abort().catch(() => {});
    await target.abort().catch(() => {});
    server.close();
    await rm(dataDir, { recursive: true, force: true });
  }
});

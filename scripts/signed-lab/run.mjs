// End to end: real hub in workerd, real agent, real tool. The hub then turns
// evil and tries what the design says must fail.
//   node scripts/signed-lab/run.mjs <worker bundle> <fleet-agent binary>
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { randomUUID } from "node:crypto";
import { once } from "node:events";
import { existsSync, mkdtempSync, readFileSync, rmSync } from "node:fs";
import net from "node:net";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { Miniflare, convertV4MiniflareOptions } from "../../packages/fleet-worker/node_modules/miniflare/dist/src/index.js";
import { runKeyCommand } from "../../packages/fleet-tool/keys-cli.mjs";
import { KeyStore } from "../../packages/fleet-tool/keystore.mjs";
import { createSignedClient } from "../../packages/fleet-tool/signed-client.mjs";

async function freePort() {
  const server = net.createServer().listen(0, "127.0.0.1");
  await once(server, "listening");
  const { port } = server.address();
  await new Promise((done) => server.close(done));
  return port;
}
async function until(check, what, ms = 30_000) {
  let last;
  for (const end = Date.now() + ms; Date.now() < end; await new Promise((done) => setTimeout(done, 200))) {
    try {
      const value = await check();
      if (value) return value;
    } catch (error) {
      last = error;
    }
  }
  throw new Error(`${what} did not happen${last ? `: ${last.message}` : ""}`);
}

const [bundle, binary] = process.argv.slice(2).map((path) => resolve(path));
const root = mkdtempSync(join(tmpdir(), "fleet-signed-"));
const port = await freePort();
const url = `http://127.0.0.1:${port}`;
const classes = { FLEET: "FleetDO", DEVICE: "DeviceDO", MCP: "McpDO", PEER_SESSION: "PeerSessionDO", REVOCATION: "RevocationDO", ROOM_RELAY: "RoomRelayDO" };
const mf = new Miniflare(convertV4MiniflareOptions({
  host: "127.0.0.1",
  port,
  workers: [{
    name: "fleet-signed-lab",
    modules: true,
    modulesRoot: dirname(bundle),
    scriptPath: bundle,
    compatibilityDate: "2026-04-07",
    bindings: { HUB_ORIGIN: url },
    ratelimits: Object.fromEntries(["OAUTH_RATE_LIMITER", "CHALLENGE_RATE_LIMITER"].map((name, i) => [
      name, { namespace_id: String(i + 1), simple: { limit: 6000, period: 60 } },
    ])),
    durableObjects: Object.fromEntries(Object.entries(classes).map(([key, className]) => [key, { className, useSQLite: true }])),
  }],
}));

const settings = `127.0.0.1:${await freePort()}`;
const home = join(root, "agent");
let log = "";
let agent;
function startAgent(env = {}) {
  agent = spawn(binary, ["--daemon"], {
    env: {
      PATH: process.env.PATH, HOME: root, SHELL: "/bin/sh", FLEET_HOME: home, FLEET_SETTINGS_ADDR: settings,
      FLEET_URL: url, FLEET_ENABLED: "1", FLEET_PERMIT: "allow", FLEET_PROXY: "direct", ...env,
    },
    stdio: ["ignore", "pipe", "pipe"],
  });
  for (const stream of [agent.stdout, agent.stderr]) stream.on("data", (data) => (log += data));
}
async function stopAgent() {
  if (!agent || agent.exitCode !== null) return;
  agent.kill("SIGTERM");
  const force = setTimeout(() => agent.kill("SIGKILL"), 10_000);
  await once(agent, "exit");
  clearTimeout(force);
}
const agentState = async () => (await fetch(`http://${settings}/api/state`)).json();

try {
  await mf.ready;
  const fleets = await mf.getDurableObjectNamespace("FLEET");
  const fleet = fleets.get(fleets.idFromName("fleet"));
  const login = await fleet.fetch("https://fleet/oauth", { method: "POST", body: JSON.stringify({ email: "signed@example.test", provider: "local-test" }) });
  const cookie = login.headers.get("set-cookie").split(";")[0];
  const minted = await (await fetch(`${url}/v1/hub_token`, { method: "POST", headers: { cookie, origin: url } })).json();

  const store = new KeyStore(join(root, "keys"));
  const tool = async (command, ...args) => {
    const lines = [];
    const person = () => ({
      close() {},
      ask: async (question) => [...lines.join("\n").matchAll(/\d+\. ([a-z]+)/g)][Number(question.match(/\d+/)[0]) - 1][1],
    });
    await runKeyCommand(command, args, { store, url, token: minted.token, person, print: (line) => lines.push(line) });
    return lines;
  };
  await tool("init");
  const [token] = await tool("token", "lab");
  startAgent({ FLEET_TOKEN: token });
  const state = await until(async () => {
    const value = await agentState();
    return value.conn === "online" && value.ownerKey && value;
  }, "pairing");
  assert.equal(state.ownerKey, store.data.root);
  assert.ok(!readFileSync(join(home, "config.json"), "utf8").includes("flt_2m."), "the machine token must be gone from disk");
  const id = state.deviceId;

  const boxes = [];
  const client = createSignedClient({
    store,
    url,
    fetch: (input, init) => {
      const body = init?.body ? JSON.parse(init.body) : {};
      if (body.box) boxes.push(body.box);
      return fetch(input, init);
    },
  });
  const call = async (path, body = {}) => (await client.tryRpc(path, { device_id: id, ...body }, { fingerprint: "lab" })).value;
  const finish = async (started) =>
    until(async () => {
      const row = await call("/v1/get_result", { corr: started.corr, wait_ms: 10_000 });
      return row.exit_code !== undefined && row.status !== "running" && row;
    }, "the command");

  const counter = join(root, "counter");
  const ran = await finish(await call("/v1/run", { command: `echo x >> ${counter}; echo signed-$((20+3))` }));
  assert.match(ran.stdout, /signed-23/);
  assert.equal(ran.exit_code, 0);
  const replayable = boxes[0];

  const session = await call("/v1/run", { command: "read answer; echo got-$answer" });
  await call("/v1/type", { corr: session.corr, keys: "typed\r" });
  assert.match((await finish(session)).stdout, /got-typed/);
  assert.ok("screen" in (await call("/v1/read_screen", { corr: session.corr })));
  assert.ok(Array.isArray((await call("/v1/list_panes")).panes));
  const plugins = await call("/v1/plugin", { operation: "list" });
  assert.equal((await until(async () => {
    const row = await call("/v1/plugin_result", { corr: plugins.corr });
    return row.status === "done" && row;
  }, "the plugin list")).ok, true);
  console.log("PASS: signed run, typing, screen, panes and plugin list");

  // From here on the hub is the attacker. It talks to the device object directly.
  const objects = await mf.getDurableObjectNamespace("DEVICE");
  const evil = (path, body) => objects.get(objects.idFromName(id)).fetch(`https://device${path}`, { method: "POST", body: JSON.stringify(body) });
  const pwned = join(root, "pwned");
  await evil("/run", { command: `touch ${pwned}` });
  await evil("/type", { keys: `touch ${pwned}\r` });
  await evil("/plugin", { operation: "list" });
  const replay = async () => (await evil("/sealed", { id: randomUUID(), box: replayable, operator: "evil", wait_ms: 10_000 })).json();
  assert.match((await replay()).error, /already delivered/);
  const old = await fetch(`${url}/v1/run`, { method: "POST", headers: { cookie, origin: url }, body: JSON.stringify({ device_id: id, command: `touch ${pwned}` }) });
  assert.equal((await old.json()).code, "SIGNED_ONLY");

  await stopAgent();
  startAgent({ FLEET_TOKEN: minted.token });
  await until(async () => (await agentState()).conn === "online", "reconnecting after a restart with the old token in the environment");
  assert.match((await replay()).error, /already delivered/);
  assert.equal(existsSync(pwned), false, "the hub ran a command");
  assert.equal(readFileSync(counter, "utf8"), "x\n", "a replayed command ran");
  assert.match((await finish(await call("/v1/run", { command: "echo back" }))).stdout, /back/);
  console.log("PASS: unsigned, downgraded and replayed commands fail, also after a restart");

  await tool("revoke", "lab");
  await until(async () => (await agentState()).conn !== "online", "disconnecting");
  await assert.rejects(createSignedClient({ store, url }).device(id), /revoked/);
  console.log("PASS: revoking the machine token cuts the machine off");
} catch (error) {
  console.error(log.split("\n").slice(-60).join("\n"));
  throw error;
} finally {
  await stopAgent();
  await mf.dispose();
  rmSync(root, { recursive: true, force: true });
}

import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync, statSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test, { after } from "node:test";

import { KEY_COMMANDS, joinCode, runKeyCommand } from "../fleet-tool/keys-cli.mjs";
import { FLEET_VERSION } from "../fleet-tool/operator.mjs";
import { KeyStore } from "../fleet-tool/keystore.mjs";
import { createSignedClient } from "../fleet-tool/signed-client.mjs";
import {
  Identity,
  Root,
  fromBase64url,
  issueDevice,
  issueEnrol,
  issueRevocations,
  newSeed,
  openCommand,
  parseMachineToken,
  signLogin,
  toBase64url,
} from "../fleet-tool/trust.mjs";
import fleetWorker, { DeviceDO, FleetDO } from "./src/index.ts";
import { SealedRelay } from "./src/sealed-relay.mjs";
import { highSecAuthorization } from "./src/tokenv1.mjs";

Object.assign(globalThis, { WebSocketRequestResponsePair: class {} });

const ORIGIN = "https://fleet.example";
const USER = "account-a";
type Json = Record<string, any>;

const homes: string[] = [];
after(() => homes.forEach((home) => rmSync(home, { recursive: true, force: true })));
function newStore() {
  const home = mkdtempSync(join(tmpdir(), "fleet-keys-"));
  homes.push(home);
  return new KeyStore(home);
}
const b64 = (bytes: Uint8Array) => Buffer.from(bytes).toString("base64");
const unb64 = (text: string) => Buffer.from(text, "base64");

test("init, token, run, and revoke, with a hub that sees only ciphertext", async () => {
  const lab = await makeLab();
  const { store, words } = await lab.init();
  assert.equal(words.length, 24);
  assert.equal(statSync(store.path).mode & 0o077, 0, "keys are private");
  const everything = JSON.stringify([...lab.state.entries()]);
  assert.ok(!everything.includes(store.data.root_seed), "the hub must not hold the owner key");
  assert.ok(!everything.includes(store.data.operator_seed));

  for (const days of [[], ["0"], ["x"]]) {
    await assert.rejects(lab.tool(store, "token", ["server", "--days", ...days]), /usage/);
  }
  const token = (await lab.tool(store, "token", ["server"]))[0]!;
  const machine = await lab.machine("server-1", token);
  assert.ok(!JSON.stringify([...lab.state.entries()]).includes(token.split(".")[1]!));

  const client = createSignedClient({ store, url: ORIGIN, fetch: lab.fetch });
  const run = await client.tryRpc("/v1/run", { device_id: "server-1", command: "secret-command" }, { fingerprint: "a" });
  assert.equal(run.value.status, "done");
  assert.equal(run.value.stdout, "ran secret-command");
  assert.ok(lab.wire.length > 0);
  assert.ok(!lab.wire.some((text) => text.includes("secret-command")), "the command crossed the hub in the clear");
  assert.ok(![...lab.state.entries()].some(([, value]) => JSON.stringify(value)?.includes("secret-command")));

  // Large answers arrive in parts.
  const shot = await client.tryRpc("/v1/desktop_screenshot", { device_id: "server-1" });
  assert.equal(shot.value.image_b64.length, 400_000);

  // The website and the old token cannot command it.
  for (const path of ["/v1/run", "/v1/type", "/v1/read_screen", "/v1/plugin", "/v1/get_result", "/v1/desktop_screenshot", "/v1/rtc/config"]) {
    const body = { device_id: "server-1", command: "x", keys: "x", operation: "list" };
    const response = await lab.post(path, body, await lab.legacy());
    assert.equal(((await response.json()) as Json).code, "SIGNED_ONLY", path);
    assert.equal(response.status, 409);
  }

  await lab.tool(store, "revoke", ["server"]);
  assert.equal(machine.closed, true, "the hub cuts the connection");
  await assert.rejects(machine.login(), /revoked/);
  await assert.rejects(
    createSignedClient({ store, url: ORIGIN, fetch: lab.fetch }).device("server-1"),
    /revoked/,
  );
});

test("the 24 words bring the owner key back", async () => {
  const lab = await makeLab();
  const { store, words } = await lab.init();
  const other = newStore();
  await lab.tool(other, "init", ["--restore"], { answers: [words.join("  ").toUpperCase()] });
  assert.equal(other.data.root_seed, store.data.root_seed);
  assert.notEqual(other.data.operator_seed, store.data.operator_seed);
  const wrong = [...words.slice(1), words[0]];
  await assert.rejects(
    lab.tool(newStore(), "init", ["--restore"], { answers: [wrong.join(" ")] }),
    /not the 24 words/,
  );
});

test("a second computer needs the code that it shows", async () => {
  const lab = await makeLab();
  const { store } = await lab.init();
  const token = (await lab.tool(store, "token", ["server"]))[0]!;
  await lab.machine("server-1", token);

  const laptop = newStore();
  let approved = false;
  const lines: string[] = [];
  await runKeyCommand("join", [store.data.root], {
    store: laptop,
    url: ORIGIN,
    fetch: lab.fetch,
    print: (line: string) => lines.push(line),
    pause: async () => {
      if (approved) return;
      approved = true;
      const code = lines.join("\n").match(/approve (\S+)/)![1]!;
      await assert.rejects(lab.tool(store, "approve", ["0000-0000-0000-0000"]), /no computer/);
      await lab.tool(store, "approve", [code.toLowerCase()]);
    },
  });
  const client = createSignedClient({ store: laptop, url: ORIGIN, fetch: lab.fetch });
  const run = { device_id: "server-1", command: "x" };
  assert.equal((await client.tryRpc("/v1/run", run)).value.status, "done");
  await assert.rejects(lab.tool(laptop, "token", ["more"]), /owner key is not on this computer/);

  const label = Object.values<Json>(store.data.issued).find((item) => item.kind === "operator")!.label;
  await lab.tool(store, "revoke", [label]);
  const again = createSignedClient({ store: laptop, url: ORIGIN, fetch: lab.fetch });
  await assert.rejects(again.tryRpc("/v1/run", run), /revoked/);
});

test("the tool notices a hub that swaps a machine or denies its key", async () => {
  const lab = await makeLab();
  const { store } = await lab.init();
  const token = (await lab.tool(store, "token", ["server"]))[0]!;
  await lab.machine("server-1", token);
  await lab.machine("server-2", token);
  const make = (change: (path: string, json: Json) => Json) =>
    createSignedClient({
      store,
      url: ORIGIN,
      fetch: async (input: string, init?: RequestInit) => {
        const response = await lab.fetch(input, init);
        const json = change(new URL(input).pathname, (await response.json()) as Json);
        return Response.json(json, { status: response.status });
      },
    });
  let other: Json = {};
  const honest = make((_path, json) => json);
  await honest.device("server-1");
  await make((path, json) => (path === "/v1/trust/device" ? (other = json) : json)).device("server-2");

  const swap = make((path, json) => (path === "/v1/trust/device" ? other : json));
  await assert.rejects(swap.device("server-1"), /used to be machine server-1/);
  const deny = make((path, json) => (path === "/v1/trust/device" ? { id: "server-1", signed: false } : json));
  await assert.rejects(deny.tryRpc("/v1/run", { device_id: "server-1", command: "x" }), /should never happen/);

  // Set up again with another key: stop until the user says so.
  const enrol = parseMachineToken(token);
  await lab.tool(store, "revoke", ["server-1"]);
  await lab.machine("server-1", token);
  assert.ok(enrol);
  await assert.rejects(make((_path, json) => json).device("server-1"), /has a new key/);
  await lab.tool(store, "trust", ["server-1"]);
  await make((_path, json) => json).device("server-1");
});

test("the old way stays shut until the user opens it for one machine", async () => {
  const lab = await makeLab();
  const { store } = await lab.init();
  const rows: Json = { old: { id: "old-1", signed: false }, NAS: { id: "server-1", signed: false } };
  const client = createSignedClient({
    store,
    url: ORIGIN,
    fetch: async (input: string, init?: RequestInit) => {
      const { device_id: name } = JSON.parse(String(init?.body ?? "{}")) as Json;
      const path = new URL(input).pathname;
      if (path === "/v1/trust/device" && rows[name]) return Response.json(rows[name]);
      if (path === "/v1/get_computer") return Response.json({ id: "somebody-else" });
      return lab.fetch(input, init);
    },
  });
  const token = (await lab.tool(store, "token", ["server"]))[0]!;
  await lab.machine("server-1", token);
  await client.device("server-1");

  await assert.rejects(client.tryRpc("/v1/run", { device_id: "old", command: "x" }), /legacy old/);
  assert.throws(() => client.requireHub("old"), /Nothing was sent/);
  await client.allowHub("old");
  assert.deepEqual(await client.tryRpc("/v1/run", { device_id: "old", command: "x" }), { handled: false });
  client.requireHub("old-1");
  // A new spelling of a known machine, and a name that suddenly means another one.
  await assert.rejects(client.tryRpc("/v1/run", { device_id: "NAS", command: "x" }), /should never happen/);
  await assert.rejects(client.allowHub("NAS"), /key of its own/);
  assert.throws(() => client.requireHub("server-1"), /does not work with such machines yet/);
  await assert.rejects(client.tryRpc("/v1/get_computer", { device_id: "old" }), /used to be machine old-1/);
});

test("processes that share a key file do not undo each other", async () => {
  const lab = await makeLab();
  const { store } = await lab.init();
  const root = store.rootIdentity();
  const keys = [1, 2].map(() => new Identity(newSeed()).fingerprint);
  const lists = [issueRevocations(root, 1, [keys[0]]), issueRevocations(root, 2, keys)];
  const server = new KeyStore(store.directory);
  store.update(() => ({ issued: { a: { label: "a" } } }));
  store.learnRevocations(lists[1]);
  server.learnRevocations(lists[0]);
  const now = new KeyStore(store.directory);
  assert.equal(now.root().revocationSeq, 2);
  assert.ok(now.data.issued.a && now.data.root_seed);
});

test("a machine that knows a newer list teaches it to the owner", async () => {
  const lab = await makeLab();
  const { store, words } = await lab.init();
  const token = (await lab.tool(store, "token", ["server"]))[0]!;
  const lost = toBase64url(new Identity(newSeed()).fingerprint);
  await lab.machine("server-1", token);
  // The list reached the machine, and the hub now hides it.
  const machineList = issueRevocations(store.rootIdentity(), 7, [fromBase64url(lost)]);
  lab.teach("server-1", machineList);
  const restored = newStore();
  await lab.tool(restored, "init", ["--restore"], { answers: [words.join(" ")] });
  const other = toBase64url(new Identity(newSeed()).fingerprint);
  await lab.tool(restored, "revoke", [other]);
  assert.deepEqual(new Set(restored.root().revoked()), new Set([lost, other]));
  assert.equal(restored.root().revocationSeq, 8);
});

test("silence is not success", async () => {
  const lab = await makeLab();
  const { store } = await lab.init();
  const token = (await lab.tool(store, "token", ["server"]))[0]!;
  await lab.machine("server-1", token);
  let time = Date.now();
  const client = createSignedClient({
    store,
    url: ORIGIN,
    now: () => (time += 4_000),
    fetch: async (input: string, init?: RequestInit) =>
      input.includes("/v1/sealed") ? Response.json({ parts: [] }) : lab.fetch(input, init),
  });
  const run = await client.tryRpc("/v1/run", { device_id: "server-1", command: "x" });
  assert.equal(run.value.status, "unknown");
  assert.ok(run.value.corr);
  await assert.rejects(client.tryRpc("/v1/type", { device_id: "server-1", keys: "x" }), /did not answer/);
  await assert.rejects(client.tryRpc("/v1/list_panes", { device_id: "server-1" }), /did not answer/);
});

test("the hub refuses strangers, stolen links, and takeovers", async () => {
  const lab = await makeLab();
  const { store } = await lab.init();
  const root = fromBase64url(store.data.root);
  const token = (await lab.tool(store, "token", ["server"]))[0]!;
  const first = await lab.machine("server-1", token);

  // A certificate chain that starts at another root.
  const [evilRoot, evilEnrol, evil] = [1, 2, 3].map(() => new Identity(newSeed()));
  const at = Date.now();
  const enrolCert = issueEnrol(evilRoot!, evilEnrol!.publicKey, at);
  const deviceCert = issueDevice(evilEnrol!, evil!, "server-1", at);
  const forged = {
    role: "device",
    root: store.data.root,
    enrol_cert: b64(enrolCert),
    device_cert: b64(deviceCert),
    at,
    sig: b64(signLogin(evil!, root, ORIGIN, at)),
  };
  assert.equal((await lab.post("/v1/trust/login", forged)).status, 403);

  // A login for another hub, or an old one.
  for (const [origin, time] of [["https://other.example", at], [ORIGIN, at - 3_600_000]] as const) {
    const body = {
      role: "operator",
      root: store.data.root,
      cert: store.data.operator_cert,
      at: time,
      sig: b64(signLogin(store.operator(), root, origin, time)),
    };
    assert.equal((await lab.post("/v1/trust/login", body)).status, 403, origin);
  }

  // Another machine with the same token cannot take a living machine's name.
  const twin = await lab.machine("server-1", token, { claim: false });
  const claimed = await twin.claim();
  assert.equal(claimed.status, 409);
  // Nor can the old token, which would bring back unsigned commands.
  const legacyKid = (lab.state.get(`u:a@example.test`) as Json).kid;
  const legacy = await lab.fleet.fetch(
    new Request("https://fleet/claim-device", { method: "POST", body: JSON.stringify({ id: "server-1", userId: USER, name: "x", os: "linux", online: true, kid: legacyKid, connectionId: crypto.randomUUID() }) }),
  );
  assert.equal(legacy.status, 409);
  assert.ok(first);

  // A machine's login opens nothing for operators, and an operator's no machine.
  const ticket = `Fleet-2 ${await first.login()}`;
  for (const path of ["/v1/list_computers", "/v1/sealed", "/v1/trust/revocations", "/v1/hub_token", "/v1/run"]) {
    assert.equal((await lab.post(path, { device_id: "server-1" }, ticket)).status, 403, path);
  }
  assert.equal((await lab.post("/v1/sealed", {}, await lab.legacy())).status, 403);

  // An account shows one owner key; another account cannot show the same.
  const link = { root_key: b64(evilRoot!.publicKey.bytes), at, sig: b64(signLogin(evilRoot!, evilRoot!.fingerprint, ORIGIN, at)) };
  assert.equal((await lab.post("/v1/trust/root", link, await lab.legacy())).status, 409);
  const stolen = { ...link, root_key: store.data.root_key, replace: true };
  assert.equal((await lab.post("/v1/trust/root", stolen, await lab.legacy())).status, 403);
});

test("the relay keeps answers apart and in bounds", async () => {
  const relay = new SealedRelay();
  const id = "a".repeat(20);
  const read = async (response: Response) => ({ status: response.status, ...((await response.json()) as Json) });
  const sent = read(await relay.send({ id, box: "x", operator: "me", wait_ms: 0 }, async () => true));
  assert.deepEqual(await sent, { status: 200, parts: [] });
  assert.equal((await relay.send({ id, box: "x", operator: "me" }, async () => true)).status, 409);
  relay.receive(id, "sealed_part", { box: "one" });
  relay.receive(id, "sealed_part", { box: "two" });
  relay.receive("unknown", "sealed_part", { box: "lost" });
  assert.equal((await relay.collect({ id, from: 0, wait_ms: 0, operator: "you" })).status, 404);
  assert.deepEqual((await read(await relay.collect({ id, from: 1, wait_ms: 0, operator: "me" }))).parts, ["two"]);
  assert.equal(relay.held, 3);
  const waiting = relay.collect({ id, from: 2, wait_ms: 5_000, operator: "me" });
  relay.receive(id, "sealed_error", { error: "no" });
  assert.equal((await read(await waiting)).error, "no");
  relay.sweep(Date.now() + 600_000);
  assert.equal(relay.boxes.size, 0);
  assert.equal(relay.held, 0);
  const offline = await relay.send({ id, box: "x", operator: "me" }, async () => false);
  assert.equal(offline.status, 409);
  assert.equal(relay.boxes.size, 0);
});

test("the codes and commands that people type", () => {
  assert.match(joinCode(new Uint8Array(32).fill(255)), /^(ZZZZ-){3}ZZZZ$/);
  const readme = readFileSync(new URL("../fleet-tool/README.md", import.meta.url), "utf8");
  for (const command of KEY_COMMANDS) assert.match(readme, new RegExp(`fleet-tool ${command}\\b`));
  // The program that holds the keys must not come from the hub.
  const url = `releases/download/v${FLEET_VERSION}/fleet-tool-${FLEET_VERSION}.tgz`;
  for (const file of ["../fleet-tool/README.md", "public/index.html", "../../src/lib/fleet/tool-package.ts"]) {
    const text = readFileSync(new URL(file, import.meta.url), "utf8");
    assert.ok(text.includes(url), file);
    assert.doesNotMatch(text, /npx -y https:\/\/fleet\.ginfo\.cc/);
  }
});

async function makeLab() {
  const state = fakeState();
  const devices = new Map<string, { object: DeviceDO; sockets: any[] }>();
  const wire: string[] = [];
  const roots = new Map<string, Root>();
  const lists = new Map<string, Buffer>();
  const env = {
    HUB_ORIGIN: ORIGIN,
    FLEET: { idFromName: (id: string) => id, get: () => fleet },
    DEVICE: {
      idFromName: (id: string) => id,
      get: (id: string) => ({ fetch: (request: Request) => device(id).object.fetch(request) }),
    },
  } as any;
  const fleet: FleetDO = new FleetDO(state as any, env);
  function device(id: string) {
    let entry = devices.get(id);
    if (!entry) {
      const sockets: any[] = [];
      const own = fakeState();
      const object = new DeviceDO(
        { ...own, storage: own.storage, setWebSocketAutoResponse() {}, getWebSockets: () => sockets } as any,
        env,
      );
      devices.set(id, (entry = { object, sockets }));
    }
    return entry;
  }
  await state.storage.put(`id:${USER}`, "a@example.test");
  await state.storage.put("u:a@example.test", { id: USER, email: "a@example.test" });
  const issued = await fleet.fetch(
    new Request(`https://fleet/token-issue?user=${USER}&aud=${encodeURIComponent(ORIGIN)}`, { method: "POST" }),
  );
  const { token: main } = (await issued.json()) as { token: string };

  const fetchHub = async (input: string, init?: RequestInit) => {
    if (typeof init?.body === "string" && input.includes("/v1/sealed")) wire.push(init.body);
    return fleetWorker.fetch(new Request(input, init), env);
  };
  const post = (path: string, body: Json, authorization?: string) =>
    fetchHub(`${ORIGIN}${path}`, {
      method: "POST",
      headers: authorization ? { authorization } : {},
      body: JSON.stringify(body),
    });
  const tool = async (store: any, command: string, args: string[], { answers = [] as string[] } = {}) => {
    const lines: string[] = [];
    let words: string[] = [];
    await runKeyCommand(command, args, {
      store,
      url: ORIGIN,
      token: main,
      fetch: fetchHub,
      print: (line: string) => lines.push(line),
      person: () => ({
        close() {},
        ask: async (question: string) => {
          if (answers.length) return answers.shift()!;
          words = [...lines.join("\n").matchAll(/\d+\. ([a-z]+)/g)].map((match) => match[1]!);
          return words[Number(question.match(/\d+/)![0]) - 1]!;
        },
      }),
    });
    return Object.assign(lines, { words });
  };

  return {
    state,
    fleet,
    wire,
    fetch: fetchHub,
    post,
    tool,
    teach: (id: string, list: Uint8Array) => {
      roots.get(id)!.updateRevocations(list);
      lists.set(id, Buffer.from(list));
    },
    legacy: () => highSecAuthorization(main, ORIGIN, fetchHub as typeof fetch) as Promise<string>,
    init: async () => {
      const store = newStore();
      return { store, words: (await tool(store, "init", [])).words };
    },
    /** A machine as the agent implements it, without the parts tested in Go. */
    machine: async (id: string, token: string, { claim = true } = {}) => {
      const { enrolSeed, root: pin } = parseMachineToken(token);
      const enrol = new Identity(enrolSeed);
      const query = new URLSearchParams({ root: toBase64url(pin), key: toBase64url(enrol.fingerprint) });
      const known = (await (await fetchHub(`${ORIGIN}/v1/trust/cert?${query}`)).json()) as Json;
      const root = new Root(pin, unb64(known.root_key));
      roots.set(id, root);
      const identity = new Identity(newSeed());
      const certs = {
        enrol_cert: known.cert,
        device_cert: b64(issueDevice(enrol, identity, id, Date.now())),
      };
      const connectionId = crypto.randomUUID();
      const self = {
        closed: false,
        login: async () => {
          const at = Date.now();
          const body = { role: "device", root: toBase64url(pin), ...certs, at, sig: b64(signLogin(identity, pin, ORIGIN, at)) };
          const response = await post("/v1/trust/login", body);
          const reply = (await response.json()) as Json;
          if (!response.ok) throw new Error(reply.error);
          return reply.ticket as string;
        },
        claim: async () => {
          const resolved = (await (
            await fleet.fetch(
              new Request("https://fleet/resolve-ticket", { method: "POST", body: JSON.stringify({ ticket: await self.login() }) }),
            )
          ).json()) as Json;
          assert.equal(resolved.deviceId, id);
          const row = { id, userId: USER, name: id, os: "linux", online: true, kid: resolved.kid, connectionId };
          const response = await fleet.fetch(new Request("https://fleet/claim-device", { method: "POST", body: JSON.stringify(row) }));
          if (response.ok) {
            const entry = device(id);
            const socket = {
              readyState: 1,
              close() {
                self.closed = true;
                this.readyState = 3;
                entry.sockets.splice(entry.sockets.indexOf(this), 1);
              },
              deserializeAttachment: () => ({ deviceId: id, userId: USER, kid: resolved.kid, connectionId }),
              serializeAttachment() {},
              send(text: string) {
                wire.push(text);
                const message = JSON.parse(text) as Json;
                if (message.type === "revocations") {
                  try {
                    root.updateRevocations(unb64(message.body.list));
                    lists.set(id, unb64(message.body.list));
                  } catch {
                    // It has a newer one.
                  }
                  return;
                }
                if (message.type !== "sealed") return;
                const say = (type: string, body: Json) =>
                  void entry.object.webSocketMessage(
                    this as any,
                    JSON.stringify({ v: 1, type, id: "1", corr: message.corr, t: Date.now(), body }),
                  );
                let opened;
                try {
                  opened = openCommand(identity, id, root, unb64(message.body.box));
                } catch (error) {
                  return say("sealed_error", { error: (error as Error).message });
                }
                const seal = opened.reply.writer(identity);
                const { type, payload } = opened.command;
                let learned: Json = { ok: true };
                if (type === "revocations" && !(lists.get(id) && payload.equals(lists.get(id)!))) {
                  try {
                    root.updateRevocations(payload);
                    lists.set(id, payload);
                  } catch {
                    learned = lists.has(id) ? { ok: false, list: b64(lists.get(id)!) } : learned;
                  }
                }
                const { body = {} } = type === "revocations" ? {} : JSON.parse(payload.toString());
                const answer =
                  type === "run"
                    ? { type: "result", body: { ok: true, exit_code: 0, stdout: `ran ${body.command}` } }
                    : type === "revocations"
                      ? { type, body: learned }
                      : { type: "desktop", body: { ok: true, image_b64: "i".repeat(400_000) } };
                const data = Buffer.from(JSON.stringify(answer));
                for (let i = 0; i < data.length; i += 96 << 10) {
                  const last = i + (96 << 10) >= data.length;
                  const part = Buffer.concat([Buffer.of(last ? 1 : 0), data.subarray(i, i + (96 << 10))]);
                  say("sealed_part", { box: b64(seal({ final: last, payload: part })) });
                }
              },
            };
            entry.sockets.push(socket);
          }
          return response;
        },
      };
      if (claim) assert.equal((await self.claim()).status, 200);
      return self;
    },
  };
}

function fakeState() {
  const values = new Map<string, unknown>();
  let alarm: number | null = null;
  const copy = <T,>(value: T): T => structuredClone(value);
  const storage: any = {
    get: async (key: string | string[]) =>
      Array.isArray(key)
        ? new Map(key.filter((item) => values.has(item)).map((item) => [item, copy(values.get(item))]))
        : copy(values.get(key)),
    put: async (key: string | Json, value?: unknown) => {
      for (const [name, item] of typeof key === "string" ? [[key, value]] : Object.entries(key)) {
        values.set(name as string, copy(item));
      }
    },
    delete: async (key: string) => values.delete(key),
    list: async ({ prefix = "", startAfter = "", limit = 1_000 } = {}) =>
      new Map(
        [...values]
          .filter(([key]) => key.startsWith(prefix) && (!startAfter || key > startAfter))
          .sort(([left], [right]) => (left < right ? -1 : 1))
          .slice(0, limit)
          .map(([key, value]) => [key, copy(value)]),
      ),
    setAlarm: async (value: number) => void (alarm = value),
    getAlarm: async () => alarm,
    deleteAlarm: async () => void (alarm = null),
    transaction: async (callback: (txn: unknown) => Promise<unknown>) => callback(storage),
  };
  return { storage, waitUntil() {}, get: (key: string) => values.get(key), entries: () => values.entries() };
}

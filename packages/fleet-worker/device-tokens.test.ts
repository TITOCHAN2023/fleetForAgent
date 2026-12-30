import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";

import {
  DEVICE_TOKEN_CODE,
  DEVICE_TOKEN_LIMIT,
  parseDeviceTokenRequest,
} from "./src/device-tokens.mjs";
import fleetWorker, { DeviceDO, FleetDO } from "./src/index.ts";
import { PeerSessionDO, type PeerSessionRecord } from "./src/peer-session.ts";
import { DESKTOP_PATHS } from "./src/presence.mjs";
import {
  highSecAuthorization,
  verifyFleetStatement,
  verifyTokenV1,
} from "./src/tokenv1.mjs";

const ORIGIN = "https://fleet.example";
const USER = "account-a";
const DAY_MS = 86_400_000;
const SID = "123e4567-e89b-42d3-a456-426614174000";

type Json = Record<string, unknown>;
type Kick = {
  devices: string[];
  revocation: {
    kid: string;
    only?: boolean;
    statement: { payload: string; sig: string };
    derived?: Array<{ kid: string; statement: { payload: string; sig: string } }>;
  };
};

test("a machine token is refused by every route except the ones a machine needs", async () => {
  const hub = await makeHub();
  const { token } = await hub.derive({ label: "nas" });
  const source = await readFile(new URL("./src/index.ts", import.meta.url), "utf8");
  // Read the routes from the source, so a route added later is covered too.
  const found = [...source.matchAll(/"(\/v1\/[a-z0-9_/-]+)"/g)].map((match) => match[1]!);
  const paths = new Set([...found, ...DESKTOP_PATHS, "/v1/plugin-peer-session/create"]);
  assert.ok(paths.size > 30, "route extraction broke");

  // No token is read by these, so a machine token gains nothing there.
  const anonymous = new Set([
    "/v1/health",
    "/v1/challenge",
    "/v1/register",
    "/v1/login",
    "/v1/logout",
    "/v1/trust/cert",
    "/v1/trust/login",
    "/v1/trust/request",
  ]);
  const calls: Array<[string, string]> = [];
  for (const path of paths) {
    if (anonymous.has(path) || path.startsWith("/v1/oauth") || path === "/v1/device") continue;
    for (const method of ["GET", "POST", "DELETE"]) calls.push([method, path]);
  }
  // In turn: the hub keeps at most 64 unused challenges per key.
  for (const [method, path] of calls) {
    const response = await hub.call(path, { method, token, body: "{}" });
    // Ops accepts the admin's website session only and ignores tokens.
    const allowed = path.startsWith("/v1/ops/") ? [401, 403, 404, 405] : [403];
    assert.ok(allowed.includes(response.status), `${method} ${path} gave ${response.status}`);
    if (!path.startsWith("/v1/ops/")) {
      assert.equal(((await response.json()) as Json).code, DEVICE_TOKEN_CODE, path);
    }
  }

  for (const path of ["/mcp", "/mcp/sse"]) {
    const response = await fleetWorker.fetch(
      new Request(`${ORIGIN}${path}`, {
        method: "POST",
        headers: { authorization: `Bearer ${token}` },
        body: "{}",
      }),
      hub.env,
    );
    assert.equal(response.status, 403, path);
    assert.equal(((await response.json()) as Json).code, DEVICE_TOKEN_CODE);
  }
  assert.deepEqual(hub.touched, [], "no device, room or MCP object may be reached");

  const device = await hub.call("/v1/device", { token, headers: { "x-device-id": "nas" } });
  assert.equal(device.status, 200);
  assert.deepEqual(hub.touched, ["DEVICE:nas"]);
  const plugin = await hub.call("/v1/plugin-artifact/none/1.0.0/linux/amd64", { token });
  assert.notEqual(plugin.status, 403);
  assert.notEqual(plugin.status, 401);
});

test("the main token keeps full access", async () => {
  const hub = await makeHub();
  const list = await hub.call("/v1/list_computers", {
    method: "POST",
    token: hub.main,
    body: "{}",
  });
  assert.equal(list.status, 200);
  const device = await hub.call("/v1/device", {
    token: hub.main,
    headers: { "x-device-id": "mac" },
  });
  assert.equal(device.status, 200);
});

test("only the signed-in website derives tokens, and the secret is returned once", async () => {
  const hub = await makeHub();
  const path = "/v1/hub_tokens/device";
  const byToken = await hub.call(path, { method: "POST", token: hub.main, body: "{}" });
  assert.equal(byToken.status, 403);
  assert.equal((await hub.call(path, { method: "POST", body: "{}" })).status, 401);

  const created = await hub.call(path, {
    method: "POST",
    cookie: true,
    body: JSON.stringify({ label: " office\u0000 NAS ", expires_in_days: 30 }),
  });
  assert.equal(created.status, 200);
  const value = (await created.json()) as Json;
  assert.equal(value.label, "office NAS");
  assert.match(String(value.prefix), /^flt_1\.d-[0-9a-f]{8}$/);
  assert.equal((await verifyTokenV1(String(value.token))).kid, value.id);

  const listed = await (await hub.call(path, { cookie: true })).text();
  assert.match(listed, /office NAS/);
  const row = hub.state.value<{ priv: string; tokenHash: string }>(`dkey:${value.id}`)!;
  for (const secret of [String(value.token), row.priv, row.tokenHash]) {
    assert.equal(listed.includes(secret), false);
  }
});

test("derive requests are validated and limited", async () => {
  const now = 1_000;
  assert.deepEqual(parseDeviceTokenRequest({}, now), {
    ok: true,
    label: "",
    expiresAt: 0,
    replaceDevices: [],
  });
  const month = parseDeviceTokenRequest({ expires_in_days: 30 }, now);
  assert.equal(month.ok && month.expiresAt, now + 30 * DAY_MS);
  for (const bad of [
    { expires_in_days: -1 },
    { expires_in_days: 1.5 },
    { expires_in_days: "30" },
    { expires_in_days: 366 },
    { label: "x".repeat(65) },
    { replace_devices: "nas" },
    { replace_devices: [""] },
  ]) {
    assert.equal(parseDeviceTokenRequest(bad, now).ok, false, JSON.stringify(bad));
  }

  const hub = await makeHub();
  const first = await hub.derive({});
  const row = hub.state.value<Json>(`dkey:${first.id}`)!;
  const kids = Array.from({ length: DEVICE_TOKEN_LIMIT }, (_, index) => `d-${index}`);
  for (const kid of kids) await hub.state.storage.put(`dkey:${kid}`, { ...row, kid });
  await hub.state.storage.put(`dkeys:${USER}`, kids);
  assert.equal((await hub.deriveResponse({})).status, 409);
});

test("a machine token cannot take over another machine", async () => {
  const hub = await makeHub();
  const a = await hub.derive({ label: "a" });
  const b = await hub.derive({ label: "b" });
  assert.equal((await hub.claim("mac", hub.mainKid)).status, 200);
  assert.equal((await hub.claim("nas", a.id)).status, 200);
  assert.equal((await hub.claim("nas", a.id)).status, 200, "the same machine reconnects");

  for (const id of ["mac", "nas"]) {
    const stolen = await hub.claim(id, b.id);
    assert.equal(stolen.status, 409);
    assert.equal(((await stolen.json()) as Json).code, "DEVICE_BOUND");
  }
  assert.equal(hub.state.value<Json>("d:nas")?.kid, a.id);
  const refused = async () => {
    const response = await hub.fleetCall(`/device-tokens?user=${USER}`);
    const { tokens } = (await response.json()) as { tokens: Json[] };
    return tokens.find((item) => item.id === b.id)?.refused;
  };
  assert.equal(await refused(), "nas", "the owner can see which machine was refused");
  assert.equal((await hub.claim("pi", b.id)).status, 200);
  assert.equal(await refused(), "", "a successful connection clears it");

  // Rows written before this feature carry no key and stay protected.
  await hub.state.storage.put("d:old", { id: "old", userId: USER, online: false });
  assert.equal((await hub.claim("old", b.id)).status, 409);

  assert.equal((await hub.claim("nas", hub.mainKid)).status, 200, "the main token takes it back");
  assert.equal((await hub.claim("nas", a.id)).status, 409);
});

test("a machine moves to its own token once, by explicit choice", async () => {
  const hub = await makeHub();
  await hub.claim("mac", hub.mainKid);
  const moved = await hub.derive({ replace_devices: ["mac"] });
  assert.equal((await hub.claim("mac", moved.id)).status, 200);
  assert.equal((await hub.claim("mac", hub.mainKid)).status, 200);
  assert.equal((await hub.claim("mac", moved.id)).status, 409, "the permission is used up");
});

test("revoking one token disconnects only its machines and frees the id", async () => {
  const hub = await makeHub();
  const a = await hub.derive({ label: "a" });
  const b = await hub.derive({ label: "b" });
  await hub.claim("nas", a.id);
  await hub.claim("pi", b.id);
  const response = await hub.call(`/v1/hub_tokens/device/${a.id}`, {
    method: "DELETE",
    cookie: true,
  });
  assert.equal(response.status, 200);
  assert.equal(hub.kicks.length, 1);
  assert.deepEqual(hub.kicks[0]!.devices, ["nas"]);
  assert.equal(hub.kicks[0]!.revocation.only, true);
  // Released agents only accept this notice under their own key and this reason.
  const claims = await verifyTokenV1(a.token);
  const notice = await verifyFleetStatement({
    publicSpkiB64: claims.pub,
    ...hub.kicks[0]!.revocation.statement,
  });
  assert.equal(notice?.kid, a.id);
  assert.equal(notice?.reason, "token_reset");

  assert.equal((await hub.claim("nas", a.id)).status, 401);
  assert.equal((await hub.touch("nas", a.id)).status, 401);
  await assert.rejects(hub.authorize(a.token), /HIGH_SEC/);
  await hub.authorize(b.token);
  const c = await hub.derive({ label: "c" });
  assert.equal((await hub.claim("nas", c.id)).status, 200);
});

test("a failed disconnect leaves the token dead, listed and retryable", async () => {
  const hub = await makeHub();
  const a = await hub.derive({ label: "a" });
  await hub.claim("nas", a.id);
  hub.failKicks = true;
  const path = `/device-token-revoke?user=${USER}&kid=${a.id}`;
  await assert.rejects(hub.fleetCall(path, { method: "POST" }));
  assert.equal((await hub.claim("nas", a.id)).status, 401);
  const { tokens } = (await (await hub.fleetCall(`/device-tokens?user=${USER}`)).json()) as {
    tokens: Json[];
  };
  assert.equal(tokens[0]!.revoking, true);
  hub.failKicks = false;
  assert.equal((await hub.fleetCall(path, { method: "POST" })).status, 200);
  assert.equal(hub.state.value(`dkey:${a.id}`), undefined);
});

test("revoke all removes every machine token and keeps the main one", async () => {
  const hub = await makeHub();
  const a = await hub.derive({});
  const b = await hub.derive({ expires_in_days: 90 });
  const response = await hub.call("/v1/hub_tokens/device", { method: "DELETE", cookie: true });
  assert.deepEqual(await response.json(), { ok: true, revoked: 2 });
  for (const { token } of [a, b]) await assert.rejects(hub.authorize(token), /HIGH_SEC/);
  await hub.authorize(hub.main);
  assert.deepEqual(
    hub.state.keys().filter((key) => key.startsWith("dkey:") || key.startsWith("dexp:")),
    [],
  );
});

test("resetting the main token revokes every derived token", async () => {
  const hub = await makeHub();
  const a = await hub.derive({});
  await hub.claim("nas", a.id);
  hub.failKicks = true;
  await assert.rejects(hub.reset());
  assert.equal((await hub.claim("nas", a.id)).status, 401, "dead even while the reset is stuck");
  hub.failKicks = false;
  hub.kicks.length = 0;

  await hub.reset();
  const { revocation } = hub.kicks[0]!;
  assert.deepEqual(
    revocation.derived?.map((item) => item.kid),
    [a.id],
  );
  const claims = await verifyTokenV1(a.token);
  const notice = await verifyFleetStatement({
    publicSpkiB64: claims.pub,
    ...revocation.derived![0]!.statement,
  });
  assert.equal(notice?.kid, a.id);
  await assert.rejects(hub.authorize(a.token), /HIGH_SEC/);
  assert.equal(hub.state.value(`dkey:${a.id}`), undefined);
  const next = await hub.derive({});
  assert.equal((await hub.claim("nas", next.id)).status, 200, "the machine can be paired again");
});

test("a derived row left behind under an older main key stays dead", async () => {
  const hub = await makeHub();
  const a = await hub.derive({});
  const row = hub.state.value(`dkey:${a.id}`);
  await hub.reset();
  await hub.state.storage.put(`dkey:${a.id}`, row);
  assert.equal((await hub.claim("nas", a.id)).status, 401);
});

test("an expired token stops working and its machine is disconnected", async () => {
  const hub = await makeHub();
  const a = await hub.derive({ expires_in_days: 30 });
  const forever = await hub.derive({});
  await hub.claim("nas", a.id);
  const realNow = Date.now;
  try {
    const at = realNow() + 30 * DAY_MS + 1_000;
    Date.now = () => at;
    assert.equal((await hub.touch("nas", a.id)).status, 401);
    hub.failKicks = true;
    await hub.fleet.alarm();
    assert.equal(hub.state.alarm(), at + 60_000, "a failed disconnect is retried soon");
    hub.failKicks = false;
    await hub.fleet.alarm();
    assert.deepEqual(hub.kicks.at(-1)!.devices, ["nas"]);
    assert.equal(hub.state.value(`dkey:${a.id}`), undefined);
    assert.equal((await hub.claim("pi", forever.id)).status, 200);
  } finally {
    Date.now = realNow;
  }
});

test("a banned account's machine tokens are refused", async () => {
  const hub = await makeHub();
  const a = await hub.derive({});
  await hub.fleet.setUserBanned(USER, true);
  assert.equal((await hub.claim("nas", a.id)).status, 403);
  await assert.rejects(hub.authorize(a.token), /banned/);
});

test("DeviceDO sends each socket the notice for its own key and spares other keys", async () => {
  const kick = async (kid: string, body: Json) => {
    const log: string[] = [];
    const socket = {
      deserializeAttachment: () => ({ kid }),
      send: (raw: string) => log.push(String(JSON.parse(raw).body.kid)),
      close: () => log.push("closed"),
    } as unknown as WebSocket;
    const device = makeDevice([socket], {});
    await device.fetch(
      new Request("https://device/kick", { method: "POST", body: JSON.stringify(body) }),
    );
    return log;
  };
  const statement = { payload: "p", sig: "s" };
  const reset = { kid: "main", statement, derived: [{ kid: "d-a", statement }] };
  assert.deepEqual(await kick("main", reset), ["main", "closed"]);
  assert.deepEqual(await kick("d-a", reset), ["d-a", "closed"]);
  assert.deepEqual(await kick("d-a", { kid: "d-a", statement, only: true }), ["d-a", "closed"]);
  assert.deepEqual(await kick("main", { kid: "d-a", statement, only: true }), []);
});

test("direct RTC works between the main token and a machine token", async () => {
  const hub = await makeHub();
  const a = await hub.derive({});
  const sent: Array<{ type: string; body: Json }> = [];
  const attachment = { userId: USER, kid: a.id, deviceId: "nas", caps: ["rtc_v1"] };
  const socket = {
    deserializeAttachment: () => attachment,
    send: (raw: string) => sent.push(JSON.parse(raw)),
  } as unknown as WebSocket;
  const device = makeDevice([socket], hub.env);
  const owner = { sid: SID, user_id: USER, kid: hub.mainKid, operator_id: "operator-a" };
  const post = (path: string, body: Json) =>
    device.fetch(
      new Request(`https://device${path}`, { method: "POST", body: JSON.stringify(body) }),
    );
  const offered = await post("/rtc-offer", { ...owner, offer: sdp("a"), device_id: "nas" });
  assert.equal(offered.status, 200);
  await device.webSocketMessage(
    socket,
    JSON.stringify({ v: 1, type: "rtc_answer", body: { sid: SID, answer: sdp("b") } }),
  );
  const session = (await (await post("/rtc-session", owner)).json()) as Json;
  assert.equal(session.status, "ready");
  const pushed = sent.find((item) => item.type === "rtc_ticket")!;
  const forTool = await verifyWith(hub.main, session.statement);
  const forMachine = await verifyWith(a.token, pushed.body.statement);
  assert.equal(forTool?.kid, hub.mainKid);
  assert.equal(forMachine?.kid, a.id);
  assert.deepEqual({ ...forTool, kid: "" }, { ...forMachine, kid: "" });
});

test("each side of a peer session gets a ticket under its own key", async () => {
  const hub = await makeHub();
  const a = await hub.derive({});
  const endpoint = (kind: string, id: string, role: string) => ({
    kind,
    id,
    role,
    pluginId: "p",
    pluginVersion: "1",
    action: "x",
    sessionBindingHash: "a".repeat(64),
    roundBindingHash: "b".repeat(64),
  });
  const record = {
    sessionId: SID,
    userId: USER,
    kid: hub.mainKid,
    endpointKids: { target: a.id },
    operatorId: "operator-a",
    protocol: { id: "p", abi: "fleet.plugin.peer.v1", transport: "direct_ordered" },
    capabilityDigest: "c",
    endpoints: {
      source: endpoint("tool", "operator-a", "source"),
      target: endpoint("device", "nas", "target"),
    },
    signalSides: { initiator: "source", responder: "target" },
    round: { id: SID, state: "answered", offerFp: "a", answerFp: "b" },
    expiresAt: Date.now() + DAY_MS,
  } as unknown as PeerSessionRecord;
  const response = await hub.fleetCall("/peer-session-ticket", {
    method: "POST",
    body: JSON.stringify({ record }),
  });
  assert.equal(response.status, 200);
  const { statements } = (await response.json()) as { statements: Record<string, unknown> };
  assert.equal((await verifyWith(hub.main, statements.source))?.kid, hub.mainKid);
  assert.equal((await verifyWith(a.token, statements.target))?.kid, a.id);
});

test("a peer session answers a machine only under the key it was opened with", async () => {
  const state = fakeState();
  const pushes: Json[] = [];
  const control = new PeerSessionDO(
    state as unknown as DurableObjectState,
    {
      DEVICE: {
        idFromName: (id: string) => id,
        get: () => ({
          fetch: async (request: Request) => {
            pushes.push((await request.json()) as Json);
            return Response.json({ ok: true });
          },
        }),
      },
    } as unknown as ConstructorParameters<typeof PeerSessionDO>[1],
  );
  const send = (path: string, kind: string, id: string, kid: string, body: Json) =>
    control.fetch(
      new Request(`https://peer-session${path}`, {
        method: "POST",
        headers: {
          "x-fleet-user": USER,
          "x-fleet-kid": kid,
          "x-peer-caller-kind": kind,
          "x-peer-caller-id": id,
        },
        body: JSON.stringify(body),
      }),
    );
  const endpoint = (kind: string, id: string, role: string) => ({
    kind,
    id,
    name: id,
    plugin_id: "p",
    plugin_version: "1",
    action: "x",
    role,
    input: {},
  });
  const created = await send("/create", "tool", "operator-a", "main", {
    session_id: SID,
    user_id: USER,
    kid: "main",
    operator_id: "operator-a",
    coordinator: { kind: "tool", id: "operator-a", name: "Fleet Tool" },
    protocol: {
      id: "p",
      abi: "fleet.plugin.peer.v1",
      transport: "direct_ordered",
      approval: "both_once",
    },
    initiator: "source",
    source: endpoint("tool", "operator-a", "source"),
    target: endpoint("device", "nas", "target"),
    endpoint_kids: { target: "d-a" },
  });
  assert.equal(created.status, 201, await created.clone().text());
  assert.equal(pushes[0]!.kid, "d-a");
  const ack = { delivery_id: String(pushes[0]!.delivery_id) };
  assert.equal((await send("/delivery/ack", "device", "nas", "main", ack)).status, 404);
  assert.equal((await send("/delivery/ack", "device", "nas", "d-b", ack)).status, 404);
  assert.equal((await send("/delivery/ack", "tool", "operator-a", "d-a", ack)).status, 404);
  assert.equal((await send("/delivery/ack", "device", "nas", "d-a", ack)).status, 200);
});

// ---- helpers

async function verifyWith(token: string, statement: unknown) {
  const { pub } = await verifyTokenV1(token);
  return verifyFleetStatement({
    publicSpkiB64: pub,
    ...(statement as { payload: string; sig: string }),
  });
}

function sdp(hex: string) {
  const fingerprint = Array.from({ length: 32 }, () => hex.repeat(2)).join(":").toUpperCase();
  return `v=0\r\na=fingerprint:sha-256 ${fingerprint}\r\nm=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\n`;
}

function makeDevice(sockets: WebSocket[], env: unknown) {
  Reflect.set(globalThis, "WebSocketRequestResponsePair", class {});
  return new DeviceDO(
    {
      storage: fakeState().storage,
      setWebSocketAutoResponse() {},
      getWebSockets: () => sockets,
    } as unknown as DurableObjectState,
    env as ConstructorParameters<typeof DeviceDO>[1],
  );
}

async function makeHub() {
  const state = fakeState();
  const kicks: Kick[] = [];
  const touched: string[] = [];
  const recorder = (name: string) => ({
    idFromName: (id: string) => id,
    get: (id: string) => ({
      fetch: async () => {
        touched.push(`${name}:${id}`);
        return Response.json({ ok: true });
      },
    }),
  });
  const hub = { failKicks: false };
  const env = {
    HUB_ORIGIN: ORIGIN,
    FLEET: { idFromName: (id: string) => id, get: () => fleet },
    DEVICE: recorder("DEVICE"),
    MCP: recorder("MCP"),
    ROOM_RELAY: recorder("ROOM_RELAY"),
    PEER_SESSION: recorder("PEER_SESSION"),
    REVOCATION: {
      idFromName: (id: string) => id,
      get: () => ({
        fetch: async (request: Request) => {
          if (hub.failKicks) return Response.json({ error: "offline" }, { status: 500 });
          kicks.push((await request.json()) as Kick);
          return Response.json({ ok: true });
        },
      }),
    },
  } as unknown as Parameters<typeof fleetWorker.fetch>[1];
  const fleet: FleetDO = new FleetDO(state as unknown as DurableObjectState, env);

  await state.storage.put(`id:${USER}`, "a@example.test");
  await state.storage.put("u:a@example.test", { id: USER, email: "a@example.test" });
  const now = Date.now();
  await state.storage.put("sess:cookie", { userId: USER, issuedAt: now, lastSeenAt: now });

  const fleetCall = (path: string, init?: RequestInit) =>
    fleet.fetch(new Request(`https://fleet${path}`, init));
  const reset = async () => {
    const response = await fleetCall(
      `/token-issue?user=${USER}&aud=${encodeURIComponent(ORIGIN)}`,
      { method: "POST" },
    );
    return ((await response.json()) as { token: string }).token;
  };
  const authorize = (token: string) =>
    highSecAuthorization(token, ORIGIN, ((url: string) =>
      fleetWorker.fetch(new Request(url), env)) as unknown as typeof fetch);
  const call = async (
    path: string,
    options: {
      method?: string;
      token?: string;
      cookie?: boolean;
      body?: string;
      headers?: Record<string, string>;
    } = {},
  ) => {
    const method = options.method ?? "GET";
    const headers = new Headers(options.headers);
    if (options.token) headers.set("authorization", await authorize(options.token));
    if (options.cookie) {
      headers.set("cookie", "fleet_session=cookie");
      headers.set("origin", ORIGIN);
    }
    const body = method === "GET" ? undefined : options.body;
    return fleetWorker.fetch(new Request(`${ORIGIN}${path}`, { method, headers, body }), env);
  };
  const deriveResponse = (body: Json) =>
    call("/v1/hub_tokens/device", { method: "POST", cookie: true, body: JSON.stringify(body) });
  const presence = (path: string, id: string, kid: string) =>
    fleetCall(path, {
      method: "POST",
      body: JSON.stringify({
        id,
        userId: USER,
        name: id,
        os: "linux",
        online: true,
        kid,
        connectionId: SID,
      }),
    });
  const main = await reset();
  kicks.length = 0;
  return Object.assign(hub, {
    state,
    env,
    fleet,
    kicks,
    touched,
    main,
    mainKid: (await verifyTokenV1(main)).kid,
    call,
    fleetCall,
    reset,
    authorize,
    deriveResponse,
    derive: async (body: Json) =>
      (await (await deriveResponse(body)).json()) as { token: string; id: string },
    claim: (id: string, kid: string) => presence("/claim-device", id, kid),
    touch: (id: string, kid: string) => presence("/touch-device", id, kid),
  });
}

function fakeState() {
  const values = new Map<string, unknown>();
  let alarm: number | null = null;
  const copy = <T>(value: T): T => structuredClone(value);
  const storage = {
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
    setAlarm: async (value: number) => {
      alarm = value;
    },
    getAlarm: async () => alarm,
    deleteAlarm: async () => {
      alarm = null;
    },
    transaction: async <T>(callback: (txn: unknown) => Promise<T>) => callback(storage),
  };
  return {
    storage,
    waitUntil() {},
    value: <T>(key: string) => values.get(key) as T | undefined,
    keys: () => [...values.keys()],
    alarm: () => alarm,
  };
}

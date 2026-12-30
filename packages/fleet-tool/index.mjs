#!/usr/bin/env node
/**
 * Operator tool. With keys from `init` or `join`, commands are signed here and
 * the hub cannot read or make them. FLEET_TOKEN is for machines that still use
 * the old hub token.
 *
 *   FLEET_URL=https://your.app node index.mjs init
 *   FLEET_URL=https://your.app FLEET_TOKEN=flt_1... node index.mjs list
 *   FLEET_URL=... FLEET_TOKEN=... node index.mjs run <device_id> 'uname -a'
 *   node index.mjs --dev list
 *
 * No extra args → MCP stdio (Cursor / other agents). `--dev` sets FLEET_DEV=1.
 */
import { TOKEN_PREFIX } from "./trust.mjs";
import { homedir } from "node:os";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import {
  applyCliDevFlag,
  createCliRpc,
  createOperator,
  FLEET_VERSION,
  fleetResultMeta,
  fleetHubHeaders,
  formatMcpText,
  isFleetDev,
  isDeviceTransportPath,
  MCP_INSTRUCTIONS,
  measureHubFetch,
  newOperatorFingerprint,
  officialPlugin,
  wrapTransportRpc,
} from "./operator.mjs";
import { createRtcManager } from "./rtc.mjs";
import { createFileTransferManager } from "./file-transfer-rtc.mjs";
import { startAndWaitFileTransfer } from "./file-transfer-cli.mjs";
import { createPortForwarder } from "./port-forward.mjs";
import { McpStdioCallManager } from "./mcp-protocol.mjs";
import { openRecovery } from "./recovery.mjs";
import { createRoomTools } from "./room-client.mjs";
import { KeyStore } from "./keystore.mjs";
import { createSignedClient } from "./signed-client.mjs";
import {
  highSecAuthorization,
  verifyFleetStatement,
  verifyTokenV1,
} from "../fleet-worker/src/tokenv1.mjs";

function loadDotEnv(path) {
  try {
    for (const line of readFileSync(path, "utf8").split("\n")) {
      const s = line.trim();
      if (!s || s.startsWith("#")) continue;
      const i = s.indexOf("=");
      if (i < 1) continue;
      const k = s.slice(0, i).trim();
      let v = s.slice(i + 1).trim();
      if ((v.startsWith('"') && v.endsWith('"')) || (v.startsWith("'") && v.endsWith("'"))) v = v.slice(1, -1);
      if (process.env[k] == null || process.env[k] === "") process.env[k] = v;
    }
  } catch {
    /* optional */
  }
}

function loadAgentConfigFallback(path) {
  try {
    const cfg = JSON.parse(readFileSync(path, "utf8"));
    const hub = typeof cfg?.hubInput === "string" ? cfg.hubInput.trim() : "";
    const tok = typeof cfg?.hubToken === "string" ? cfg.hubToken.trim() : "";
    if (hub && (process.env.FLEET_URL == null || process.env.FLEET_URL === "")) {
      process.env.FLEET_URL = hub.includes("://") ? hub : `https://${hub}`;
    }
    if (tok && !tok.startsWith(TOKEN_PREFIX) && (process.env.FLEET_TOKEN == null || process.env.FLEET_TOKEN === "")) {
      process.env.FLEET_TOKEN = tok;
    }
  } catch {
    /* optional */
  }
}

loadDotEnv(join(homedir(), ".fleet", "mcp.env"));
loadAgentConfigFallback(join(process.env.FLEET_HOME || join(homedir(), ".fleet-agent"), "config.json"));

const url = (process.env.FLEET_URL || "").replace(/\/$/, "");
const keys = new KeyStore();
const token = process.env.FLEET_TOKEN || "";
const argv = applyCliDevFlag(process.argv.slice(2), process.env);
// Checkpoints belong to stdio MCP, not an unrelated CLI invocation that
// happens to inherit the same environment.
const recovery = argv.length === 0 ? openRecovery(process.env.FLEET_SESSION_PATH, { url, token }) : null;
const operatorFingerprint = recovery?.fingerprint || newOperatorFingerprint();
process.once("exit", () => recovery?.close());

const signed = keys.exists && url ? createSignedClient({ store: keys, url }) : null;
const ready = Boolean(url && (token || signed));
const SETUP = "Need FLEET_URL, and keys from `fleet-tool init` or a FLEET_TOKEN (env or ~/.fleet/mcp.env)";

async function hubHeaders({ signal, fingerprint = operatorFingerprint } = {}) {
  signal?.throwIfAborted?.();
  const authorization = await highSecAuthorization(
    token,
    url,
    (input, init = {}) => fetch(input, { ...init, signal }),
  );
  signal?.throwIfAborted?.();
  return fleetHubHeaders({ authorization, fingerprint });
}

async function rawHubRpc(path, body, { timed = false, signal, fingerprint = operatorFingerprint } = {}) {
  if (!url) throw new Error(SETUP);
  if (!token) {
    throw new Error("this machine, or this feature, still uses the old hub token, and FLEET_TOKEN is not set. To move a machine to your own key, give it a token from `fleet-tool token`.");
  }
  const payload = body ?? {};
  // Every request of the old protocol comes through here, also those of direct
  // connections, file transfers and port forwarding.
  for (const end of [payload, payload.source, payload.target]) {
    const device = end?.device_id ?? (end?.kind === "device" ? end.id : undefined);
    if (device) signed?.requireHub(String(device));
  }
  signal?.throwIfAborted?.();
  const headers = await hubHeaders({ signal, fingerprint });
  if (timed && isFleetDev(process.env)) {
    const measured = await measureHubFetch(`${url}${path}`, {
      method: "POST",
      headers: { ...headers, "X-Fleet-Dev": "1" },
      body: { ...payload, dev: true },
      signal,
    });
    if (!measured.ok) throw new Error(measured.json?.error || String(measured.status));
    return { __fleetTimed: true, json: measured.json, hop: { ...measured.hop, path } };
  }
  const res = await fetch(`${url}${path}`, {
    method: "POST",
    headers,
    body: JSON.stringify(payload),
    signal,
  });
  const json = await res.json();
  if (!res.ok) {
    const err = new Error(json.error || json.code || res.statusText);
    err.status = res.status;
    err.json = json;
    throw err;
  }
  return json;
}

/** A machine with a key of its own never gets an unsigned command, whatever the hub says. */
async function signedFirst(path, body, options, fallback) {
  const done = await signed?.tryRpc(path, body, { fingerprint: operatorFingerprint, ...options });
  return done?.handled ? done.value : fallback();
}

const cliRpc = createCliRpc((path, body, options) =>
  signedFirst(path, body, options, () => rawHubRpc(path, body, options)));

const rtcManager = createRtcManager({
  hubPost: (path, body, options) => rawHubRpc(path, body, { timed: false, ...options }),
  token,
  operatorId: operatorFingerprint,
  verifyTokenV1,
  verifyFleetStatement,
  officialPlugin,
});

const fileTransferManager = createFileTransferManager({
  hubPost: (path, body, options) => rawHubRpc(path, body, { timed: false, ...options }),
  token,
  operatorId: operatorFingerprint,
  verifyTokenV1,
  verifyFleetStatement,
  hubOrigin: url,
  authorization: async (options) => (await hubHeaders(options)).authorization,
});

async function hubRpc(path, body, { timed = false, signal } = {}) {
  signal?.throwIfAborted?.();
  return signedFirst(path, body, { signal }, async () => {
    const direct = await rtcManager.tryRpc(path, body, { signal });
    if (direct.handled) {
      return wrapTransportRpc(direct.value, isDeviceTransportPath(path) ? direct.transport || "rtc" : null);
    }
    const relayed = await rawHubRpc(path, body, { timed, signal });
    return wrapTransportRpc(relayed, isDeviceTransportPath(path) ? "ws" : null);
  });
}

const ROOM_NOTE =
  "\nFleet Room tools use this Agent identity, never account-owner authority. MCP registration alone does not make an Agent remotely callable. Room contents stay on their leader; retain requestId for uncertain writes and follow message pagination before replying against contextRev.";
const OWN_KEYS_NOTE = signed
  ? "\nThis computer signs commands with the user's own key. A machine without a key of its own is refused until the user runs the `fleet-tool legacy` command from the error; never run it for them. Direct connections, file transfer, port forwarding and Rooms do not work yet with machines that have their own key."
  : "";

if (argv.length) {
  void cli(argv).catch((err) => {
    console.error(err instanceof Error ? err.message : err);
    process.exit(1);
  });
} else {
  mcp();
}

async function cli(args) {
  const [cmd, a, ...rest] = args;
  const { KEY_COMMANDS, KEY_HELP, runKeyCommand } = await import("./keys-cli.mjs");
  if (KEY_COMMANDS.includes(cmd)) {
    await runKeyCommand(cmd, args.slice(1), { store: keys, url, token });
    return;
  }
  if (!ready && cmd !== "help") throw new Error(SETUP);
  if (cmd === "list") {
    console.log(JSON.stringify(await cliRpc("/v1/list_computers", {}), null, 2));
    return;
  }
  if (cmd === "run") {
    if (!a || rest.length === 0) throw new Error("usage: run <device_id> <command>");
    const out = await cliRpc("/v1/run", { device_id: a, command: rest.join(" ") });
    console.log(JSON.stringify(out, null, 2));
    return;
  }
  if (cmd === "result") {
    if (!a || !rest[0]) throw new Error("usage: result <device_id> <corr>");
    console.log(JSON.stringify(await cliRpc("/v1/get_result", { device_id: a, corr: rest[0] }), null, 2));
    return;
  }
  if (cmd === "screen") {
    if (!a || !rest[0]) throw new Error("usage: screen <device_id> <corr>");
    console.log(JSON.stringify(await cliRpc("/v1/read_screen", { device_id: a, corr: rest[0] }), null, 2));
    return;
  }
  if (cmd === "send-file") {
    const [deviceId, targetDirectory] = rest;
    if (!a || !deviceId || !targetDirectory) {
      throw new Error("usage: send-file <local_source_path> <target_device_id> <target_directory>");
    }
    await runFileTransferCLI({
      source: { kind: "tool", path: a },
      target: { kind: "device", device_id: deviceId, directory: targetDirectory },
    });
    return;
  }
  if (cmd === "receive-file") {
    const [sourcePath, localDirectory] = rest;
    if (!a || !sourcePath || !localDirectory) {
      throw new Error("usage: receive-file <source_device_id> <source_path> <local_directory>");
    }
    await runFileTransferCLI({
      source: { kind: "device", device_id: a, path: sourcePath },
      target: { kind: "tool", directory: localDirectory },
    });
    return;
  }
  if (cmd === "transfer-file") {
    const [sourcePath, targetDeviceId, targetDirectory] = rest;
    if (!a || !sourcePath || !targetDeviceId || !targetDirectory) {
      throw new Error("usage: transfer-file <source_device_id> <source_path> <target_device_id> <target_directory>");
    }
    await runFileTransferCLI({
      source: { kind: "device", device_id: a, path: sourcePath },
      target: { kind: "device", device_id: targetDeviceId, directory: targetDirectory },
    });
    return;
  }
  if (cmd === "transfer-status") {
    if (!a) throw new Error("usage: transfer-status <transfer_id>");
    console.log(JSON.stringify(await fileTransferManager.status(a), null, 2));
    return;
  }
  if (cmd === "transfer-cancel") {
    if (!a) throw new Error("usage: transfer-cancel <transfer_id>");
    console.log(JSON.stringify(await fileTransferManager.cancel(a), null, 2));
    return;
  }
  if (cmd === "forward-port") {
    const [remotePort, localPort] = rest;
    if (!a || !remotePort) throw new Error("usage: forward-port <device_id> <remote_port> [local_port]");
    await runPortForwardCLI({ deviceId: a, remotePort, localPort });
    return;
  }
  throw new Error(`commands: list | run | result | screen | send-file | receive-file | transfer-file | transfer-status | transfer-cancel | forward-port\nkeys:\n  ${KEY_HELP}`);
}

async function runPortForwardCLI(input) {
  const controller = new AbortController();
  const stop = () => controller.abort();
  process.once("SIGINT", stop);
  process.once("SIGTERM", stop);
  const forwarder = createPortForwarder({
    hubPost: (path, body, options) => rawHubRpc(path, body, { timed: false, ...options }),
    token,
    operatorId: operatorFingerprint,
    verifyTokenV1,
    verifyFleetStatement,
    hubOrigin: url,
    authorization: async (options) => (await hubHeaders(options)).authorization,
  });
  try {
    await forwarder.run(input, {
      signal: controller.signal,
      onEvent: (value) => process.stderr.write(`${JSON.stringify(value)}\n`),
    });
  } finally {
    process.removeListener("SIGINT", stop);
    process.removeListener("SIGTERM", stop);
    await forwarder.shutdown();
  }
}

async function runFileTransferCLI(input) {
  const controller = new AbortController();
  const interrupt = () => controller.abort();
  const terminate = () => void fileTransferManager.shutdown();
  process.once("SIGINT", interrupt);
  process.once("SIGTERM", terminate);
  try {
    let phase = "";
    const result = await startAndWaitFileTransfer(fileTransferManager, input, {
      signal: controller.signal,
      onProgress(value) {
        const next = value?.local?.phase || value?.phase || "unknown";
        if (next === phase) return;
        phase = next;
        process.stderr.write(`${JSON.stringify({ transfer_id: value?.transfer_id || value?.session_id, phase: next })}\n`);
      },
    });
    console.log(JSON.stringify(result, null, 2));
  } finally {
    process.removeListener("SIGINT", interrupt);
    process.removeListener("SIGTERM", terminate);
  }
}

function mcp() {
  const { tools, prompts, getPrompt, callTool } = createOperator({
    rpc: (path, body, options) => hubRpc(path, body, { timed: true, ...options }),
    fileTransfer: fileTransferManager,
    env: process.env,
    fingerprint: operatorFingerprint,
    state: recovery?.state,
    saveState: recovery?.save,
  });
  // Rooms still rest on the old hub token. Without one, there is nothing to offer.
  const rooms = token
    ? createRoomTools({ url, token })
    : { tools: [], hasTool: () => false, initialize() {}, async shutdown() {} };
  const calls = new McpStdioCallManager({
    shutdown: async () => {
      await Promise.allSettled([fileTransferManager.shutdown(), rtcManager.shutdown(), rooms.shutdown()]);
    },
  });

  const rl = readline();
  void (async () => {
    try {
      for await (const line of rl) {
      if (!line.trim()) continue;
      let msg;
      try {
        msg = JSON.parse(line);
      } catch {
        continue;
      }
      if (msg.method === "notifications/cancelled") {
        const rid = msg.params?.requestId == null ? "" : String(msg.params.requestId);
        if (rid) calls.cancel(rid);
        continue;
      }
      if (msg.method === "notifications/initialized") continue;
      const id = msg.id;
      try {
        if (msg.method === "initialize") {
          rooms.initialize(msg.params?.clientInfo);
          reply(id, {
            protocolVersion: "2024-11-05",
            capabilities: { tools: {}, prompts: {} },
            serverInfo: { name: "fleet", version: FLEET_VERSION },
            instructions: MCP_INSTRUCTIONS + OWN_KEYS_NOTE + (token ? ROOM_NOTE : ""),
          });
          continue;
        }
        if (msg.method === "prompts/list") {
          reply(id, { prompts });
          continue;
        }
        if (msg.method === "prompts/get") {
          const prompt = getPrompt(msg.params?.name);
          if (!prompt) throw new Error(`unknown prompt ${msg.params?.name}`);
          reply(id, prompt);
          continue;
        }
        if (msg.method === "tools/list") {
          reply(id, { tools: [...tools, ...rooms.tools] });
          continue;
        }
        if (msg.method === "tools/call") {
          const reqId = String(id);
          const progressToken = msg.params?._meta?.progressToken ?? id;
          const name = msg.params?.name;
          const args = msg.params?.arguments ?? {};
          const pending = calls.run(async (signal) => {
            const invoke = rooms.hasTool(name) ? rooms.callTool : callTool;
            const out = await invoke(name, args, {
              signal,
              isCancelled: () => signal.aborted,
              onProgress: ({ progress, total }) => {
                calls.write(() => notify("notifications/progress", { progressToken, progress, total }));
              },
            });
            const text = { type: "text", text: formatMcpText(name, out, process.env) };
            const b64 =
              // A failed desktop step still carries the screen it left behind.
              out &&
              typeof out.image_b64 === "string" &&
              out.image_b64.length > 0
                ? out.image_b64
                : "";
            const content = [];
            if (b64) {
              content.push({
                type: "image",
                mimeType: out.mime || "image/jpeg",
                data: b64,
              });
            }
            content.push(text);
            const payload = { content };
            if (out && typeof out === "object" && (out.isError === true || out.ok === false)) {
              payload.isError = true;
            }
            const meta = fleetResultMeta(out) || {};
            if (out && typeof out === "object" && out.dev && Number.isFinite(out.dev.total_ms)) {
              Object.assign(meta, { duration_ms: out.dev.total_ms, fleet_dev: out.dev });
            }
            if (Object.keys(meta).length > 0) payload._meta = meta;
            return payload;
          }, { key: reqId });
          void pending.then(
            (payload) => calls.write(() => reply(id, payload)),
            (err) => calls.write(() => {
              process.stdout.write(
                JSON.stringify({
                  jsonrpc: "2.0",
                  id,
                  error: { code: -32000, message: err instanceof Error ? err.message : String(err) },
                }) + "\n",
              );
            }),
          );
          continue;
        }
        reply(id, {});
      } catch (err) {
        calls.write(() => {
          process.stdout.write(
            JSON.stringify({
              jsonrpc: "2.0",
              id,
              error: { code: -32000, message: err instanceof Error ? err.message : String(err) },
            }) + "\n",
          );
        });
      }
      }
    } finally {
      await calls.close();
    }
  })();
}

function notify(method, params) {
  process.stdout.write(JSON.stringify({ jsonrpc: "2.0", method, params }) + "\n");
}

function reply(id, result) {
  process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id, result }) + "\n");
}

function readline() {
  return {
    async *[Symbol.asyncIterator]() {
      let buf = "";
      for await (const chunk of process.stdin) {
        buf += chunk;
        let idx;
        while ((idx = buf.indexOf("\n")) >= 0) {
          const line = buf.slice(0, idx);
          buf = buf.slice(idx + 1);
          yield line;
        }
      }
    },
  };
}

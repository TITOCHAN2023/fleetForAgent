import { randomUUID } from "node:crypto";

import { OFFICIAL_PLUGIN_CATALOG } from "./official-plugins.generated.mjs";
import { createPluginPeerLauncher, createPluginPeerResolver } from "./plugin-peer-plugin.mjs";
import { createPluginPeerManager } from "./plugin-peer-runtime.mjs";

const PLUGIN_ID = "fleet.portforward";
const PROTOCOL_ID = "fleet.portforward.v1";
const RETRY_MIN_MS = 1_000;
const RETRY_MAX_MS = 30_000;
const STABLE_MS = 60_000;
// Retrying cannot fix these; they need a change on one of the machines.
const FATAL = new Set([
  "PORT_NOT_ALLOWED",
  "INVALID_CONFIGURATION",
  "INVALID_REQUEST",
  "LISTEN_FAILED",
  "PLUGIN_UNAVAILABLE",
  "PLUGIN_TAMPERED",
  "UNSUPPORTED_PLUGIN",
]);

function forwardError(code, message) {
  return Object.assign(new Error(message), { code });
}

function port(value, name) {
  const text = String(value ?? "").trim();
  const number = Number(text);
  if (!/^\d{1,5}$/.test(text) || number < 1 || number > 65535) {
    throw forwardError("invalid_input", `${name} must be a port between 1 and 65535`);
  }
  return number;
}

export function createPortForwardConfig(
  { deviceId, remotePort, localPort },
  { operatorId, catalog = OFFICIAL_PLUGIN_CATALOG, sessionId = randomUUID() } = {},
) {
  const plugin = catalog.find((value) => value.id === PLUGIN_ID && value.installable !== false);
  const protocol = plugin?.peer_protocols?.find((value) => value.id === PROTOCOL_ID);
  if (!protocol) {
    throw forwardError("plugin_unavailable", `${PLUGIN_ID} is not in the pinned official plugin catalog`);
  }
  const device = String(deviceId ?? "").trim();
  if (!device) throw forwardError("invalid_input", "device_id is required");
  const remote = port(remotePort, "remote_port");
  const local = port(localPort ?? remotePort, "local_port");
  const endpoint = (kind, id, role, input) => ({
    kind,
    id,
    plugin_id: plugin.id,
    plugin_version: plugin.version,
    action: protocol.roles[role],
    role,
    input,
  });
  return {
    session_id: sessionId,
    protocol,
    initiator: "source",
    source: endpoint("tool", operatorId, "source", { local_port: local }),
    target: endpoint("device", device, "target", { remote_port: remote }),
  };
}

function pause(ms, signal) {
  return new Promise((resolve) => {
    if (signal?.aborted) return resolve();
    const done = () => {
      clearTimeout(timer);
      signal?.removeEventListener("abort", done);
      resolve();
    };
    const timer = setTimeout(done, ms);
    signal?.addEventListener("abort", done, { once: true });
  });
}

/**
 * Keep one forward alive until the signal aborts. A Fleet peer session lasts at
 * most 30 minutes, so the plugin completes early and the loop opens the next.
 */
export async function runPortForward(peer, makeConfig, { signal, onEvent, sleep = pause, now = Date.now } = {}) {
  let delay = RETRY_MIN_MS;
  while (!signal?.aborted) {
    const config = makeConfig();
    const startedAt = now();
    let failure;
    let active = false;
    try {
      const started = await peer.start(config, { signal });
      const result = await peer.wait(started.session_id || config.session_id, {
        signal,
        onProgress(value) {
          const phase = value?.local?.phase || value?.phase;
          if (phase !== "active" || active) return;
          active = true;
          onEvent?.({
            event: "forwarding",
            local: `127.0.0.1:${config.source.input.local_port}`,
            device_id: config.target.id,
            remote: `127.0.0.1:${config.target.input.remote_port}`,
          });
        },
      });
      const phase = result?.local?.phase || result?.phase;
      if (phase !== "completed") {
        failure = forwardError(
          result?.local?.failure_code || result?.failure_code || phase || "failed",
          result?.local?.error || result?.error || `port forward ended: ${phase}`,
        );
      }
    } catch (error) {
      failure = error;
    }
    if (signal?.aborted) break;
    if (!failure) {
      delay = RETRY_MIN_MS;
      onEvent?.({ event: "renewing" });
      continue;
    }
    if (FATAL.has(String(failure.code || "").toUpperCase()) || (failure.status >= 400 && failure.status < 500 && failure.status !== 429)) {
      throw failure;
    }
    if (active && now() - startedAt >= STABLE_MS) delay = RETRY_MIN_MS;
    onEvent?.({ event: "retrying", in_ms: delay, code: failure.code, error: failure.message });
    await sleep(delay, signal);
    delay = Math.min(RETRY_MAX_MS, delay * 2);
  }
}

export function createPortForwarder({ catalog = OFFICIAL_PLUGIN_CATALOG, runtime = {}, ...options }) {
  const resolve = runtime.resolvePlugin || createPluginPeerResolver({
    catalog,
    hubOrigin: options.hubOrigin,
    authorization: options.authorization,
    pluginDir: runtime.pluginDir,
  });
  const peer = createPluginPeerManager({
    ...options,
    launchPlugin: runtime.launchPlugin || createPluginPeerLauncher({ resolve }),
    runtime,
  });
  return {
    run: (input, hooks) =>
      runPortForward(peer, () => createPortForwardConfig(input, { operatorId: options.operatorId, catalog }), hooks),
    shutdown: peer.shutdown,
  };
}

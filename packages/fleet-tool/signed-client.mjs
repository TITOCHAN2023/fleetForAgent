/**
 * Talks to machines that obey the user's own key. Commands are signed and
 * encrypted here, answers are opened and checked here. The hub sees whom a
 * message is for, and nothing of its content.
 */
import { randomUUID } from "node:crypto";
import { KnownDevices, fromBase64, toBase64 } from "./keystore.mjs";
import { officialPlugin, operationCorr } from "./operator.mjs";
import { newMessageId, sealCommand, signLogin } from "./trust.mjs";
import { DESKTOP_PATHS, DESKTOP_TIMEOUT_BODY, desktopPlan, desktopWaitBudgetMs } from "../fleet-worker/src/presence.mjs";

const COMMAND_LIFE_MS = 2 * 60_000;
const DEVICE_CACHE_MS = 60_000;
const HUB_WAIT_MS = 25_000;
/** How long a machine that got the command may take to answer simple questions. */
const ANSWER_MS = 20_000;
/** How long a command may take to report that it started. */
const START_MS = 5_000;
const ANSWER_MAX_BYTES = 64 << 20;

/** Paths that name a machine and would hand it, or the hub, something readable. */
const COMMAND_PATHS = new Set([
  "/v1/run",
  "/v1/get_result",
  "/v1/type",
  "/v1/read_screen",
  "/v1/list_panes",
  "/v1/plugin",
  "/v1/plugin_result",
  ...DESKTOP_PATHS,
]);
const CATALOG_PATHS = new Set([
  "/v1/list_computers",
  "/v1/set_computer_alias",
  "/v1/get_computer",
  "/v1/select_computer",
  "/v1/heartbeat",
]);

const NAMING_PATHS = new Set(["/v1/get_computer", "/v1/select_computer"]);

export class HubError extends Error {
  constructor(status, json) {
    super(json?.error || json?.code || `hub error ${status}`);
    this.status = status;
    this.json = json ?? {};
  }
}

const refuse = (json, status = 409) => {
  throw new HubError(status, json);
};
/** The hub may have dropped the command or the answer. Only the machine can say. */
const noAnswer = () =>
  refuse({ error: "the machine did not answer, so it is not known whether anything happened", code: "NO_ANSWER" }, 504);
/** This machine takes orders from the hub, and the user has not agreed to that. */
const NO_OWN_KEY = "NO_OWN_KEY";

export async function postHub({ url, path, body, authorization, fetch: send = fetch, signal }) {
  const response = await send(`${url}${path}`, {
    method: "POST",
    headers: {
      "content-type": "application/json",
      ...(authorization ? { authorization } : {}),
    },
    body: JSON.stringify(body ?? {}),
    signal,
  });
  const json = await response.json().catch(() => ({}));
  if (!response.ok) throw new HubError(response.status, json);
  return json;
}

export function createSignedClient({ store, url, fetch: send, now = Date.now }) {
  const known = new KnownDevices(store);
  const devices = new Map();
  let login;

  async function authorization(signal) {
    if (login && login.until > now()) return login.value;
    store.renew(now());
    const cert = store.operatorCert();
    if (!cert) throw new Error("this computer is not approved yet; run `fleet-tool join` again");
    if (store.data.operator_expires && store.data.operator_expires <= now()) {
      throw new Error("the approval of this computer has expired; run `fleet-tool join` again");
    }
    const at = now();
    const origin = new URL(url).origin;
    const reply = await postHub({
      url,
      path: "/v1/trust/login",
      fetch: send,
      signal,
      body: {
        role: "operator",
        root: store.data.root,
        cert: toBase64(cert),
        at,
        sig: toBase64(signLogin(store.operator(), store.rootFingerprint, origin, at)),
      },
    });
    if (reply.revocations) store.learnRevocations(fromBase64(reply.revocations));
    login = {
      value: `Fleet-2 ${reply.ticket}`,
      until: now() + Math.max(0, Number(reply.expires_in) - 60) * 1000,
    };
    return login.value;
  }

  async function hub(path, body, { signal } = {}) {
    for (let again = true; ; again = false) {
      const auth = await authorization(signal);
      try {
        return await postHub({ url, path, body, authorization: auth, fetch: send, signal });
      } catch (error) {
        // The hub looks at the login before anything else, so nothing ran.
        if (!again || error.json?.code !== "LOGIN_EXPIRED") throw error;
        login = undefined;
      }
    }
  }

  /** Throws unless the user said that the hub may command this machine. */
  function requireHub(reference) {
    if (known.usesHub(reference)) return;
    if (known.has(reference)) {
      refuse({ error: `${reference} has a key of its own, and this feature does not work with such machines yet`, code: "SIGNED_ONLY" });
    }
    refuse({
      error: `the hub says that ${reference} has no key of its own, so whoever runs the hub could read and change what you send. Nothing was sent. The owner can give the machine a token from \`fleet-tool token\`, or accept the old way for it with: fleet-tool legacy ${reference}`,
      code: NO_OWN_KEY,
    });
  }

  /** Returns the verified machine, or null for one that the user lets the hub command. */
  async function device(reference, { signal, accept = false } = {}) {
    const name = String(reference ?? "");
    if (!name) throw new Error("device_id required");
    const cached = devices.get(name);
    if (cached && cached.until > now()) return cached.device;
    const row = await hub("/v1/trust/device", { device_id: name }, { signal });
    if (!row.signed) {
      if (known.has(name) || known.has(String(row.id))) {
        throw new Error(
          `the hub says that ${name} no longer has a key of its own, which should never happen. Nothing was sent.`,
        );
      }
      if (accept) known.forgetName(name);
      known.checkName(name, String(row.id));
      requireHub(name);
      return null;
    }
    if (row.revocations) store.learnRevocations(fromBase64(row.revocations));
    const cert = store
      .root()
      .verifyDevice(fromBase64(row.enrol_cert), fromBase64(row.device_cert), now());
    if (cert.deviceId !== row.id) throw new Error("the hub sent the certificate of another machine");
    if (accept) {
      known.forgetName(name);
      known.forgetKey(cert.deviceId);
    }
    known.check(name, cert.deviceId, cert.key.fingerprint);
    devices.set(name, { device: cert, until: now() + DEVICE_CACHE_MS });
    return cert;
  }

  /**
   * Sends one command and yields the envelopes of its answer. It ends when the
   * machine says so, or `waitMs` after the hub first answered. Waking a phone
   * comes before that and takes up to 25 s.
   */
  async function* exchange(target, type, payload, { waitMs, signal }) {
    const at = now();
    const { sealed, reply } = sealCommand(
      store.operator(),
      store.operatorCert(),
      store.rootFingerprint,
      target,
      {
        id: newMessageId(),
        issuedAt: at,
        expires: at + COMMAND_LIFE_MS,
        revocationSeq: store.root().revocationSeq,
        type,
        payload,
      },
    );
    const open = reply.reader(target.key);
    const id = randomUUID();
    const where = { device_id: target.deviceId, id };
    let row = await hub(
      "/v1/sealed",
      { ...where, box: toBase64(sealed), wait_ms: Math.min(waitMs, HUB_WAIT_MS) },
      { signal },
    );
    const deadline = now() + waitMs;
    let from = 0;
    let chunks = [];
    let size = 0;
    for (;;) {
      for (const part of row.parts ?? []) {
        const { final, payload: data } = open(fromBase64(part));
        from += 1;
        size += data.length;
        if (size > ANSWER_MAX_BYTES) throw new Error("the answer is too large");
        chunks.push(data.subarray(1));
        if (data[0] === 1) {
          const envelope = JSON.parse(Buffer.concat(chunks).toString("utf8"));
          chunks = [];
          size = 0;
          yield envelope;
        }
        if (final) return;
      }
      if (row.error) {
        devices.clear();
        // Nobody signed this, so it is a hint and not a result.
        throw new HubError(409, { error: `not run, according to the hub: ${row.error}`, code: "UNVERIFIED_REFUSAL" });
      }
      const left = deadline - now();
      if (left <= 0) return;
      row = await hub(
        "/v1/sealed_parts",
        { ...where, from, wait_ms: Math.min(left, HUB_WAIT_MS) },
        { signal },
      );
    }
  }

  /** Returns whether the machine confirmed the list. If it has a newer one, that is learned. */
  async function sendRevocations(target, { signal } = {}) {
    const list = store.revocations();
    if (!list) return true;
    for await (const env of exchange(target, "revocations", list, { waitMs: ANSWER_MS, signal })) {
      if (env.type !== "revocations") return false;
      if (env.body?.list) store.learnRevocations(fromBase64(env.body.list));
      return env.body?.ok === true;
    }
    return false;
  }

  async function allowHub(reference, { signal } = {}) {
    const row = await hub("/v1/trust/device", { device_id: reference }, { signal });
    if (row.signed || known.has(reference) || known.has(String(row.id))) {
      throw new Error(`${reference} has a key of its own; it needs no exception`);
    }
    known.checkName(reference, String(row.id));
    known.allowHub(String(row.id));
  }

  /** Returns the first envelope that `enough` accepts, else the last one, if any came. */
  async function ask(target, type, corr, body, { waitMs, signal, enough = () => true }) {
    const payload = Buffer.from(JSON.stringify({ corr, body }));
    for (let again = true; ; again = false) {
      let last;
      for await (const env of exchange(target, type, payload, { waitMs, signal })) {
        last = env;
        if (env.type === "failure" || enough(env)) break;
      }
      if (last?.type !== "failure") return last;
      if (!again || last.body?.code !== "NEED_REVOCATIONS") refuse(last.body);
      await sendRevocations(target, { signal });
    }
  }

  async function command(target, path, body, { signal, fingerprint }) {
    const fp = String(fingerprint ?? "").trim();
    const wait = Math.min(Math.max(Number(body.wait_ms) || 0, 0), 30_000);

    if (path === "/v1/run") {
      if (!body.command) refuse({ error: "command required" }, 400);
      // Always recoverable: the answer to a run can get lost, its receipt cannot.
      const request = body.request_id ?? randomUUID();
      const corr = await operationCorr(fp, request);
      const inner = { command: body.command, mode: "pane", request_id: request, fingerprint: fp };
      const env = await ask(target, "run", corr, inner, {
        waitMs: START_MS,
        signal,
        enough: (item) => item.type === "accepted" || item.type === "result",
      });
      if (env?.type === "result") return { status: "done", corr, ...env.body };
      try {
        // Waiting for local approval also looks like silence, so ask.
        if (wait > 0 || !env) return await result(target, corr, fp, wait, signal);
      } catch (error) {
        if (env || error.json?.code !== "NO_ANSWER") throw error;
        return { corr, status: "unknown", error: `${error.message}. Look at the machine before you run it again.` };
      }
      return { corr, status: "running", ...(env?.body?.pane_id ? { pane_id: env.body.pane_id } : {}) };
    }
    if (path === "/v1/get_result") {
      if (!body.corr) refuse({ error: "corr required for a machine with its own key" }, 400);
      return result(target, String(body.corr), fp, wait, signal);
    }
    if (path === "/v1/read_screen") {
      const inner = { corr: body.corr, fingerprint: fp };
      const env = await ask(target, "read_screen", String(body.corr || randomUUID()), inner, { waitMs: ANSWER_MS, signal });
      return env ? { status: "ok", screen: env.body } : noAnswer();
    }
    if (path === "/v1/type") {
      if (body.keys == null && body.key == null) refuse({ error: "keys or key required" }, 400);
      const inner = { keys: body.keys, key: body.key, corr: body.corr, fingerprint: fp };
      const env = await ask(target, "type", randomUUID(), inner, { waitMs: ANSWER_MS, signal });
      if (!env) noAnswer();
      const { ok = true, error, stderr } = env.body ?? {};
      return ok ? { ok, status: "typed" } : { ok, status: "refused", error: error || stderr || "refused" };
    }
    if (path === "/v1/list_panes") {
      const env = await ask(target, "list_panes", randomUUID(), { fingerprint: fp }, { waitMs: ANSWER_MS, signal });
      return { panes: (env ?? noAnswer()).body?.panes ?? [] };
    }
    if (path === "/v1/plugin") return plugin(target, body, fp, signal);
    if (path === "/v1/plugin_result") {
      if (!body.corr) refuse({ error: "corr required" }, 400);
      const env = await ask(target, "plugin_result", String(body.corr), { wait_ms: wait }, { waitMs: ANSWER_MS + wait, signal });
      return { corr: body.corr, status: "pending", ...(env ?? noAnswer()).body };
    }
    const plan = desktopPlan(path, body);
    const env = await ask(target, plan.type, randomUUID(), { ...plan.body, fingerprint: fp }, {
      waitMs: desktopWaitBudgetMs(plan.type, plan.body),
      signal,
    });
    return env ? env.body : refuse(DESKTOP_TIMEOUT_BODY);
  }

  async function result(target, corr, fingerprint, wait, signal) {
    const inner = { corr, fingerprint, wait_ms: wait };
    const env = await ask(target, "get_result", corr, inner, { waitMs: ANSWER_MS + wait, signal });
    return { status: "done", corr, ...(env ?? noAnswer()).body };
  }

  async function plugin(target, body, fingerprint, signal) {
    const operation = String(body.operation ?? "");
    if (!["list", "install", "uninstall", "invoke"].includes(operation)) refuse({ error: "invalid plugin operation" }, 400);
    const item = body.plugin_id ? officialPlugin(body.plugin_id) : null;
    if (operation !== "list" && !item) refuse({ error: "official plugin not found" }, 404);
    if (operation === "invoke" && !taskAction(item, String(body.action ?? "").trim())) {
      refuse({ error: "plugin action requires the peer runtime", code: "WRONG_PLUGIN_RUNTIME" });
    }
    const corr = randomUUID();
    const inner = {
      operation,
      plugin_id: String(body.plugin_id ?? ""),
      action: body.action,
      input: body.input,
      timeout_seconds: body.timeout_seconds,
      fingerprint,
      // From the catalog in this package, not from the hub.
      ...(operation === "install" ? { manifest: item } : {}),
    };
    const env = await ask(target, "plugin", corr, inner, { waitMs: ANSWER_MS, signal });
    return env?.type === "plugin_result" ? { corr, ...env.body } : { corr, status: "pending" };
  }

  return {
    hub,
    device,
    known,
    requireHub,
    allowHub,
    sendRevocations,
    /**
     * Handles a request if this client is responsible for it. `false` means
     * that the machine has no key of its own and the old way applies.
     */
    async tryRpc(path, body = {}, { signal, fingerprint } = {}) {
      if (!CATALOG_PATHS.has(path) && !COMMAND_PATHS.has(path)) return { handled: false };
      store.reload();
      if (CATALOG_PATHS.has(path)) {
        const value = await hub(path, body, { signal });
        // Callers go on with this ID, so the name must still mean the same machine.
        if (NAMING_PATHS.has(path) && value?.id) known.checkName(String(body.device_id), String(value.id));
        return { handled: true, value };
      }
      const target = await device(body.device_id, { signal });
      if (!target) return { handled: false };
      return { handled: true, value: await command(target, path, body, { signal, fingerprint }) };
    },
  };
}

function taskAction(plugin, action) {
  if (!action || !plugin.actions?.includes(action)) return false;
  const spec = plugin.action_specs?.[action];
  return (spec ? spec.runtime : plugin.runtime ?? "task") === "task";
}

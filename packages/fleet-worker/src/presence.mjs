/** Catalog row fields and keep-stored `agent_ver` (missing/blank leaves the stored version). */

export const DEFAULT_UPDATE_BASE =
  "https://github.com/TITOCHAN2023/fleetForAgent/releases/latest/download";

// The rollout version may deliberately lag the newest downloadable release.
// Pin both binaries and checksums together, even when old deployments explicitly
// configured GitHub's moving latest alias. Custom mirrors retain their contract.
export function versionedUpdateBase(base, ver) {
  const root = String(base ?? "").trim().replace(/\/+$/, "") || DEFAULT_UPDATE_BASE;
  const version = String(ver ?? "").trim().replace(/^[vV]/, "");
  if (!/^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$/.test(version)) return "";
  return root.replace(/^(https:\/\/github\.com\/[^/]+\/[^/]+\/releases)\/latest\/download$/, `$1/download/v${encodeURIComponent(version)}`);
}

/** Same SHA-256 lines GitHub / the public download page ship as checksums*.txt. */
export function parseChecksums(text) {
  const out = {};
  for (const line of String(text ?? "").split(/\r?\n/)) {
    const trimmed = line.trim();
    if (!trimmed || trimmed.startsWith("#")) continue;
    const fields = trimmed.split(/\s+/);
    if (fields.length < 2) continue;
    const sum = String(fields[0]).toLowerCase();
    if (sum.length !== 64 || /[^0-9a-f]/.test(sum)) continue;
    let name = String(fields[1]).replace(/^\*/, "");
    const slash = name.lastIndexOf("/");
    if (slash >= 0) name = name.slice(slash + 1);
    if (name) out[name] = sum;
  }
  return out;
}

export function checksumsURL(base, ver) {
  const root = String(base ?? "").replace(/\/+$/, "");
  const v = String(ver ?? "").trim().replace(/^[vV]/, "");
  if (!root || !v) return "";
  return `${root}/checksums-${v}.txt`;
}

/**
 * Additive hello_ok / pong / ask_heartbeat / health fields. Empty version → {}.
 * Enough for a client to fetch its OS/arch asset: version + channel URL +
 * checksums URL (and optional inline sums). No Durable Object change.
 */
export function advertisedUpdate({ latestAgentVer, updateBase, checksumsUrl, checksumsText } = {}) {
  const ver = String(latestAgentVer ?? "").trim();
  if (!ver) return {};
  const base = versionedUpdateBase(updateBase, ver);
  if (!base) return {};
  const out = { latest_agent_ver: ver, update_base: base };
  const sumsUrl = String(checksumsUrl ?? "").trim() || checksumsURL(base, ver);
  if (sumsUrl) out.update_checksums = sumsUrl;
  const sums = parseChecksums(checksumsText);
  if (Object.keys(sums).length) out.update_sums = sums;
  return out;
}


export const HEARTBEAT_WAIT_DEFAULT_MS = 3_000;
export const HEARTBEAT_WAIT_MAX_MS = 10_000;
export const DESKTOP_WAIT_MS = 8_000;
export const COMPUTER_USE_CAP = "computer_use";
export const DESKTOP_BATCH_CAP = "desktop_batch";

// Agent-side limits the desktop wait budget mirrors (fleet-agent desktop.go /
// desktop_confirm.go). The agent clamps to these, so the hub never has to wait
// longer than they allow.
const SETTLE_DEFAULT_MS = 1_500;
const SETTLE_MAX_MS = 10_000;
const WAIT_ACTION_MAX_MS = 5_000;
const CONFIRM_DEFAULT_MS = 1_500;
const CONFIRM_MAX_MS = 15_000;
const TYPE_MAX_MS = 6_000; // Linux typing deadline (desktop_capture_linux.go)
const BATCH_STEP_MS = 3_000;
export const DESKTOP_BATCH_WAIT_MAX_MS = 90_000;

function finiteMs(v) {
  const n = Number(v);
  return Number.isFinite(n) ? n : null;
}

function clampMs(v, fallback, max) {
  const n = finiteMs(v);
  if (n == null || n < 0) return fallback;
  return Math.min(n, max);
}

/** Extra time one step may take beyond a quick click (wait, confirm countdown, typing). */
function holdMs(step) {
  const action = String(step?.action ?? "").trim().toLowerCase();
  if (action === "type") return TYPE_MAX_MS;
  if (action === "wait") return clampMs(step.duration_ms, 0, WAIT_ACTION_MAX_MS);
  if (action === "confirm") {
    const n = finiteMs(step.duration_ms);
    return n == null || n <= 0 ? CONFIRM_DEFAULT_MS : Math.min(n, CONFIRM_MAX_MS);
  }
  return 0;
}

/** Longest a batch step may watch the screen after it ran (settle_ms / until). */
function stepWatchMs(step) {
  const settle = finiteMs(step?.settle_ms);
  if (settle != null && settle > 0) return Math.min(settle, SETTLE_MAX_MS);
  const until = String(step?.until ?? "").trim().toLowerCase();
  return until === "change" || until === "stable" ? SETTLE_MAX_MS : 0;
}

/**
 * How long the hub waits for a desktop reply: the transport base plus the
 * worst case the agent may legitimately spend (holds, settle watches, the
 * post-action screenshot). Batches are capped at DESKTOP_BATCH_WAIT_MAX_MS;
 * the agent stops a batch before that cap (see desktopBatchDeadline).
 */
export function desktopWaitBudgetMs(type, body, base = DESKTOP_WAIT_MS) {
  const b = body && typeof body === "object" ? body : {};
  if (type === "desktop_action") {
    const shot = b.return_screenshot ? clampMs(b.settle_ms, SETTLE_DEFAULT_MS, SETTLE_MAX_MS) : 0;
    return base + holdMs(b) + shot;
  }
  if (type === "desktop_batch") {
    const steps = Array.isArray(b.actions) ? b.actions : [];
    let total = base + clampMs(b.settle_ms, SETTLE_DEFAULT_MS, SETTLE_MAX_MS);
    for (const step of steps) total += BATCH_STEP_MS + holdMs(step) + stepWatchMs(step);
    return Math.min(DESKTOP_BATCH_WAIT_MAX_MS, total);
  }
  return base;
}

/** Short printable agent_ver from hello/ping. Missing/invalid → undefined (keep stored). */
export function agentVerFromBody(body) {
  if (!body || typeof body !== "object") return undefined;
  if (!Object.prototype.hasOwnProperty.call(body, "agent_ver")) return undefined;
  if (body.agent_ver == null) return undefined;
  const s = String(body.agent_ver).trim();
  if (
    s === "" ||
    new TextEncoder().encode(s).byteLength > 64 ||
    /[\p{Cc}\p{Cf}\p{Cs}]/u.test(s)
  ) {
    return undefined;
  }
  return s;
}

/** Non-empty arch (GOARCH) from hello / heartbeat. Missing/blank → undefined (keep stored). */
export function archFromBody(body) {
  if (!body || typeof body !== "object") return undefined;
  if (!Object.prototype.hasOwnProperty.call(body, "arch")) return undefined;
  if (body.arch == null) return undefined;
  const s = String(body.arch).trim();
  return s === "" ? undefined : s;
}

export function normalizeCaps(raw) {
  if (Array.isArray(raw)) return raw.map(String).map((s) => s.trim()).filter(Boolean);
  if (typeof raw === "string" && raw.trim()) {
    return raw.split(",").map((s) => s.trim()).filter(Boolean);
  }
  return [];
}

export function normalizePermit(raw) {
  const s = String(raw ?? "").trim();
  if (s === "off" || s === "ask" || s === "allow") return s;
  return null;
}

export function joinCaps(caps) {
  return normalizeCaps(caps).join(",");
}

export function hasComputerUse(row) {
  return normalizeCaps(row && row.caps).includes(COMPUTER_USE_CAP);
}

/** Hub requests that a login with the user's own key may make. Commands go through /v1/sealed. */
export const CATALOG_PATHS = Object.freeze([
  "/v1/list_computers",
  "/v1/set_computer_alias",
  "/v1/get_computer",
  "/v1/select_computer",
  "/v1/heartbeat",
]);
export const DESKTOP_PATHS = Object.freeze(["/v1/desktop_screenshot", "/v1/desktop_action", "/v1/desktop_batch"]);
export const DESKTOP_TYPES = Object.freeze(["desktop_screenshot", "desktop_action", "desktop_batch"]);

const pick = (body, keys) => Object.fromEntries(keys.map((k) => [k, body[k]]));
const SHOT_KEYS = ["max_width", "max_height"];
const BATCH_KEYS = ["actions", "motion", "settle_ms", "frame_id", ...SHOT_KEYS];
const ACTION_KEYS = [
  "action", "x", "y", "x2", "y2", "text", "key", "keys", "scroll_x", "scroll_y", "duration_ms", "frame_id",
  "motion", "return_screenshot", "settle_ms", ...SHOT_KEYS,
  // phone (Android FleetBridge): tap_element / open_app / ui
  "desc", "id", "index", "ref", "package", "limit",
];

/** The agent envelope (type + allow-listed body) for a /v1/desktop_* request. */
export function desktopPlan(path, body) {
  const b = body && typeof body === "object" ? body : {};
  if (path.endsWith("desktop_screenshot") || b.action === "screenshot") {
    return { type: "desktop_screenshot", body: pick(b, SHOT_KEYS) };
  }
  if (path.endsWith("desktop_batch")) return { type: "desktop_batch", body: pick(b, BATCH_KEYS) };
  return { type: "desktop_action", body: pick(b, ACTION_KEYS) };
}

/** Hub reply when the device did not answer a desktop request in time. */
export const DESKTOP_TIMEOUT_BODY = Object.freeze({
  error: "timeout",
  code: "TIMEOUT",
  note: "outcome unknown: the device may have acted or still be acting. Take a desktop_screenshot before retrying; never resend the same input blindly.",
});

export function hasDesktopBatch(row) {
  return normalizeCaps(row && row.caps).includes(DESKTOP_BATCH_CAP);
}

export function unsupportedCapBody(row, missing = COMPUTER_USE_CAP) {
  return {
    error: "unsupported",
    code: "UNSUPPORTED_CAP",
    missing,
    agentVer: row && row.agentVer != null ? row.agentVer : "",
    os: row && row.os != null ? row.os : "",
  };
}

/** The 409 body if row's agent cannot take a desktop request of type, else null. */
export function desktopCapGap(row, type) {
  if (!hasComputerUse(row)) return unsupportedCapBody(row);
  // Older agents silently drop an unknown envelope: fail fast instead of
  // making the caller wait out the whole batch budget.
  if (type === "desktop_batch" && !hasDesktopBatch(row)) return unsupportedCapBody(row, DESKTOP_BATCH_CAP);
  return null;
}

/** Same fields list_computers already returns. Strips userId and anything else. */
export function computerPublic(row) {
  if (!row || typeof row !== "object" || !row.id) return null;
  return {
    id: row.id,
    alias: row.alias == null ? "" : String(row.alias),
    name: row.name,
    os: row.os,
    online: Boolean(row.online),
    lastSeen: row.lastSeen,
    agentVer: row.agentVer,
    caps: normalizeCaps(row.caps),
    permit: normalizePermit(row.permit),
  };
}

export function clampHeartbeatWaitMs(value) {
  if (value == null || value === "") return HEARTBEAT_WAIT_DEFAULT_MS;
  const n = Number(value);
  if (!Number.isFinite(n) || n <= 0) return HEARTBEAT_WAIT_DEFAULT_MS;
  return Math.min(HEARTBEAT_WAIT_MAX_MS, n);
}

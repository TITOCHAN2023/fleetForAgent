/**
 * Fleet hub — Cloudflare Worker + Durable Objects.
 *
 * Devices (Windows / Mac / Linux agents) dial OUT over WSS to /v1/device.
 * Operators call HTTPS: list_computers / get_computer / heartbeat / select_computer / run / get_result.
 * No inbound ports on the machines. No intranet overlay.
 *
 * Auth: per-account flt_1 tokens (RSA-2048, aud = HUB_ORIGIN). /v1 operators
 * and agents present Fleet-OAEP wraps. Every remote MCP request uses Bearer;
 * Streamable HTTP and classic SSE session IDs only identify state, never authorize it.
 * ADMIN_EMAILS is an optional cookie-session list for /ops on this same
 * Worker. The page offers no machine controls.
 */

import { cookieMutationAllowed } from "./request-origin.mjs";
import { ResultWaiters } from "./result-waiters.mjs";
import {
  BodyLimitError,
  edgeRequestGuard,
  readBoundedBytes,
  readBoundedText,
  withBrowserSecurityHeaders,
  type RateLimit,
} from "./edge-guard.mjs";
import { handleOAuth } from "./oauth";
import { sendFcmWake } from "./fcm";
export { RoomRelayDO } from "./room-relay";
import { readRoomBody } from "./room-relay";
import { applyBannedState, rejectIfBanned } from "./ban.mjs";
import { canClaimDevice, deviceOwnerConflict } from "./bind.mjs";
import {
  type DeviceCatalogAccess,
  deviceCatalogKey,
  listCatalogDevices,
  markUserDeviceIndexReady,
  resolveCatalogDevice,
  resolveCatalogDeviceInTransaction,
  setCatalogDeviceAlias,
  storeCatalogDevice,
} from "./device-catalog.mjs";
import { handleOpsRoute, isOpsAdmin } from "./ops.mjs";
import {
  DESKTOP_PATHS,
  DESKTOP_TIMEOUT_BODY,
  DESKTOP_TYPES,
  advertisedUpdate,
  agentVerFromBody,
  archFromBody,
  clampHeartbeatWaitMs,
  computerPublic,
  desktopCapGap,
  desktopPlan,
  desktopWaitBudgetMs,
  normalizeCaps,
  normalizePermit,
} from "./presence.mjs";
import {
  ANON_FINGERPRINT,
  FLEET_OPERATOR_HEADER,
  fingerprintFromHeaders,
  resolveTicket,
} from "./session.mjs";
import { isFleetToolTgzPath, serveFleetToolTgz } from "./tarball.mjs";
import {
  isInitializeMessage,
  isJsonRpcMessage,
  isMcpActivity,
  McpRpcSession,
  negotiateStreamableProtocolVersion,
  type JsonRpcMessage,
  type McpOperatorState,
} from "../../fleet-tool/mcp-protocol.mjs";
import {
  isDeviceTransportPath,
  officialPlugin,
  operationCorr,
  wrapTransportRpc,
} from "../../fleet-tool/operator.mjs";
import {
  MCP_SESSION_IDLE_MS,
  MCP_SESSION_MAX_AGE_MS,
  McpSseSession,
  isMcpSessionExpired,
} from "./mcp-sse.mjs";
import {
  DEVICE_BOUND,
  DEVICE_BOUND_CODE,
  DEVICE_TOKEN_CODE,
  DEVICE_TOKEN_DENIED,
  DEVICE_TOKEN_EXPIRY_PREFIX,
  DEVICE_TOKEN_KID_PREFIX,
  DEVICE_TOKEN_LIMIT,
  deviceTokenExpiryAt,
  deviceTokenExpiryKey,
  deviceTokenIndexKey,
  deviceTokenKey,
  deviceTokenLive,
  parseDeviceTokenRequest,
  publicDeviceToken,
  type DeviceTokenRow,
} from "./device-tokens.mjs";
import {
  isPluginArtifactPath,
  serveOfficialPluginArtifact,
  withPluginArtifactMirrors,
} from "./plugin-artifact.mjs";
import {
  buildPeerSessionTicketStatement,
  PEER_SESSION_CONTROL_MAX_BYTES,
  PEER_SESSION_PROTOCOL,
  PEER_SESSION_TTL_MS,
  PeerSessionDO,
  PeerSessionError,
  readPeerSessionControlText,
  type PeerSessionRecord,
} from "./peer-session";
import { SEALED_MAX_CHARS, SealedRelay } from "./sealed-relay.mjs";
import { TrustAccounts, TrustError, parseSignedKid, signedKid, type Ticket } from "./trust-accounts";
import { isSourcePath, isTrustPath, publicSource, sourceHeaders, trustPage } from "./source.mjs";
import {
  audMismatch,
  bearerToken,
  CHALLENGE_TTL_MS,
  HIGH_SEC_HANDSHAKE,
  HIGH_SEC_KEY_MISMATCH,
  HIGH_SEC_UPGRADE,
  dropChallengeNonce,
  hashHubToken,
  hubOrigin,
  isLegacyFlt,
  mintTokenV1,
  nextChallengeList,
  parseAuthorization,
  signChallenge,
  signFleetStatement,
  unwrapAuth,
  verifyTokenV1,
} from "./tokenv1.mjs";

export interface Env {
  OAUTH_RATE_LIMITER?: RateLimit;
  CHALLENGE_RATE_LIMITER?: RateLimit;
  ROOM_RELAY: DurableObjectNamespace;
  DEVICE: DurableObjectNamespace;
  FLEET: DurableObjectNamespace;
  MCP: DurableObjectNamespace;
  PEER_SESSION: DurableObjectNamespace;
  REVOCATION: DurableObjectNamespace;
  ADMIN_EMAILS?: string;
  HUB_ORIGIN?: string;
  ASSETS?: Fetcher;
  GOOGLE_CLIENT_ID?: string;
  GOOGLE_CLIENT_SECRET?: string;
  GOOGLE_RELAY_URL?: string;
  GOOGLE_RELAY_SECRET?: string;
  OAUTH_STATE_PREFIX?: string;
  X_CLIENT_ID?: string;
  X_CLIENT_SECRET?: string;
  LATEST_AGENT_VER?: string;
  AGENT_UPDATE_BASE?: string;
  AGENT_UPDATE_CHECKSUMS?: string;
  AGENT_UPDATE_SUMS?: string;
  RTC_STUN_URLS?: string;
  SOURCE_REPO?: string;
  SOURCE_COMMIT?: string;
  SOURCE_TAG?: string;
  SOURCE_WORKFLOW_RUN?: string;
  SOURCE_BUNDLE_SHA256?: string;
  FCM_SERVICE_ACCOUNT_JSON?: string;
}

export { PeerSessionDO };

export const PEER_SESSION_ACCOUNT_LIMIT = 32;
export const REVOCATION_FANOUT = 64;

export const DEVICE_ACTIVE_SESSION_TTL_MS = 24 * 60 * 60 * 1000;
export const DEVICE_RESULT_TTL_MS = 15 * 60 * 1000;
export const DEVICE_SCREEN_TTL_MS = 5 * 60 * 1000;
export const DEVICE_STORED_PAYLOAD_MAX_BYTES = 1536 * 1024;
export const FLEET_SESSION_IDLE_MS = 7 * 24 * 60 * 60 * 1000;
export const FLEET_SESSION_MAX_AGE_MS = 30 * 24 * 60 * 60 * 1000;
export const OAUTH_PENDING_TTL_MS = 10 * 60 * 1000;
export const OAUTH_PENDING_LIMIT = 256;
export const OAUTH_PENDING_SOURCE_LIMIT = 8;
export const MCP_HTTP_TOUCH_MS = 5 * 60 * 1000;

const FLEET_SESSION_TOUCH_MS = 5 * 60 * 1000;
const EXPIRY_SWEEP_BATCH = 128;
const LEGACY_ADOPTION_BATCH = 64;
const LEGACY_RECONCILE_MS = 24 * 60 * 60 * 1000;
const DEVICE_ALIVE_LIMIT = 256;
const DEVICE_EXPIRY_NAMESPACE = "device";
const FLEET_EXPIRY_NAMESPACE = "fleet";
const STORED_RESULT_OWNER = "__fleet_owner";

type ExpiryMeta = { expiresAt: number; indexKey: string };
type LegacyExpirySpec = {
  prefix: string;
  expiresAt: (value: unknown, now: number) => number;
};
type LegacyExpiryCursor =
  { prefix: number; startAfter: string } | { nextReconcileAt: number } | "done";

type LegacyExpiryProgress = {
  pending: boolean;
  nextReconcileAt: number;
};

function expiryMetaKey(namespace: string, key: string): string {
  return `~expiry:${namespace}:meta:${key}`;
}

function expiryIndexPrefix(namespace: string): string {
  return `~expiry:${namespace}:index:`;
}

function expiryIndexKey(namespace: string, expiresAt: number): string {
  return `${expiryIndexPrefix(namespace)}${String(Math.floor(expiresAt)).padStart(13, "0")}:${crypto.randomUUID()}`;
}

function expiryMigrationKey(namespace: string): string {
  return `~expiry:${namespace}:legacy:v1`;
}

async function scheduleEarlierAlarm(storage: DurableObjectStorage, at: number): Promise<void> {
  const current = await storage.getAlarm();
  if (current == null || at < current) await storage.setAlarm(at);
}

async function putExpiring<T>(
  storage: DurableObjectStorage,
  namespace: string,
  key: string,
  value: T,
  expiresAt: number,
): Promise<void> {
  const deadline = Math.max(Date.now() + 1, Math.floor(expiresAt));
  const metaKey = expiryMetaKey(namespace, key);
  const indexKey = expiryIndexKey(namespace, deadline);
  await storage.transaction(async (txn) => {
    const currentAlarm = await txn.getAlarm();
    if (currentAlarm == null || deadline < currentAlarm) await txn.setAlarm(deadline);
    const previous = await txn.get<ExpiryMeta>(metaKey);
    if (previous?.indexKey) await txn.delete(previous.indexKey);
    await txn.put({
      [key]: value,
      [metaKey]: { expiresAt: deadline, indexKey } satisfies ExpiryMeta,
      [indexKey]: key,
    });
  });
}

async function putExpiringWithLazyRefresh<T>(
  storage: DurableObjectStorage,
  namespace: string,
  key: string,
  value: T,
  expiresAt: number,
  refreshWhenRemainingMs: number,
): Promise<void> {
  const meta = await storage.get<ExpiryMeta>(expiryMetaKey(namespace, key));
  if (meta && meta.expiresAt - Date.now() > refreshWhenRemainingMs) {
    await storage.put(key, value);
    return;
  }
  await putExpiring(storage, namespace, key, value, expiresAt);
}

async function deleteExpiring(
  storage: DurableObjectStorage,
  namespace: string,
  key: string,
): Promise<void> {
  const metaKey = expiryMetaKey(namespace, key);
  await storage.transaction(async (txn) => {
    const meta = await txn.get<ExpiryMeta>(metaKey);
    if (meta?.indexKey) await txn.delete(meta.indexKey);
    await txn.delete(key);
    await txn.delete(metaKey);
  });
}

async function getExpiring<T>(
  storage: DurableObjectStorage,
  namespace: string,
  key: string,
  legacyExpiresAt: (value: T, now: number) => number,
): Promise<T | undefined> {
  const value = await storage.get<T>(key);
  if (value === undefined) return undefined;
  const now = Date.now();
  const meta = await storage.get<ExpiryMeta>(expiryMetaKey(namespace, key));
  if (meta && meta.expiresAt <= now) {
    await deleteExpiring(storage, namespace, key);
    return undefined;
  }
  if (!meta) await putExpiring(storage, namespace, key, value, legacyExpiresAt(value, now));
  return value;
}

async function sweepExpiryIndex(
  storage: DurableObjectStorage,
  namespace: string,
  now: number,
): Promise<number> {
  const prefix = expiryIndexPrefix(namespace);
  const rows = await storage.list<string>({ prefix, limit: EXPIRY_SWEEP_BATCH });
  let consumed = 0;
  for (const [indexKey, dataKey] of rows) {
    const rawDeadline = indexKey.slice(prefix.length).split(":", 1)[0] ?? "";
    const deadline = Number(rawDeadline);
    if (Number.isFinite(deadline) && deadline > now) return deadline;
    const metaKey = expiryMetaKey(namespace, dataKey);
    const meta = await storage.get<ExpiryMeta>(metaKey);
    if (meta?.indexKey === indexKey) {
      await storage.delete(dataKey);
      await storage.delete(metaKey);
    }
    await storage.delete(indexKey);
    consumed += 1;
  }
  if (consumed === EXPIRY_SWEEP_BATCH) return now + 1;
  const next = await storage.list<string>({ prefix, limit: 1 });
  const first = next.keys().next().value;
  if (typeof first !== "string") return 0;
  const deadline = Number(first.slice(prefix.length).split(":", 1)[0] ?? "");
  return Number.isFinite(deadline) ? Math.max(now + 1, deadline) : now + 1;
}

async function nextExpiryDeadline(
  storage: DurableObjectStorage,
  namespace: string,
  now: number,
): Promise<number> {
  const prefix = expiryIndexPrefix(namespace);
  const rows = await storage.list<string>({ prefix, limit: 1 });
  const first = rows.keys().next().value;
  if (typeof first !== "string") return 0;
  const deadline = Number(first.slice(prefix.length).split(":", 1)[0] ?? "");
  return Number.isFinite(deadline) ? Math.max(now + 1, deadline) : now + 1;
}

function legacyReconcileDeadline(cursor: LegacyExpiryCursor | undefined, now: number): number {
  if (
    cursor &&
    typeof cursor === "object" &&
    "nextReconcileAt" in cursor &&
    Number.isFinite(cursor.nextReconcileAt)
  ) {
    return Math.max(now + 1, cursor.nextReconcileAt);
  }
  return now + 1;
}

async function adoptLegacyExpiryRows(
  storage: DurableObjectStorage,
  namespace: string,
  specs: LegacyExpirySpec[],
  now: number,
): Promise<LegacyExpiryProgress> {
  const migrationKey = expiryMigrationKey(namespace);
  const stored = await storage.get<LegacyExpiryCursor>(migrationKey);
  if (
    stored &&
    typeof stored === "object" &&
    "nextReconcileAt" in stored &&
    stored.nextReconcileAt > now
  ) {
    return { pending: false, nextReconcileAt: stored.nextReconcileAt };
  }
  let cursor =
    stored && typeof stored === "object" && "prefix" in stored
      ? stored
      : { prefix: 0, startAfter: "" };
  while (cursor.prefix < specs.length) {
    const spec = specs[cursor.prefix]!;
    const rows = await storage.list({
      prefix: spec.prefix,
      startAfter: cursor.startAfter || undefined,
      limit: LEGACY_ADOPTION_BATCH,
    });
    for (const [key, value] of rows) {
      if (!(await storage.get(expiryMetaKey(namespace, key)))) {
        await putExpiring(storage, namespace, key, value, spec.expiresAt(value, now));
      }
      cursor.startAfter = key;
    }
    if (rows.size === LEGACY_ADOPTION_BATCH) {
      await storage.put(migrationKey, cursor);
      return { pending: true, nextReconcileAt: now + 1 };
    }
    cursor = { prefix: cursor.prefix + 1, startAfter: "" };
  }
  const nextReconcileAt = now + LEGACY_RECONCILE_MS;
  await storage.put(migrationKey, { nextReconcileAt });
  return { pending: false, nextReconcileAt };
}

async function ensureExpiryLifecycle(
  storage: DurableObjectStorage,
  namespace: string,
): Promise<void> {
  const now = Date.now();
  const cursor = await storage.get<LegacyExpiryCursor>(expiryMigrationKey(namespace));
  const nextExpiry = await nextExpiryDeadline(storage, namespace, now);
  await scheduleEarlierAlarm(
    storage,
    Math.min(legacyReconcileDeadline(cursor, now), nextExpiry || Number.POSITIVE_INFINITY),
  );
}

type PeerSessionReservation = {
  sessionId: string;
  expiresAt: number;
};

function updateAdvert(env: Env) {
  return advertisedUpdate({
    latestAgentVer: env.LATEST_AGENT_VER,
    updateBase: env.AGENT_UPDATE_BASE,
    checksumsUrl: env.AGENT_UPDATE_CHECKSUMS,
    checksumsText: env.AGENT_UPDATE_SUMS,
  });
}

const HUB_WAIT_MAX_MS = 30_000;
const RTC_SIGNAL_TTL_MS = 60_000;
/**
 * How long a request waits for a phone woken by push. The push itself lives for
 * 30 s; with the 30 s result wait on top, callers still answer within 60 s.
 */
const WAKE_WAIT_MS = 25_000;
const RTC_SDP_MAX_BYTES = 128 << 10;
export const DEVICE_WS_TEXT_MAX_BYTES = 16 << 20;
type PeerDeliveryState = { id: string; at: number; state: "pending" | "acked" };

function clampHubWaitMs(value: unknown): number {
  const n = Number(value);
  if (!Number.isFinite(n) || n <= 0) return 0;
  return Math.min(HUB_WAIT_MAX_MS, n);
}

function isHubResultDone(row: Record<string, unknown> | undefined | null): boolean {
  if (!row) return false;
  if (row.status === "pending" || row.status === "running" || row.status === "conflict") return false;
  return row.ok !== undefined || row.exit_code !== undefined || row.status === "done" || row.status === "unknown";
}

function hubResultPayload(corr: string, row: Record<string, unknown> | undefined) {
  if (!row) return { status: "pending", corr };
  return { status: "done", corr, ...publicStoredResult(row) };
}

function publicStoredResult(row: Record<string, unknown>): Record<string, unknown> {
  const { [STORED_RESULT_OWNER]: _owner, ...result } = row;
  return result;
}

function boundedStoredPayload(
  kind: "screen" | "result" | "plugin_result",
  value: Record<string, unknown>,
): Record<string, unknown> {
  let bytes = DEVICE_STORED_PAYLOAD_MAX_BYTES + 1;
  try {
    bytes = new TextEncoder().encode(JSON.stringify(value)).byteLength;
  } catch {
    // Device envelopes came from JSON, but fail closed if a future caller
    // passes a value that cannot be serialized by Durable Object storage.
  }
  if (bytes <= DEVICE_STORED_PAYLOAD_MAX_BYTES) return value;
  const error = `${kind} payload exceeded the ${DEVICE_STORED_PAYLOAD_MAX_BYTES}-byte hub retention limit`;
  if (kind === "screen") {
    return { error, code: "STORED_PAYLOAD_TOO_LARGE", truncated: true, bytes };
  }
  if (kind === "plugin_result") {
    return {
      status: "done",
      ok: false,
      result: null,
      error,
      code: "STORED_PAYLOAD_TOO_LARGE",
      truncated: true,
      bytes,
      t: value.t,
    };
  }
  return {
    ok: false,
    exit_code: 1,
    error,
    stdout: "",
    code: "STORED_PAYLOAD_TOO_LARGE",
    truncated: true,
    bytes,
    t: value.t,
  };
}

type Envelope = {
  v: 1;
  type: string;
  id: string;
  corr?: string;
  t: number;
  body: Record<string, unknown>;
};

function isDeviceEnvelope(value: unknown): value is Envelope {
  if (!value || typeof value !== "object" || Array.isArray(value)) return false;
  const row = value as Record<string, unknown>;
  return (
    row.v === 1 &&
    typeof row.type === "string" &&
    row.type.length > 0 &&
    Boolean(row.body) &&
    typeof row.body === "object" &&
    !Array.isArray(row.body)
  );
}

type DeviceRow = {
  id: string;
  alias?: string;
  name: string;
  os: string;
  online: boolean;
  lastSeen: number;
  agentVer?: string;
  arch?: string;
  userId?: string;
  caps?: string[];
  permit?: "off" | "ask" | "allow";
  /** Internal socket generation. Never returned by list_computers. */
  connectionId?: string;
  /** Key the machine last connected with. Internal, like connectionId. */
  kid?: string;
};

type WsAttachment = {
  deviceId?: string;
  name?: string;
  os?: string;
  userId?: string;
  kid?: string;
  caps?: string[];
  permit?: string;
  agentVer?: string;
  connectionId?: string;
};

/** "device" keys may connect a machine and nothing else. */
type TokenRole = "owner" | "device";

type Actor = {
  id: string;
  email?: string;
  kid?: string;
  role?: TokenRole;
  banned?: boolean;
  /** Set for a machine that logged in with its own key. */
  deviceId?: string;
};

type TokenKey = { kid: string; pub?: string; priv: string; tokenHash: string };

type Principal =
  | {
      ok: true;
      user: UserRow;
      role: TokenRole;
      /** Missing for user-held keys: the hub has no secret of theirs. */
      key?: TokenKey;
      token?: DeviceTokenRow;
    }
  | KeyRefusal;

type KeyRefusal = { ok: false; status: number; error: string };

type UserRow = {
  id: string;
  email: string;
  salt: string;
  pass: string;
  tokenHash?: string;
  tokenPrefix?: string;
  tokenAt?: number;
  kid?: string;
  pub?: string;
  priv?: string;
  banned?: boolean;
  bannedAt?: number;
};

type FleetSessionRow = {
  userId: string;
  issuedAt: number;
  lastSeenAt: number;
};

type OAuthPendingRow = {
  provider: "google" | "x";
  verifier?: string;
  bindingHash: string;
  sourceHash?: string;
  exp: number;
};

type SignedFleetStatement = { payload: string; sig: string };
type RevocationNotice = {
  kid: string;
  statement: SignedFleetStatement;
};
type Revocation = RevocationNotice & {
  /** Derived keys that die with this one. Each socket needs a notice signed by its own key. */
  derived?: RevocationNotice[];
  /** Leave sockets that use another key connected. */
  only?: boolean;
};

type RtcSignalRow = {
  sid: string;
  userId: string;
  kid: string;
  /** Key of the answering machine, which may be a derived one. */
  deviceKid?: string;
  deviceId: string;
  operatorId: string;
  offer: string;
  answer?: string;
  ticket?: SignedFleetStatement;
  createdAt: number;
  exp: number;
};

type Resolved =
  | { actor: Actor; error?: never; status?: never; code?: never }
  | { actor?: undefined; error: string; status: number; code?: string };

const CORS: Record<string, string> = {
  "access-control-allow-origin": "*",
  "access-control-allow-headers":
    "authorization, content-type, accept, mcp-session-id, mcp-protocol-version, x-device-id, x-device-name, x-device-os, x-fleet-proto, x-fleet-operator",
  "access-control-allow-methods": "GET, POST, DELETE, OPTIONS",
  "access-control-expose-headers": "mcp-session-id",
};

export default {
  async fetch(request: Request, env: Env): Promise<Response> {
    const url = new URL(request.url);
    const path = url.pathname.replace(/\/+$/, "") || "/";
    const hub = url.pathname === "/v1" || url.pathname.startsWith("/v1/");

    const guard = await edgeRequestGuard(request, env);
    if (guard) return guard;
    if ((hub || path === "/ops") && !cookieMutationAllowed(request, configuredOrigin(env))) {
      return json({ error: "origin not allowed" }, 403);
    }

    if (path === "/ops") {
      const fleet = env.FLEET.get(env.FLEET.idFromName("fleet"));
      return withBrowserSecurityHeaders(await dispatchOps(request, env, fleet, "/ops"));
    }

    if (isFleetToolTgzPath(path)) {
      if (!env.ASSETS) return new Response("site missing", { status: 500 });
      return serveFleetToolTgz(await env.ASSETS.fetch(request));
    }

    if (path === "/mcp/sse") {
      return dispatchMcpSse(request, env);
    }

    if (path === "/mcp") {
      return dispatchMcpHttp(request, env);
    }

    if (isSourcePath(path) || isTrustPath(path)) {
      if (request.method === "OPTIONS") return new Response(null, { status: 204, headers: CORS });
      if (request.method !== "GET" && request.method !== "HEAD") {
        return json({ error: "method not allowed" }, 405);
      }
      const identity = publicSource(env, { backend: "worker" });
      if (isTrustPath(path)) {
        return withBrowserSecurityHeaders(new Response(
          request.method === "HEAD" ? null : trustPage(identity, { origin: configuredOrigin(env) }),
          {
            headers: { ...sourceHeaders("text/html; charset=utf-8"), ...CORS },
          },
        ));
      }
      return new Response(request.method === "HEAD" ? null : JSON.stringify(identity), {
        headers: { ...sourceHeaders("application/json"), ...CORS },
      });
    }

    if (!hub) {
      if (!env.ASSETS) return new Response("site missing", { status: 500 });
      return env.ASSETS.fetch(request);
    }

    if (request.method === "OPTIONS") return new Response(null, { status: 204, headers: CORS });

    if (url.pathname === "/v1/health") {
      return json({
        name: "fleet-hub",
        v: 1,
        ok: true,
        ...updateAdvert(env),
        source: publicSource(env, { backend: "worker" }),
      });
    }

    const oauth = await handleOAuth(request, env);
    if (oauth) return oauth;

    const fleet = env.FLEET.get(env.FLEET.idFromName("fleet"));

    if (url.pathname === "/v1/challenge" && request.method === "GET") {
      const kid = url.searchParams.get("kid") ?? "";
      return fleetChallenge(fleet, kid, configuredOrigin(env));
    }

    if (
      (url.pathname === "/v1/register" || url.pathname === "/v1/login") &&
      request.method === "POST"
    ) {
      return json({ error: "email login disabled" }, 404);
    }
    if (url.pathname === "/v1/logout" && request.method === "POST") {
      await fleet.fetch(
        new Request("https://fleet/logout", {
          method: "POST",
          headers: { cookie: request.headers.get("cookie") ?? "" },
        }),
      );
      return withCookies(
        json({ ok: true }),
        "fleet_session=; Path=/; Max-Age=0; HttpOnly; Secure; SameSite=Lax",
      );
    }
    if (url.pathname === "/v1/me" && request.method === "GET") {
      const resolved = await resolveActor(request, fleet);
      if (!resolved.actor) return deny(resolved);
      return json({
        id: resolved.actor.id,
        email: resolved.actor.email,
        ops: isOpsAdmin(resolved.actor, env.ADMIN_EMAILS),
      });
    }
    if (url.pathname === "/v1/hub_token" && request.method === "GET") {
      const resolved = await resolveActor(request, fleet);
      if (!resolved.actor) return deny(resolved);
      return fleet.fetch(
        new Request(`https://fleet/token-meta?user=${encodeURIComponent(resolved.actor.id)}`),
      );
    }
    if (url.pathname === "/v1/hub_token" && request.method === "POST") {
      const resolved = await resolveActor(request, fleet);
      if (!resolved.actor) return deny(resolved);
      const aud = encodeURIComponent(configuredOrigin(env));
      return fleet.fetch(
        new Request(
          `https://fleet/token-issue?user=${encodeURIComponent(resolved.actor.id)}&aud=${aud}`,
          {
            method: "POST",
          },
        ),
      );
    }

    if (
      url.pathname === DEVICE_TOKENS_PATH ||
      url.pathname.startsWith(`${DEVICE_TOKENS_PATH}/`)
    ) {
      return handleDeviceTokens(request, env, fleet);
    }

    if (url.pathname.startsWith("/v1/trust/") || url.pathname.startsWith("/v1/sealed")) {
      return handleSigned(request, env, fleet);
    }

    if (url.pathname === "/v1/ops/overview" && request.method === "GET") {
      return dispatchOps(request, env, fleet, "/v1/ops/overview");
    }
    if (url.pathname === "/v1/ops/banned" && request.method === "POST") {
      return dispatchOps(request, env, fleet, "/v1/ops/banned");
    }

    if (url.pathname === "/v1/device") {
      const resolved = await resolveActor(request, fleet, { allowDevice: true });
      if (!resolved.actor) return deny(resolved);
      const actor = resolved.actor;
      if (!actor.kid) {
        return json({ error: "device WebSocket requires a per-account Hub token" }, 401);
      }
      const deviceId = deviceIdFrom(request);
      if (!validDeviceId(deviceId)) return json({ error: "valid x-device-id required" }, 400);
      if (signedKid(actor.kid) && actor.deviceId !== deviceId) {
        return json({ error: "the certificate names another device id" }, 403);
      }
      const rowRes = await fleet.fetch(
        new Request(`https://fleet/device?id=${encodeURIComponent(deviceId)}`),
      );
      const row = (await rowRes.json()) as DeviceRow;
      if (!canClaimDevice(row.userId, actor.id)) {
        return json({ error: "taken" }, 409);
      }
      const headers = new Headers(request.headers);
      headers.set("x-fleet-user", actor.id);
      if (actor.kid) headers.set("x-fleet-kid", actor.kid);
      const stub = env.DEVICE.get(env.DEVICE.idFromName(deviceId));
      return stub.fetch(new Request(request, { headers }));
    }

    if (["/v1/room-agent", "/v1/room-agents", "/v1/room-control"].includes(url.pathname)) {
      const resolved = await resolveActor(request, fleet);
      if (!resolved.actor) return deny(resolved);
      if (url.pathname === "/v1/room-agent" && !resolved.actor.kid) return json({ error: "Agent connection requires a Fleet token" }, 401);
      if (request.method === "POST" && request.headers.get("origin") && request.headers.get("origin") !== new URL(request.url).origin) return json({ error: "cross-origin Room mutation denied" }, 403);
      let body: Uint8Array | undefined;
      if (request.method === "POST") {
        try { body = await readRoomBody(request); }
        catch { return json({ error: "Room request too large or unreadable" }, 413); }
        // A slow upload must not retain authority across token/session revocation.
        // OAEP wraps contain a one-use challenge. Recheck the resolved key,
        // never consume the same handshake twice.
        if (resolved.actor.kid) {
          const current = await fleet.fetch(new Request("https://fleet/validate-mcp", {
            method: "POST", body: JSON.stringify({ id: resolved.actor.id, kid: resolved.actor.kid }),
          }));
          if (!current.ok) return current;
        } else {
          const current = await resolveSession(request, fleet);
          if (!current || current.banned || current.id !== resolved.actor.id) return json({ error: "authorization changed" }, 401);
        }
      }
      const headers = new Headers(request.headers);
      headers.set("x-fleet-user", resolved.actor.id);
      headers.set("x-fleet-kid", resolved.actor.kid || "");
      const stub = env.ROOM_RELAY.get(env.ROOM_RELAY.idFromName(resolved.actor.id));
      return stub.fetch(new Request(request, { headers, ...(body ? { body } : {}) }));
    }

    // A machine installs its own plugins, so this read is open to its token.
    if (request.method === "GET" && isPluginArtifactPath(url.pathname)) {
      const resolved = await resolveActor(request, fleet, { allowDevice: true });
      if (!resolved.actor) return deny(resolved);
      return serveOfficialPluginArtifact(request);
    }

    const signedRead = SIGNED_OPERATOR_PATHS.includes(url.pathname);
    const resolved = await resolveActor(request, fleet, { allowSigned: signedRead });
    if (!resolved.actor) return deny(resolved);
    const response = await handleAuthorizedOperatorRequest(request, env, fleet, resolved.actor);
    return response ?? json({ error: "not found" }, 404);
  },
};

const DEVICE_TOKENS_PATH = "/v1/hub_tokens/device";

/** List, derive and revoke machine tokens. */
async function handleDeviceTokens(
  request: Request,
  env: Env,
  fleet: DurableObjectStub,
): Promise<Response> {
  const resolved = await resolveActor(request, fleet);
  if (!resolved.actor) return deny(resolved);
  const user = encodeURIComponent(resolved.actor.id);
  const kid = new URL(request.url).pathname.slice(DEVICE_TOKENS_PATH.length + 1);

  if (request.method === "GET" && !kid) {
    return fleet.fetch(new Request(`https://fleet/device-tokens?user=${user}`));
  }
  if (request.method === "POST" && !kid) {
    // Only a person on the website derives tokens. Agents hold the main token.
    if (resolved.actor.kid) {
      return json({ error: "create machine tokens from the signed-in website" }, 403);
    }
    let body: string;
    try {
      body = await readBoundedText(request);
    } catch (error) {
      if (error instanceof BodyLimitError) return json({ error: error.message }, error.status);
      throw error;
    }
    const aud = encodeURIComponent(configuredOrigin(env));
    return fleet.fetch(
      new Request(`https://fleet/device-token-issue?user=${user}&aud=${aud}`, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: body || "{}",
      }),
    );
  }
  if (request.method === "DELETE") {
    const query = kid ? `&kid=${encodeURIComponent(kid)}` : "";
    return fleet.fetch(
      new Request(`https://fleet/device-token-revoke?user=${user}${query}`, { method: "POST" }),
    );
  }
  return json({ error: "method not allowed" }, 405);
}

/** Catalog reads that say nothing to a machine. Commands go through /v1/sealed. */
const SIGNED_OPERATOR_PATHS = [
  "/v1/list_computers",
  "/v1/set_computer_alias",
  "/v1/get_computer",
  "/v1/select_computer",
  "/v1/heartbeat",
];

/** Keys, certificates and sealed messages. The hub can read none of the latter. */
async function handleSigned(
  request: Request,
  env: Env,
  fleet: DurableObjectStub,
): Promise<Response> {
  const url = new URL(request.url);
  const path = url.pathname;
  const inner = async (body: unknown) =>
    fleet.fetch(
      new Request(`https://fleet${path.slice(3)}`, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify(body),
      }),
    );
  let body: Record<string, unknown> = Object.fromEntries(url.searchParams);

  // Open to strangers. What they send proves itself, and what they get is public.
  const open =
    (request.method === "GET" && path === "/v1/trust/cert") ||
    (request.method === "POST" && (path === "/v1/trust/login" || path === "/v1/trust/request"));
  // The account decides which root key it shows. Nothing obeys this link.
  const linking = path === "/v1/trust/root" && request.method === "POST";
  const resolved = open ? null : await resolveActor(request, fleet, { allowSigned: !linking });
  if (resolved && !resolved.actor) return deny(resolved);
  const actor = resolved?.actor;
  if (!open && !linking && !signedKid(actor?.kid)) {
    return json({ error: "this needs an operator key; run fleet-tool init" }, 403);
  }
  if (request.method === "POST") {
    try {
      const limit = path === "/v1/sealed" ? SEALED_MAX_CHARS + 1024 : 256 << 10;
      const value: unknown = JSON.parse(await readBoundedText(request, limit));
      if (!value || typeof value !== "object" || Array.isArray(value)) throw new SyntaxError();
      body = value as Record<string, unknown>;
    } catch (error) {
      if (error instanceof BodyLimitError) return json({ error: error.message }, error.status);
      return json({ error: "invalid json" }, 400);
    }
  } else if (request.method !== "GET" || path === "/v1/trust/login") {
    return json({ error: "method not allowed" }, 405);
  }

  if (path === "/v1/sealed" || path === "/v1/sealed_parts") {
    const device = await resolveOwnedDevice(fleet, actor!, String(body.device_id ?? ""));
    if (!device) return json({ error: "not found" }, 404);
    if (!signedKid(device.kid)) {
      return json({ error: "this machine has no key of its own yet", code: "NOT_SIGNED" }, 409);
    }
    const stub = env.DEVICE.get(env.DEVICE.idFromName(device.id));
    return stub.fetch(
      new Request(`https://device${path.slice(3)}`, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ ...body, operator: parseSignedKid(actor!.kid!).key }),
        signal: request.signal,
      }),
    );
  }
  return inner({ body, user_id: actor?.id, kid: actor?.kid });
}

class SignedOnlyError extends Error {}

/** For routes that hand a machine a command in the clear. */
async function resolveCommandDevice(
  fleet: DurableObjectStub,
  actor: Actor,
  reference: string,
): Promise<DeviceRow | null> {
  const device = await resolveOwnedDevice(fleet, actor, reference);
  if (signedKid(device?.kid)) throw new SignedOnlyError();
  return device;
}

async function handleAuthorizedOperatorRequest(
  ...args: Parameters<typeof dispatchOperatorRequest>
): Promise<Response | null> {
  try {
    return await dispatchOperatorRequest(...args);
  } catch (error) {
    if (!(error instanceof SignedOnlyError)) throw error;
    return json(
      {
        error: "this machine runs only commands signed with your own key; use fleet-tool with that key",
        code: "SIGNED_ONLY",
      },
      409,
    );
  }
}

async function dispatchOperatorRequest(
  request: Request,
  env: Env,
  fleet: DurableObjectStub,
  actor: Actor,
  authIsCurrent = false,
): Promise<Response | null> {
  // Keep authentication before body consumption, and key revalidation after it.
  // Bound the exact bytes before permissive downstream .json().catch(...) calls.
  if (request.body && request.method !== "GET" && request.method !== "HEAD") {
    try {
      request = new Request(request, { body: await readBoundedBytes(request) });
    } catch (error) {
      if (error instanceof BodyLimitError) return json({ error: error.message }, error.status);
      throw error;
    }
  }
  if (actor.kid && !authIsCurrent) {
    // Authentication happens before route bodies are consumed. Buffer first,
    // then revalidate the kid so an old-token request cannot hold a slow body
    // across reset and dispatch against the replacement device connection.
    const current = await fleet.fetch(
      new Request("https://fleet/validate-mcp", {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ id: actor.id, kid: actor.kid }),
      }),
    );
    if (!current.ok) return withCors(current);
  }
  const url = new URL(request.url);

  if (isPluginArtifactPath(url.pathname)) {
    return serveOfficialPluginArtifact(request);
  }

  if (url.pathname.startsWith("/v1/plugin-peer-session/")) {
    return handlePeerSessionOperatorRequest(request, env, fleet, actor);
  }

  if (url.pathname === "/v1/rtc/config" && request.method === "POST") {
    const body = (await request.json().catch(() => ({}))) as { device_id?: string };
    if (!actor.kid) return json({ error: "RTC requires a per-account hub token" }, 401);
    if (!body.device_id) return json({ error: "device_id required" }, 400);
    const device = await resolveCommandDevice(fleet, actor, body.device_id);
    if (!device) return json({ error: "not found" }, 404);
    if (!device.online || !normalizeCaps(device.caps).includes("rtc_v1")) {
      return json({
        available: false,
        device_id: device.id,
        reason: "agent does not advertise rtc_v1",
      });
    }
    return json({ available: true, device_id: device.id, stun_urls: rtcStunURLs(env) });
  }

  if (url.pathname === "/v1/rtc/offer" && request.method === "POST") {
    const body = (await request.json().catch(() => ({}))) as {
      device_id?: string;
      sid?: string;
      offer?: string;
    };
    if (!actor.kid) return json({ error: "RTC requires a per-account hub token" }, 401);
    if (!body.device_id || !validRtcSid(body.sid) || !validRtcSdp(body.offer)) {
      return json({ error: "valid device_id, sid, and offer required" }, 400);
    }
    const device = await resolveCommandDevice(fleet, actor, body.device_id);
    if (!device) return json({ error: "not found" }, 404);
    const stub = env.DEVICE.get(env.DEVICE.idFromName(device.id));
    return stub.fetch(
      new Request("https://device/rtc-offer", {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({
          sid: body.sid,
          offer: body.offer,
          user_id: actor.id,
          kid: actor.kid,
          device_id: device.id,
          operator_id: fingerprintFromHeaders(request.headers),
          stun_urls: rtcStunURLs(env),
        }),
      }),
    );
  }

  if (url.pathname === "/v1/rtc/session" && request.method === "POST") {
    const body = (await request.json().catch(() => ({}))) as { device_id?: string; sid?: string };
    if (!actor.kid) return json({ error: "RTC requires a per-account hub token" }, 401);
    if (!body.device_id || !validRtcSid(body.sid))
      return json({ error: "device_id and sid required" }, 400);
    const device = await resolveCommandDevice(fleet, actor, body.device_id);
    if (!device) return json({ error: "not found" }, 404);
    const stub = env.DEVICE.get(env.DEVICE.idFromName(device.id));
    return stub.fetch(
      new Request("https://device/rtc-session", {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({
          sid: body.sid,
          user_id: actor.id,
          kid: actor.kid,
          operator_id: fingerprintFromHeaders(request.headers),
        }),
      }),
    );
  }

  if (url.pathname === "/v1/rtc/cancel" && request.method === "POST") {
    const body = (await request.json().catch(() => ({}))) as { device_id?: string; sid?: string };
    if (!actor.kid) return json({ error: "RTC requires a per-account hub token" }, 401);
    if (!body.device_id || !validRtcSid(body.sid))
      return json({ error: "device_id and sid required" }, 400);
    const device = await resolveCommandDevice(fleet, actor, body.device_id);
    if (!device) return json({ error: "not found" }, 404);
    const stub = env.DEVICE.get(env.DEVICE.idFromName(device.id));
    return stub.fetch(
      new Request("https://device/rtc-cancel", {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({
          sid: body.sid,
          user_id: actor.id,
          kid: actor.kid,
          operator_id: fingerprintFromHeaders(request.headers),
        }),
      }),
    );
  }

  if (url.pathname === "/v1/rtc/result" && request.method === "POST") {
    const body = (await request.json().catch(() => ({}))) as {
      device_id?: string;
      corr?: string;
      type?: string;
    };
    if (!body.device_id || !validRtcCorr(String(body.corr ?? "")) || body.type !== "desktop") {
      return json({ error: "valid device_id, corr, and type required" }, 400);
    }
    const device = await resolveCommandDevice(fleet, actor, body.device_id);
    if (!device) return json({ error: "not found" }, 404);
    const stub = env.DEVICE.get(env.DEVICE.idFromName(device.id));
    const q = new URLSearchParams({ corr: body.corr!, type: body.type });
    return stub.fetch(
      new Request(`https://device/rtc-result?${q}`, { headers: operatorHeaders(request) }),
    );
  }

  if (url.pathname === "/v1/list_computers" && request.method === "POST") {
    return fleet.fetch(new Request(`https://fleet/list?user=${encodeURIComponent(actor.id)}`));
  }

  if (url.pathname === "/v1/set_computer_alias" && request.method === "POST") {
    const body = (await request.json().catch(() => ({}))) as {
      device_id?: unknown;
      alias?: unknown;
    };
    if (typeof body.alias !== "string") return json({ error: "alias must be a string" }, 400);
    return fleet.fetch(
      new Request("https://fleet/set-alias", {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ user_id: actor.id, device_id: body.device_id, alias: body.alias }),
      }),
    );
  }

  if (url.pathname === "/v1/get_computer" && request.method === "POST") {
    const body = (await request.json()) as { device_id?: string };
    if (!body.device_id) return json({ error: "device_id required" }, 400);
    const device = await resolveOwnedDevice(fleet, actor, body.device_id);
    const row = computerPublic(device);
    return row ? json(row) : json({ error: "not found" }, 404);
  }

  if (url.pathname === "/v1/heartbeat" && request.method === "POST") {
    const body = (await request.json()) as { device_id?: string; wait_ms?: number };
    if (!body.device_id) return json({ error: "device_id required" }, 400);
    const device = await resolveOwnedDevice(fleet, actor, body.device_id);
    if (!device) return json({ error: "not found" }, 404);
    const stub = env.DEVICE.get(env.DEVICE.idFromName(device.id));
    // Asking whether a machine is there must not wake it: one that expects
    // signed commands counts that as an empty wake-up.
    const signed = signedKid(device.kid);
    const beat = await stub.fetch(
      new Request("https://device/heartbeat", {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ device_id: device.id, wait_ms: body.wait_ms, wake: !signed }),
      }),
    );
    const asleep = signed && beat.status === 409 && device.online;
    return asleep ? json({ ...computerPublic(device), sleeping: true }) : beat;
  }

  if (
    DESKTOP_PATHS.includes(url.pathname) &&
    request.method === "POST"
  ) {
    const body = (await request.json().catch(() => ({}))) as Record<string, unknown>;
    const reference = String(body.device_id ?? "");
    if (!reference) return json({ error: "device_id required" }, 400);
    const device = await resolveCommandDevice(fleet, actor, reference);
    if (!device) return json({ error: "not found" }, 404);
    const plan = desktopPlan(url.pathname, body);
    const gap = desktopCapGap(device, plan.type);
    if (gap) return json(gap, 409);
    const stub = env.DEVICE.get(env.DEVICE.idFromName(device.id));
    return stub.fetch(
      new Request("https://device/desktop", {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify(plan),
      }),
    );
  }

  if (url.pathname === "/v1/plugin" && request.method === "POST") {
    const body = (await request.json().catch(() => ({}))) as Record<string, unknown>;
    const reference = String(body.device_id ?? "");
    const operation = String(body.operation ?? "");
    const pluginId = String(body.plugin_id ?? "");
    if (!reference || !operation) return json({ error: "device_id and operation required" }, 400);
    const device = await resolveCommandDevice(fleet, actor, reference);
    if (!device) return json({ error: "not found" }, 404);
    if (!normalizeCaps(device.caps).includes("plugins")) {
      return json(
        {
          error: "unsupported",
          code: "UNSUPPORTED_CAP",
          missing: "plugins",
          agentVer: device.agentVer ?? "",
          os: device.os ?? "",
        },
        409,
      );
    }
    const plugin = pluginId ? officialPlugin(pluginId) : null;
    if (operation !== "list" && !plugin) return json({ error: "official plugin not found" }, 404);
    if (!["list", "install", "uninstall", "invoke"].includes(operation)) {
      return json({ error: "invalid plugin operation" }, 400);
    }
    if (operation === "invoke") {
      const action = String(body.action ?? "").trim();
      if (!plugin || !isTaskPluginAction(plugin, action)) {
        return json(
          {
            error: "plugin action requires the peer runtime",
            code: "WRONG_PLUGIN_RUNTIME",
          },
          409,
        );
      }
    }
    const stub = env.DEVICE.get(env.DEVICE.idFromName(device.id));
    return stub.fetch(
      new Request("https://device/plugin", {
        method: "POST",
        headers: operatorHeaders(request),
        body: JSON.stringify({
          operation,
          plugin_id: pluginId,
          action: body.action,
          input: body.input,
          timeout_seconds: body.timeout_seconds,
          ...(operation === "install"
            ? { manifest: withPluginArtifactMirrors(plugin, configuredOrigin(env)) }
            : {}),
        }),
      }),
    );
  }

  if (url.pathname === "/v1/plugin_result" && request.method === "POST") {
    const body = (await request.json().catch(() => ({}))) as { device_id?: string; corr?: string };
    if (!body.device_id || !body.corr) return json({ error: "device_id and corr required" }, 400);
    const device = await resolveCommandDevice(fleet, actor, body.device_id);
    if (!device) return json({ error: "not found" }, 404);
    const stub = env.DEVICE.get(env.DEVICE.idFromName(device.id));
    return stub.fetch(
      new Request(`https://device/plugin-result?corr=${encodeURIComponent(body.corr)}`, {
        headers: operatorHeaders(request),
      }),
    );
  }

  if (url.pathname === "/v1/select_computer" && request.method === "POST") {
    const body = (await request.json()) as { id?: string };
    if (!body.id) return json({ error: "id required" }, 400);
    const device = await resolveOwnedDevice(fleet, actor, body.id);
    return device ? json({ selected: device.id }) : json({ error: "not found" }, 404);
  }

  if (url.pathname === "/v1/run" && request.method === "POST") {
    const body = (await request.json()) as {
      device_id?: string;
      command?: string;
      wait_ms?: number;
      request_id?: string;
    };
    if (!body.device_id || !body.command)
      return json({ error: "device_id and command required" }, 400);
    const device = await resolveCommandDevice(fleet, actor, body.device_id);
    if (!device) return json({ error: "not found" }, 404);
    const stub = env.DEVICE.get(env.DEVICE.idFromName(device.id));
    const fp = fingerprintFromHeaders(request.headers);
    return stub.fetch(
      new Request("https://device/run", {
        method: "POST",
        headers: operatorHeaders(request),
        body: JSON.stringify({ command: body.command, wait_ms: body.wait_ms, request_id: body.request_id, fingerprint: fp }),
      }),
    );
  }

  if (url.pathname === "/v1/type" && request.method === "POST") {
    const body = (await request.json()) as {
      device_id?: string;
      keys?: string;
      key?: string;
      corr?: string;
    };
    if (!body.device_id || (body.keys == null && body.key == null)) {
      return json({ error: "device_id and keys or key required" }, 400);
    }
    const device = await resolveCommandDevice(fleet, actor, body.device_id);
    if (!device) return json({ error: "not found" }, 404);
    const stub = env.DEVICE.get(env.DEVICE.idFromName(device.id));
    const fp = fingerprintFromHeaders(request.headers);
    return stub.fetch(
      new Request("https://device/type", {
        method: "POST",
        headers: operatorHeaders(request),
        body: JSON.stringify({ keys: body.keys, key: body.key, corr: body.corr, fingerprint: fp }),
      }),
    );
  }

  if (url.pathname === "/v1/read_screen" && request.method === "POST") {
    const body = (await request.json()) as { device_id?: string; corr?: string };
    if (!body.device_id) return json({ error: "device_id required" }, 400);
    const device = await resolveCommandDevice(fleet, actor, body.device_id);
    if (!device) return json({ error: "not found" }, 404);
    const stub = env.DEVICE.get(env.DEVICE.idFromName(device.id));
    const q = body.corr ? `?corr=${encodeURIComponent(body.corr)}` : "";
    return stub.fetch(
      new Request(`https://device/screen${q}`, { headers: operatorHeaders(request) }),
    );
  }

  if (url.pathname === "/v1/list_panes" && request.method === "POST") {
    const body = (await request.json()) as { device_id?: string };
    if (!body.device_id) return json({ error: "device_id required" }, 400);
    const device = await resolveCommandDevice(fleet, actor, body.device_id);
    if (!device) return json({ error: "not found" }, 404);
    const stub = env.DEVICE.get(env.DEVICE.idFromName(device.id));
    return stub.fetch(new Request("https://device/panes", { method: "POST" }));
  }

  if (url.pathname === "/v1/get_result" && request.method === "POST") {
    const body = (await request.json()) as { device_id?: string; corr?: string; wait_ms?: number; request_id?: string };
    if (!body.device_id) return json({ error: "device_id required" }, 400);
    const device = await resolveCommandDevice(fleet, actor, body.device_id);
    if (!device) return json({ error: "not found" }, 404);
    const stub = env.DEVICE.get(env.DEVICE.idFromName(device.id));
    const q = new URLSearchParams();
    if (body.corr) q.set("corr", body.corr);
    if (body.request_id) q.set("request_id", body.request_id);
    const waitMs = clampHubWaitMs(body.wait_ms);
    if (waitMs > 0) q.set("wait_ms", String(waitMs));
    const suffix = q.toString() ? `?${q}` : "";
    return stub.fetch(
      new Request(`https://device/result${suffix}`, { headers: operatorHeaders(request) }),
    );
  }

  return null;
}

async function handlePeerSessionOperatorRequest(
  request: Request,
  env: Env,
  fleet: DurableObjectStub,
  actor: Actor,
): Promise<Response> {
  if (request.method !== "POST") return json({ error: "method not allowed" }, 405);
  if (!actor.kid) {
    return json({ error: "peer sessions require a per-account Hub token" }, 401);
  }
  const operatorId = fingerprintFromHeaders(request.headers);
  if (!operatorId) return json({ error: "X-Fleet-Operator required" }, 400);
  const url = new URL(request.url);
  const action = url.pathname.slice("/v1/plugin-peer-session/".length);
  if (!["create", "authorize", "signal", "inbox/poll", "status", "event"].includes(action)) {
    return json({ error: "not found" }, 404);
  }
  let rawBody: string;
  try {
    rawBody = await readPeerSessionControlText(request, PEER_SESSION_CONTROL_MAX_BYTES);
  } catch (error) {
    if (error instanceof PeerSessionError) return json({ error: error.message }, error.status);
    return json({ error: "invalid peer session control request" }, 400);
  }
  const body = (() => {
    try {
      return JSON.parse(rawBody) as Record<string, unknown>;
    } catch {
      return null;
    }
  })();
  if (!body || typeof body !== "object" || Array.isArray(body)) {
    return json({ error: "JSON object required" }, 400);
  }

  let sessionId: string;
  let payload: Record<string, unknown>;
  if (action === "create") {
    sessionId = String(body.session_id ?? "");
    if (!validPeerSessionId(sessionId)) {
      return json({ error: "valid session_id required" }, 400);
    }
    const protocolId = String(body.protocol_id ?? "").trim();
    const initiator = String(body.initiator ?? "");
    if (initiator !== "source" && initiator !== "target") {
      return json({ error: "initiator must be source or target" }, 400);
    }
    const sourceSpec = peerEndpointSpec(body.source, protocolId, "source");
    const targetSpec = peerEndpointSpec(body.target, protocolId, "target");
    if (!sourceSpec || !targetSpec || !samePeerProtocol(sourceSpec.protocol, targetSpec.protocol)) {
      return json(
        {
          error: "official plugins do not share the selected peer protocol",
          code: "UNSUPPORTED_PLUGIN",
        },
        409,
      );
    }
    const prepared: Array<Record<string, unknown>> = [];
    const endpointKids: Record<string, string> = {};
    for (const spec of [sourceSpec, targetSpec]) {
      const endpoint = spec.endpoint;
      if (endpoint.kind === "tool" && endpoint.id !== operatorId) {
        return json({ error: "tool endpoint must match X-Fleet-Operator" }, 403);
      }
      if (endpoint.kind === "tool") {
        prepared.push({ ...endpoint, name: "Fleet Tool" });
        continue;
      }
      const row = await resolveCommandDevice(fleet, actor, String(endpoint.id));
      if (!row) return json({ error: "not found" }, 404);
      if (!row.online) return json({ error: "device offline", code: "OFFLINE" }, 409);
      const advertised = normalizeCaps(row.caps);
      if (!advertised.includes(PEER_SESSION_PROTOCOL)) {
        return json(
          {
            error: "unsupported",
            code: "UNSUPPORTED_CAP",
            missing: PEER_SESSION_PROTOCOL,
            agentVer: row.agentVer ?? "",
            os: row.os ?? "",
          },
          409,
        );
      }
      if (row.kid) endpointKids[spec === sourceSpec ? "source" : "target"] = row.kid;
      prepared.push({ ...endpoint, id: row.id, name: row.alias || row.name || row.id });
    }
    payload = {
      session_id: sessionId,
      user_id: actor.id,
      kid: actor.kid,
      operator_id: operatorId,
      coordinator: { kind: "tool", id: operatorId, name: "Fleet Tool" },
      protocol: sourceSpec.protocol,
      initiator,
      source: prepared[0],
      target: prepared[1],
      endpoint_kids: endpointKids,
    };
  } else {
    sessionId = String(body.session_id ?? "");
    if (!validPeerSessionId(sessionId)) return json({ error: "valid session_id required" }, 400);
    const { session_id: _sessionId, ...rest } = body;
    payload = rest;
  }

  const reservation = await reservePeerSession(fleet, actor.id, sessionId);
  if (!reservation.ok) return withCors(reservation);

  const headers = new Headers({
    "content-type": "application/json",
    "x-fleet-user": actor.id,
    "x-fleet-kid": actor.kid,
    "x-peer-caller-kind": "tool",
    "x-peer-caller-id": operatorId,
  });
  const response = await env.PEER_SESSION.get(env.PEER_SESSION.idFromName(sessionId)).fetch(
    new Request(`https://peer-session/${action}`, {
      method: "POST",
      headers,
      body: JSON.stringify(payload),
    }),
  );
  const responseHeaders = new Headers(response.headers);
  for (const [key, value] of Object.entries(CORS)) responseHeaders.set(key, value);
  return new Response(response.body, { status: response.status, headers: responseHeaders });
}

/**
 * Bounded revocation tree. Every invocation makes at most REVOCATION_FANOUT
 * subrequests, so resetting a large device catalog cannot hit one Worker's
 * subrequest ceiling. A parent succeeds only after every child succeeds.
 */
export class RevocationDO implements DurableObject {
  env: Env;

  constructor(_ctx: DurableObjectState, env: Env) {
    this.env = env;
  }

  async fetch(request: Request): Promise<Response> {
    const url = new URL(request.url);
    if (url.pathname !== "/kick-tree" || request.method !== "POST") {
      return json({ error: "not found" }, 404);
    }
    const body = (await request.json().catch(() => ({}))) as {
      devices?: unknown;
      revocation?: Revocation | null;
      job?: unknown;
      node?: unknown;
    };
    const job = String(body.job ?? "");
    const node = String(body.node ?? "root");
    // Catalog IDs are durable data. Older Workers accepted names that the new
    // connection path rejects (for example Cf characters or >256 bytes). Keep
    // every stored string byte-for-byte so reset still reaches the original
    // DeviceDO. A malformed entry fails only its own leaf after siblings have
    // been attempted; it must never suppress the rest of the fleet.
    const devices: unknown[] = Array.isArray(body.devices) ? [...new Set(body.devices)] : [];
    if (!/^[a-zA-Z0-9._:-]{1,160}$/.test(job) || !/^[a-zA-Z0-9.:-]{1,160}$/.test(node)) {
      return json({ error: "invalid revocation batch" }, 400);
    }
    if (devices.length === 0) return json({ ok: true, count: 0 });

    if (devices.length <= REVOCATION_FANOUT) {
      const settled = await Promise.allSettled(
        devices.map(async (id) => {
          if (typeof id !== "string" || id.length === 0) {
            throw new Error("invalid catalog device id");
          }
          const response = await this.env.DEVICE.get(this.env.DEVICE.idFromName(id)).fetch(
            new Request("https://device/kick", {
              method: "POST",
              headers: { "content-type": "application/json" },
              body: JSON.stringify(body.revocation ?? {}),
            }),
          );
          if (!response.ok) throw new Error(`device revocation failed: ${response.status}`);
        }),
      );
      const failures = settled.filter((result) => result.status === "rejected").length;
      return failures > 0
        ? json({ error: `device revocation failed for ${failures} device(s)` }, 500)
        : json({ ok: true, count: devices.length });
    }

    const groupSize = Math.ceil(devices.length / REVOCATION_FANOUT);
    const groups: unknown[][] = [];
    for (let offset = 0; offset < devices.length; offset += groupSize) {
      groups.push(devices.slice(offset, offset + groupSize));
    }
    const settled = await Promise.allSettled(
      groups.map(async (group, index) => {
        const child = `${node}.${index}`;
        const stub = this.env.REVOCATION.get(this.env.REVOCATION.idFromName(`${job}:${child}`));
        const response = await stub.fetch(
          new Request("https://revocation/kick-tree", {
            method: "POST",
            headers: { "content-type": "application/json" },
            body: JSON.stringify({ ...body, devices: group, job, node: child }),
          }),
        );
        if (!response.ok) throw new Error(`revocation subtree failed: ${response.status}`);
      }),
    );
    const failures = settled.filter((result) => result.status === "rejected").length;
    return failures > 0
      ? json({ error: `revocation subtree failed for ${failures} branch(es)` }, 500)
      : json({ ok: true, count: devices.length });
  }
}

const DEVICE_TOKEN_SWEEP_RETRY_MS = 60_000;

async function authRevokedNotice(kid: string, priv: string): Promise<RevocationNotice> {
  const statement = await signFleetStatement({
    privatePkcs8B64: priv,
    statement: { v: 1, kind: "auth_revoked", kid, at: Date.now(), reason: "token_reset" },
  });
  return { kid, statement };
}

const KEY_REVOKED: KeyRefusal = {
  ok: false,
  status: 401,
  error: "Hub token was reset or revoked",
};

/** Agents stop retrying a dead key on HIGH_SEC, but not on a ban. */
function refuseKey(refusal: KeyRefusal): Response {
  return refusal.status === 403
    ? json({ error: refusal.error }, 403)
    : highSecJson(HIGH_SEC_KEY_MISMATCH, 401);
}

function deviceTokenNotice(row: DeviceTokenRow): Promise<RevocationNotice> {
  return authRevokedNotice(row.kid, row.priv);
}

export class FleetDO implements DurableObject {
  ctx: DurableObjectState;
  env: Env;
  private userMutationTails = new Map<string, Promise<void>>();
  private lifecycleScheduled = false;

  constructor(ctx: DurableObjectState, env: Env) {
    this.ctx = ctx;
    this.env = env;
  }

  async fetch(request: Request): Promise<Response> {
    await this.ensureFleetLifecycle();
    const url = new URL(request.url);
    if (url.pathname === "/list") {
      const user = url.searchParams.get("user");
      if (!user) return json({ error: "user required" }, 400);
      const computers = await this.list(user);
      return json({ computers });
    }
    if (url.pathname === "/device") {
      const id = url.searchParams.get("id") ?? "";
      const row = await this.ctx.storage.get<DeviceRow>(deviceCatalogKey(id));
      return json(row ?? {});
    }
    if (url.pathname === "/resolve-device") {
      const userId = url.searchParams.get("user") ?? "";
      const reference = url.searchParams.get("ref") ?? "";
      const row = await resolveCatalogDevice<DeviceRow>(this.ctx.storage, userId, reference);
      return row ? json(row) : json({ error: "not found" }, 404);
    }
    if (url.pathname === "/set-alias" && request.method === "POST") {
      const body = (await request.json().catch(() => ({}))) as {
        user_id?: unknown;
        device_id?: unknown;
        alias?: unknown;
      };
      const result = await setCatalogDeviceAlias<DeviceRow>(
        this.ctx.storage,
        String(body.user_id ?? ""),
        body.device_id,
        body.alias,
      );
      if (!result.ok) return json({ error: result.error }, result.status);
      return json({
        ok: true,
        device_id: result.device.id,
        ...(computerPublic(result.device) ?? {}),
      });
    }
    if (url.pathname === "/claim-device" && request.method === "POST") {
      const body = (await request.json().catch(() => ({}))) as DeviceRow & { kid?: string };
      const { kid = "", ...row } = body;
      return this.claimDevice(row, kid);
    }
    if (url.pathname === "/touch-device" && request.method === "POST") {
      const body = (await request.json().catch(() => ({}))) as DeviceRow & { kid?: string };
      const { kid = "", ...row } = body;
      return this.touchDevice(row, kid);
    }
    if (url.pathname === "/release-device" && request.method === "POST") {
      const body = (await request.json().catch(() => ({}))) as DeviceRow & { kid?: string };
      const { kid = "", ...row } = body;
      return this.releaseDevice(row, kid);
    }
    if (url.pathname === "/upsert" && request.method === "POST") {
      const row = (await request.json()) as DeviceRow;
      const result = await this.ctx.storage.transaction((txn) => this.writeDevice(txn, row));
      return result.ok ? json({ ok: true }) : json({ error: result.error }, result.status);
    }
    if (url.pathname === "/oauth" && request.method === "POST") {
      const body = (await request.json()) as { email?: string; provider?: string };
      return this.oauthUser(body.email ?? "", body.provider ?? "oauth");
    }
    if (url.pathname === "/oauth-pending" && request.method === "POST") {
      const body = (await request.json().catch(() => ({}))) as {
        state?: string;
        provider?: "google" | "x";
        verifier?: string;
        exp?: number;
        binding_hash?: string;
        source_hash?: string;
      };
      const state = String(body.state ?? "");
      const bindingHash = String(body.binding_hash ?? "");
      const sourceHash = String(body.source_hash ?? "");
      if (
        !/^[a-zA-Z0-9_-]{32,128}$/.test(state) ||
        (body.provider !== "google" && body.provider !== "x") ||
        !/^[a-zA-Z0-9_-]{43}$/.test(bindingHash) ||
        !/^[a-zA-Z0-9_-]{43}$/.test(sourceHash)
      ) {
        return json({ error: "bad pending" }, 400);
      }
      const now = Date.now();
      const exp = Math.min(
        Number(body.exp) || now + OAUTH_PENDING_TTL_MS,
        now + OAUTH_PENDING_TTL_MS,
      );
      if (exp <= now) return json({ error: "bad pending" }, 400);
      const pending = await this.ctx.storage.transaction(async (txn) => {
        const rows = await txn.list<OAuthPendingRow>({
          prefix: "oauth:",
          limit: OAUTH_PENDING_LIMIT + 1,
        });
        let live = 0;
        let liveForSource = 0;
        for (const [key, row] of rows) {
          if (!row || !Number.isFinite(row.exp) || row.exp <= now) {
            const meta = await txn.get<ExpiryMeta>(expiryMetaKey(FLEET_EXPIRY_NAMESPACE, key));
            if (meta?.indexKey) await txn.delete(meta.indexKey);
            await txn.delete(expiryMetaKey(FLEET_EXPIRY_NAMESPACE, key));
            await txn.delete(key);
            continue;
          }
          if (key !== `oauth:${state}`) {
            live += 1;
            if (row.sourceHash === sourceHash) liveForSource += 1;
          }
        }
        if (live >= OAUTH_PENDING_LIMIT || liveForSource >= OAUTH_PENDING_SOURCE_LIMIT) {
          return false;
        }
        const currentAlarm = await txn.getAlarm();
        if (currentAlarm == null || exp < currentAlarm) await txn.setAlarm(exp);
        const key = `oauth:${state}`;
        const metaKey = expiryMetaKey(FLEET_EXPIRY_NAMESPACE, key);
        const old = await txn.get<ExpiryMeta>(metaKey);
        if (old?.indexKey) await txn.delete(old.indexKey);
        const indexKey = expiryIndexKey(FLEET_EXPIRY_NAMESPACE, exp);
        await txn.put({
          [key]: {
            provider: body.provider,
            verifier: body.verifier,
            bindingHash,
            sourceHash,
            exp,
          } satisfies OAuthPendingRow,
          [metaKey]: { expiresAt: exp, indexKey } satisfies ExpiryMeta,
          [indexKey]: key,
        });
        return true;
      });
      if (!pending) return json({ error: "too many pending OAuth attempts" }, 429);
      return json({ ok: true });
    }
    if (url.pathname === "/oauth-pending" && request.method === "GET") {
      const state = url.searchParams.get("state") ?? "";
      const bindingHash = url.searchParams.get("binding_hash") ?? "";
      if (!/^[a-zA-Z0-9_-]{32,128}$/.test(state) || !/^[a-zA-Z0-9_-]{43}$/.test(bindingHash)) {
        return json({ error: "missing" }, 404);
      }
      const key = `oauth:${state}`;
      const row = await getExpiring<OAuthPendingRow>(
        this.ctx.storage,
        FLEET_EXPIRY_NAMESPACE,
        key,
        (value, now) => Math.min(Number(value?.exp) || now, now + OAUTH_PENDING_TTL_MS),
      );
      if (!row || row.exp <= Date.now() || row.bindingHash !== bindingHash) {
        if (row?.exp && row.exp <= Date.now()) {
          await deleteExpiring(this.ctx.storage, FLEET_EXPIRY_NAMESPACE, key);
        }
        return json({ error: "missing" }, 404);
      }
      await deleteExpiring(this.ctx.storage, FLEET_EXPIRY_NAMESPACE, key);
      return json({ provider: row.provider, verifier: row.verifier, exp: row.exp });
    }
    if ((url.pathname === "/register" || url.pathname === "/login") && request.method === "POST") {
      return json({ error: "email login disabled" }, 404);
    }
    if (url.pathname === "/logout" && request.method === "POST") {
      const sid = cookie(request, "fleet_session");
      if (sid) await deleteExpiring(this.ctx.storage, FLEET_EXPIRY_NAMESPACE, `sess:${sid}`);
      return json({ ok: true });
    }
    if (url.pathname === "/resolve") {
      return json((await this.resolve(request)) ?? {});
    }
    if (url.pathname === "/challenge" && request.method === "GET") {
      return this.challenge(url.searchParams.get("kid") ?? "", url.searchParams.get("aud") ?? "");
    }
    if (url.pathname.startsWith("/trust/") && request.method === "POST") {
      return this.trustRequest(url.pathname.slice("/trust/".length), await request.json());
    }
    if (url.pathname === "/resolve-ticket" && request.method === "POST") {
      const body = (await request.json()) as { ticket?: string };
      return this.resolveTicket(body.ticket);
    }
    if (url.pathname === "/resolve-wrap" && request.method === "POST") {
      const body = (await request.json()) as { kid?: string; wrap?: string };
      return this.resolveWrap(body.kid ?? "", body.wrap ?? "");
    }
    if (url.pathname === "/resolve-bearer" && request.method === "POST") {
      const body = (await request.json()) as { token?: string };
      return this.resolveBearer(body.token ?? "");
    }
    if (url.pathname === "/validate-mcp" && request.method === "POST") {
      const body = (await request.json()) as { id?: string; kid?: string };
      return this.validateMcp(body.id ?? "", body.kid ?? "");
    }
    if (url.pathname === "/rtc-ticket" && request.method === "POST") {
      const body = (await request.json().catch(() => ({}))) as Record<string, unknown>;
      return this.rtcTicket(body);
    }
    if (url.pathname === "/peer-session-ticket" && request.method === "POST") {
      const body = (await request.json().catch(() => ({}))) as { record?: PeerSessionRecord };
      return this.peerSessionTicket(body.record);
    }
    if (url.pathname === "/peer-session-reserve" && request.method === "POST") {
      const body = (await request.json().catch(() => ({}))) as {
        user_id?: unknown;
        session_id?: unknown;
      };
      return this.reservePeerSession(String(body.user_id ?? ""), String(body.session_id ?? ""));
    }
    if (url.pathname === "/token-meta") {
      const userId = url.searchParams.get("user") ?? "";
      const user = await this.userById(userId);
      if (!user) return json({ error: "unauthorized" }, 401);
      const banned = rejectIfBanned(user);
      if (banned) return json({ error: banned.error }, banned.status);
      return json({
        hasToken: Boolean(user.tokenHash),
        prefix: user.tokenPrefix ?? "",
        createdAt: user.tokenAt ?? 0,
      });
    }
    if (url.pathname === "/device-tokens") {
      return this.listDeviceTokens(url.searchParams.get("user") ?? "");
    }
    if (url.pathname === "/device-token-issue" && request.method === "POST") {
      const body = await request.json().catch(() => null);
      if (!body) return json({ error: "invalid json" }, 400);
      return this.issueDeviceToken(
        url.searchParams.get("user") ?? "",
        url.searchParams.get("aud") ?? "",
        body,
      );
    }
    if (url.pathname === "/device-token-revoke" && request.method === "POST") {
      return this.revokeDeviceTokens(
        url.searchParams.get("user") ?? "",
        url.searchParams.get("kid"),
      );
    }
    if (url.pathname === "/ops-catalog") {
      return json({ users: await this.listOpsUsers(), devices: await this.listOpsDevices() });
    }
    if (url.pathname === "/ops-banned" && request.method === "POST") {
      const body = (await request.json()) as { id?: string; banned?: boolean };
      const row = await this.setUserBanned(body.id ?? "", body.banned);
      if (!row) return json({ error: "not found" }, 404);
      return json(row);
    }
    if (url.pathname === "/token-issue" && request.method === "POST") {
      const userId = url.searchParams.get("user") ?? "";
      const aud = url.searchParams.get("aud") ?? "";
      return this.withUserMutationLock(userId, async () => {
        // Read inside the lock. Two reset requests must never operate on the
        // same stale UserRow or the later one can miss sockets authenticated by
        // the token minted by the earlier one.
        const user = await this.userById(userId);
        if (!user) return json({ error: "unauthorized" }, 401);
        const banned = rejectIfBanned(user);
        if (banned) return json({ error: banned.error }, banned.status);
        const revocation = await this.beginTokenRevocation(user);
        const derived = await this.deviceTokens(user.id);
        if (revocation) revocation.derived = await Promise.all(derived.map(deviceTokenNotice));
        // A live RTC channel bypasses the hub data path, so revocation is not
        // complete until every device DO has closed its control socket. Keep the
        // old signing key for a retry if a kick fails; the revoked marker already
        // prevents all new authentication with it.
        await this.kickUserDevices(user.id, revocation);
        await this.revokeToken(user);
        await this.forgetDeviceTokens(user.id, derived);
        const minted = await mintTokenV1({ aud });
        user.tokenHash = minted.hash;
        user.tokenPrefix = minted.prefix;
        user.tokenAt = Date.now();
        user.kid = minted.kid;
        user.pub = minted.pub;
        user.priv = minted.priv;
        await this.ctx.storage.put(`u:${user.email}`, user);
        await this.ctx.storage.put(`id:${user.id}`, user.email);
        await this.ctx.storage.put(`tok:${minted.hash}`, user.id);
        await this.ctx.storage.put(`kid:${minted.kid}`, user.id);
        return json({ token: minted.raw, prefix: minted.prefix });
      });
    }
    return json({ error: "not found" }, 404);
  }

  async alarm(): Promise<void> {
    const now = Date.now();
    const migration = await adoptLegacyExpiryRows(
      this.ctx.storage,
      FLEET_EXPIRY_NAMESPACE,
      [
        {
          prefix: "sess:",
          expiresAt: (value, observedAt) => {
            if (value && typeof value === "object" && !Array.isArray(value)) {
              const row = value as Partial<FleetSessionRow>;
              const absolute = Number(row.issuedAt) + FLEET_SESSION_MAX_AGE_MS;
              const idle = Number(row.lastSeenAt) + FLEET_SESSION_IDLE_MS;
              if (Number.isFinite(absolute) && Number.isFinite(idle))
                return Math.min(absolute, idle);
            }
            return observedAt + FLEET_SESSION_MAX_AGE_MS;
          },
        },
        {
          prefix: "oauth:",
          expiresAt: (value, observedAt) => {
            const exp = Number(
              value && typeof value === "object" && !Array.isArray(value)
                ? (value as { exp?: unknown }).exp
                : 0,
            );
            return Number.isFinite(exp) && exp > 0
              ? Math.min(exp, observedAt + OAUTH_PENDING_TTL_MS)
              : observedAt + 1;
          },
        },
      ],
      now,
    );
    const nextExpiry = await sweepExpiryIndex(this.ctx.storage, FLEET_EXPIRY_NAMESPACE, now);
    const next = Math.min(
      migration.pending ? now + 1 : migration.nextReconcileAt,
      nextExpiry || Number.POSITIVE_INFINITY,
      await this.sweepDeviceTokens(now),
    );
    await this.ctx.storage.setAlarm(next);
  }

  private trust(): TrustAccounts {
    const storage = this.ctx.storage;
    return new TrustAccounts(
      storage,
      {
        get: (key) =>
          getExpiring(storage, FLEET_EXPIRY_NAMESPACE, key, (_value, now) => now + 60_000),
        put: (key, value, at) => putExpiring(storage, FLEET_EXPIRY_NAMESPACE, key, value, at),
      },
      configuredOrigin(this.env),
    );
  }

  private async trustRequest(action: string, value: unknown): Promise<Response> {
    const { body, user_id = "", kid = "" } = value as {
      body: Record<string, unknown>;
      user_id?: string;
      kid?: string;
    };
    const trust = this.trust();
    try {
      if (action === "cert") return json(await trust.certificate(body.root, body.key));
      if (action === "request") {
        await trust.requestJoin(body);
        return json({ ok: true });
      }
      if (action === "login") {
        const { userId, ...reply } = await trust.login(body);
        const banned = rejectIfBanned(await this.userById(userId));
        return banned ? json({ error: banned.error }, banned.status) : json(reply);
      }
      if (action === "root") {
        return await this.withUserMutationLock(user_id, async () =>
          json(await trust.link(user_id, body)),
        );
      }
      // Everything below was called with an operator key of this root.
      const { root } = parseSignedKid(kid);
      if (!root) return json({ error: "operator key required" }, 403);
      if (action === "certs") {
        await trust.addCertificates(root, body.certs);
        return json({ ok: true });
      }
      if (action === "requests") return json({ requests: await trust.joinRequests(root) });
      if (action === "device") {
        const row = await resolveCatalogDevice<DeviceRow>(
          this.ctx.storage,
          user_id,
          String(body.device_id ?? ""),
        );
        if (!row) return json({ error: "not found" }, 404);
        if (!signedKid(row.kid)) return json({ id: row.id, signed: false });
        return json({ id: row.id, signed: true, ...(await trust.device(row.kid)) });
      }
      if (action === "revocations") {
        return await this.withUserMutationLock(user_id, () => this.revokeKeys(user_id, root, body));
      }
    } catch (error) {
      if (error instanceof TrustError) return json({ error: error.message }, error.status);
      throw error;
    }
    return json({ error: "not found" }, 404);
  }

  /** Stores the list, disconnects what it revokes, and tells everybody else. */
  private async revokeKeys(
    userId: string,
    root: string,
    body: Record<string, unknown>,
  ): Promise<Response> {
    const gone = await this.trust().revoke(root, body.revocations);
    const failed: string[] = [];
    for (const device of await listCatalogDevices<DeviceRow>(this.ctx.storage, userId)) {
      if (!signedKid(device.kid) || !device.online) continue;
      const { enrol, key } = parseSignedKid(device.kid);
      const revoked = gone.has(enrol) || gone.has(key);
      const response = await this.env.DEVICE.get(this.env.DEVICE.idFromName(device.id)).fetch(
        new Request(`https://device/${revoked ? "kick" : "revocations"}`, {
          method: "POST",
          headers: { "content-type": "application/json" },
          body: JSON.stringify(
            revoked ? { kid: device.kid, only: true } : { list: body.revocations },
          ),
        }),
      );
      if (!response.ok) failed.push(device.id);
    }
    return json({ ok: true, failed });
  }

  private async resolveTicket(ticket: unknown): Promise<Response> {
    const row: Ticket | null = await this.trust().ticket(ticket);
    const actor = row && (await this.principal(this.ctx.storage, row.kid));
    if (!actor) return json({ error: "login expired" }, 401);
    if (!actor.ok) return json({ error: actor.error }, actor.status);
    const { user, role } = actor;
    return json({ id: user.id, email: user.email, kid: row.kid, role, deviceId: row.deviceId });
  }

  /** Who a key acts for, and whether it may control or only connect a machine. */
  private async principal(
    storage: DeviceCatalogAccess,
    kid: string,
    userId?: string,
  ): Promise<Principal> {
    if (!kid) return KEY_REVOKED;
    if (signedKid(kid)) {
      const owner = await TrustAccounts.owner(storage as DurableObjectStorage, kid);
      if (!owner || (userId && owner.userId !== userId)) return KEY_REVOKED;
      const email = await storage.get<string>(`id:${owner.userId}`);
      const user = email ? await storage.get<UserRow>(`u:${email}`) : undefined;
      if (!user) return KEY_REVOKED;
      const banned = rejectIfBanned(user);
      if (banned) return { ok: false, ...banned };
      return { ok: true, user, role: owner.role === "device" ? "device" : "owner" };
    }
    let token: DeviceTokenRow | undefined;
    let id = userId || (await storage.get<string>(`kid:${kid}`));
    if (!id) {
      token = await storage.get<DeviceTokenRow>(deviceTokenKey(kid));
      id = token?.userId;
    }
    const email = id ? await storage.get<string>(`id:${id}`) : undefined;
    const user = email ? await storage.get<UserRow>(`u:${email}`) : undefined;
    if (!user || user.id !== id) return KEY_REVOKED;
    const banned = rejectIfBanned(user);
    if (banned) return { ok: false, ...banned };
    // Checking the main key also covers tokens derived from it mid-reset.
    if (!user.kid || !user.priv || !user.tokenHash) return KEY_REVOKED;
    if (await storage.get(`revoked:${user.kid}`)) return KEY_REVOKED;
    if (user.kid === kid) {
      const key = { kid, pub: user.pub, priv: user.priv, tokenHash: user.tokenHash };
      return { ok: true, user, role: "owner", key };
    }
    token ??= await storage.get<DeviceTokenRow>(deviceTokenKey(kid));
    if (!deviceTokenLive(token, user.kid) || token.userId !== user.id) return KEY_REVOKED;
    return { ok: true, user, role: "device", key: token, token };
  }

  private async deviceTokens(userId: string): Promise<DeviceTokenRow[]> {
    const kids = (await this.ctx.storage.get<string[]>(deviceTokenIndexKey(userId))) ?? [];
    const rows = await Promise.all(
      kids.map((kid) => this.ctx.storage.get<DeviceTokenRow>(deviceTokenKey(kid))),
    );
    return rows.filter((row): row is DeviceTokenRow => Boolean(row));
  }

  private async listDeviceTokens(userId: string): Promise<Response> {
    const user = await this.userById(userId);
    if (!user) return json({ error: "unauthorized" }, 401);
    const banned = rejectIfBanned(user);
    if (banned) return json({ error: banned.error }, banned.status);
    const devices = await listCatalogDevices<DeviceRow>(this.ctx.storage, userId);
    const tokens = (await this.deviceTokens(userId))
      .filter((row) => row.revokedAt || deviceTokenLive(row, user.kid))
      .map((row) => publicDeviceToken(row, devices));
    return json({ tokens, limit: DEVICE_TOKEN_LIMIT });
  }

  private async issueDeviceToken(userId: string, aud: string, body: unknown): Promise<Response> {
    const wanted = parseDeviceTokenRequest(body);
    if (!wanted.ok) return json({ error: wanted.error }, 400);
    return this.withUserMutationLock(userId, async () => {
      const user = await this.userById(userId);
      if (!user) return json({ error: "unauthorized" }, 401);
      const banned = rejectIfBanned(user);
      if (banned) return json({ error: banned.error }, banned.status);
      if (!user.kid || !user.tokenHash) {
        return json({ error: "create the main hub token first" }, 409);
      }
      const rows = await this.deviceTokens(userId);
      if (rows.filter((row) => deviceTokenLive(row, user.kid)).length >= DEVICE_TOKEN_LIMIT) {
        return json({ error: `at most ${DEVICE_TOKEN_LIMIT} machine tokens per account` }, 409);
      }
      const minted = await mintTokenV1({ aud, kidPrefix: DEVICE_TOKEN_KID_PREFIX });
      const row: DeviceTokenRow = {
        kid: minted.kid,
        userId,
        parentKid: user.kid,
        pub: minted.pub,
        priv: minted.priv,
        tokenHash: minted.hash,
        prefix: minted.prefix,
        label: wanted.label,
        createdAt: Date.now(),
        expiresAt: wanted.expiresAt,
        lastUsedAt: 0,
        replaceDevices: wanted.replaceDevices,
      };
      await this.ctx.storage.transaction(async (txn) => {
        await txn.put(deviceTokenKey(row.kid), row);
        await txn.put(deviceTokenIndexKey(userId), [...rows.map((item) => item.kid), row.kid]);
        if (row.expiresAt) await txn.put(deviceTokenExpiryKey(row.expiresAt, row.kid), userId);
      });
      if (row.expiresAt) await scheduleEarlierAlarm(this.ctx.storage, row.expiresAt);
      return json({ token: minted.raw, ...publicDeviceToken(row) });
    });
  }

  /** One token, or every token of the account when kid is null. */
  private async revokeDeviceTokens(userId: string, kid: string | null): Promise<Response> {
    return this.withUserMutationLock(userId, async () => {
      const rows = (await this.deviceTokens(userId)).filter((row) => !kid || row.kid === kid);
      if (kid && rows.length === 0) return json({ error: "not found" }, 404);
      // Every key dies before the first disconnect, which can fail and be retried.
      for (const row of rows) {
        row.revokedAt ??= Date.now();
        await this.ctx.storage.put(deviceTokenKey(row.kid), row);
      }
      const devices = await listCatalogDevices<DeviceRow>(this.ctx.storage, userId);
      for (const row of rows) {
        await this.kickDevices(
          devices.filter((device) => device.kid === row.kid).map((device) => device.id),
          { ...(await deviceTokenNotice(row)), only: true },
        );
        await this.forgetDeviceTokens(userId, [row]);
      }
      return json({ ok: true, revoked: rows.length });
    });
  }

  private async forgetDeviceTokens(userId: string, rows: DeviceTokenRow[]): Promise<void> {
    if (rows.length === 0) return;
    const gone = new Set(rows.map((row) => row.kid));
    for (const row of rows) {
      const live = (await this.ctx.storage.get<string[]>(`chals:${row.kid}`)) ?? [];
      await Promise.all(live.map((nonce) => this.ctx.storage.delete(`chal:${nonce}`)));
      await this.ctx.storage.delete(`chals:${row.kid}`);
      if (row.expiresAt) {
        await this.ctx.storage.delete(deviceTokenExpiryKey(row.expiresAt, row.kid));
      }
      await this.ctx.storage.delete(deviceTokenKey(row.kid));
    }
    const key = deviceTokenIndexKey(userId);
    const kids = (await this.ctx.storage.get<string[]>(key)) ?? [];
    await this.ctx.storage.put(
      key,
      kids.filter((kid) => !gone.has(kid)),
    );
  }

  /**
   * An expired key already fails every check. This also closes sockets it left
   * open, since a direct RTC channel does not pass through the hub.
   */
  private async sweepDeviceTokens(now: number): Promise<number> {
    const due = await this.ctx.storage.list<string>({
      prefix: DEVICE_TOKEN_EXPIRY_PREFIX,
      limit: DEVICE_TOKEN_LIMIT,
    });
    let next = Number.POSITIVE_INFINITY;
    for (const [key, userId] of due) {
      const at = deviceTokenExpiryAt(key);
      if (at > now) return Math.min(next, at);
      const kid = key.slice(key.indexOf(":", DEVICE_TOKEN_EXPIRY_PREFIX.length) + 1);
      try {
        const response = await this.revokeDeviceTokens(userId, kid);
        if (response.status === 404) await this.ctx.storage.delete(key);
      } catch {
        next = now + DEVICE_TOKEN_SWEEP_RETRY_MS;
      }
    }
    return due.size === DEVICE_TOKEN_LIMIT ? Math.min(next, now + 1_000) : next;
  }

  private async ensureFleetLifecycle(): Promise<void> {
    if (this.lifecycleScheduled) return;
    try {
      await ensureExpiryLifecycle(this.ctx.storage, FLEET_EXPIRY_NAMESPACE);
      this.lifecycleScheduled = true;
    } catch (error) {
      this.lifecycleScheduled = false;
      throw error;
    }
  }

  async claimDevice(row: DeviceRow, kid: string): Promise<Response> {
    if (!validDeviceId(row.id) || !row.userId || !kid || !validConnectionId(row.connectionId)) {
      return json({ error: "device claim requires id, user, kid, and connection" }, 401);
    }
    const result = await this.ctx.storage.transaction(async (txn) => {
      const actor = await this.principal(txn, kid, row.userId);
      if (!actor.ok) return actor;
      const { token } = actor;
      if (!(await this.mayBindDevice(txn, row.id, kid, row.userId!, token))) {
        // The agent keeps retrying, so write only what is new.
        if (token && token.refusedDevice !== row.id) {
          await txn.put(deviceTokenKey(kid), { ...token, refusedDevice: row.id });
        }
        return { ok: false as const, status: 409, error: DEVICE_BOUND, code: DEVICE_BOUND_CODE };
      }
      const written = await this.writeDevice(txn, { ...row, kid });
      if (written.ok && token) {
        // One use, so a machine later moved elsewhere cannot be taken back.
        const replaceDevices = token.replaceDevices.filter((id) => id !== row.id);
        await txn.put(deviceTokenKey(kid), {
          ...token,
          replaceDevices,
          refusedDevice: undefined,
          lastUsedAt: Date.now(),
        });
      }
      return written;
    });
    if (result.ok) return json({ ok: true });
    const code = "code" in result ? { code: result.code } : {};
    return json({ error: result.error, ...code }, result.status);
  }

  /**
   * A machine token must not impersonate another machine and receive its
   * commands. An id whose last key is dead is free, so replacing a revoked or
   * expired token on the same machine needs no extra step.
   */
  private async mayBindDevice(
    txn: DeviceCatalogAccess,
    deviceId: string,
    kid: string,
    userId: string,
    token?: DeviceTokenRow,
  ): Promise<boolean> {
    const prev = await txn.get<DeviceRow>(deviceCatalogKey(deviceId));
    if (!prev || prev.kid === kid) return true;
    if (signedKid(prev.kid)) {
      // The same machine may come back with another machine token. An old token
      // or a second machine may not take the place of a living key.
      const sameKey = signedKid(kid) && parseSignedKid(kid).key === parseSignedKid(prev.kid).key;
      return sameKey || !(await this.principal(txn, prev.kid, userId)).ok;
    }
    if (!token || token.replaceDevices.includes(deviceId)) return true;
    if (!prev.kid) return false;
    return !(await this.principal(txn, prev.kid, token.userId)).ok;
  }

  async touchDevice(row: DeviceRow, kid: string): Promise<Response> {
    if (!validDeviceId(row.id) || !row.userId || !kid || !validConnectionId(row.connectionId)) {
      return json({ error: "device touch requires id, user, kid, and connection" }, 401);
    }
    const result = await this.ctx.storage.transaction(async (txn) => {
      const actor = await this.principal(txn, kid, row.userId);
      if (!actor.ok) return actor;
      const current = await txn.get<DeviceRow>(deviceCatalogKey(row.id));
      if (!current || current.userId !== row.userId) {
        return { ok: false as const, status: 404, error: "not found" };
      }
      if (current.connectionId && current.connectionId !== row.connectionId) {
        return { ok: false as const, status: 409, error: "stale device connection" };
      }
      return this.writeDevice(txn, { ...row, kid, online: true });
    });
    return result.ok ? json({ ok: true }) : json({ error: result.error }, result.status);
  }

  async releaseDevice(row: DeviceRow, kid: string): Promise<Response> {
    if (!validDeviceId(row.id) || !row.userId || !kid || !validConnectionId(row.connectionId)) {
      return json({ error: "device release requires id, user, kid, and connection" }, 401);
    }
    const result = await this.ctx.storage.transaction(async (txn) => {
      const current = await txn.get<DeviceRow>(deviceCatalogKey(row.id));
      if (!current || current.userId !== row.userId) {
        return { ok: false as const, status: 404, error: "not found" };
      }
      if (current.connectionId !== row.connectionId) {
        return { ok: true as const, stale: true };
      }
      await storeCatalogDevice(txn, {
        ...current,
        online: false,
        lastSeen: Date.now(),
      });
      return { ok: true as const, stale: false };
    });
    return result.ok
      ? json({ ok: true, stale: result.stale })
      : json({ error: result.error }, result.status);
  }

  async writeDevice(
    storage: DeviceCatalogAccess,
    row: DeviceRow,
  ): Promise<{ ok: true; device: DeviceRow } | { ok: false; status: 400 | 409; error: string }> {
    if (!validDeviceId(row.id))
      return { ok: false, status: 400, error: "valid device id required" };
    const prev = await storage.get<DeviceRow>(deviceCatalogKey(row.id));
    if (deviceOwnerConflict(prev?.userId, row.userId)) {
      return { ok: false, status: 409, error: "taken" };
    }
    if (!prev && row.userId) {
      const aliasOwner = await resolveCatalogDeviceInTransaction<DeviceRow>(storage, row.userId, row.id);
      if (aliasOwner && aliasOwner.id !== row.id) {
        return { ok: false, status: 409, error: "device id conflicts with alias" };
      }
    }
    const next: DeviceRow = { ...prev, ...row, id: row.id };
    if (prev?.userId && !row.userId) next.userId = prev.userId;
    await storeCatalogDevice(storage, next);
    return { ok: true, device: next };
  }

  async list(userId: string): Promise<DeviceRow[]> {
    const rows = await listCatalogDevices<DeviceRow>(this.ctx.storage, userId);
    rows.sort((a, b) => Number(b.online) - Number(a.online) || b.lastSeen - a.lastSeen);
    return rows.map((r) => ({
      id: r.id,
      alias: r.alias,
      name: r.name,
      os: r.os,
      online: r.online,
      lastSeen: r.lastSeen,
      agentVer: r.agentVer,
      caps: normalizeCaps(r.caps),
      permit: normalizePermit(r.permit),
    }));
  }

  private async reservePeerSession(userId: string, sessionId: string): Promise<Response> {
    if (!/^[a-zA-Z0-9._:@-]{1,128}$/.test(userId) || !validPeerSessionId(sessionId)) {
      return json({ error: "invalid peer session reservation" }, 400);
    }

    const now = Date.now();
    const key = `peer-session-reservations:${userId}`;
    const result = await this.ctx.storage.transaction(async (txn) => {
      const stored = await txn.get<PeerSessionReservation[]>(key);
      const current = (Array.isArray(stored) ? stored : []).filter(
        (item): item is PeerSessionReservation =>
          Boolean(
            item &&
            validPeerSessionId(item.sessionId) &&
            Number.isFinite(item.expiresAt) &&
            item.expiresAt > now,
          ),
      );
      const known = current.find((item) => item.sessionId === sessionId);
      if (known) {
        if (!Array.isArray(stored) || current.length !== stored.length) {
          await txn.put(key, current);
        }
        return { ok: true as const, replay: true, expiresAt: known.expiresAt };
      }
      if (current.length >= PEER_SESSION_ACCOUNT_LIMIT) {
        if (!Array.isArray(stored) || current.length !== stored.length) {
          await txn.put(key, current);
        }
        return {
          ok: false as const,
          retryAfterMs: Math.max(1, Math.min(...current.map((item) => item.expiresAt)) - now),
        };
      }
      const expiresAt = now + PEER_SESSION_TTL_MS;
      await txn.put(key, [...current, { sessionId, expiresAt }]);
      return { ok: true as const, replay: false, expiresAt };
    });

    if (!result.ok) {
      const response = json(
        {
          error: "too many peer sessions",
          code: "PEER_SESSION_LIMIT",
          limit: PEER_SESSION_ACCOUNT_LIMIT,
          retry_after_ms: result.retryAfterMs,
        },
        429,
      );
      response.headers.set(
        "retry-after",
        String(Math.max(1, Math.ceil(result.retryAfterMs / 1000))),
      );
      return response;
    }
    return json({
      ok: true,
      session_id: sessionId,
      replay: result.replay,
      expires_at: result.expiresAt,
    });
  }

  async resolve(request: Request): Promise<Actor | null> {
    const sid = cookie(request, "fleet_session");
    if (sid) {
      const key = `sess:${sid}`;
      const stored = await this.ctx.storage.get<string | FleetSessionRow>(key);
      const now = Date.now();
      const row: FleetSessionRow | null =
        typeof stored === "string"
          ? { userId: stored, issuedAt: now, lastSeenAt: now }
          : stored &&
              typeof stored.userId === "string" &&
              Number.isFinite(stored.issuedAt) &&
              Number.isFinite(stored.lastSeenAt)
            ? stored
            : null;
      if (!row) {
        if (stored !== undefined) {
          await deleteExpiring(this.ctx.storage, FLEET_EXPIRY_NAMESPACE, key);
        }
        return null;
      }
      const deadline = Math.min(
        row.issuedAt + FLEET_SESSION_MAX_AGE_MS,
        row.lastSeenAt + FLEET_SESSION_IDLE_MS,
      );
      if (deadline <= now) {
        await deleteExpiring(this.ctx.storage, FLEET_EXPIRY_NAMESPACE, key);
        return null;
      }
      const email = await this.ctx.storage.get<string>(`id:${row.userId}`);
      const user = email ? await this.ctx.storage.get<UserRow>(`u:${email}`) : null;
      if (!user) {
        await deleteExpiring(this.ctx.storage, FLEET_EXPIRY_NAMESPACE, key);
        return null;
      }
      if (typeof stored === "string" || now - row.lastSeenAt >= FLEET_SESSION_TOUCH_MS) {
        const next = { ...row, lastSeenAt: now };
        await putExpiring(
          this.ctx.storage,
          FLEET_EXPIRY_NAMESPACE,
          key,
          next,
          Math.min(next.issuedAt + FLEET_SESSION_MAX_AGE_MS, now + FLEET_SESSION_IDLE_MS),
        );
      } else if (!(await this.ctx.storage.get(expiryMetaKey(FLEET_EXPIRY_NAMESPACE, key)))) {
        await putExpiring(this.ctx.storage, FLEET_EXPIRY_NAMESPACE, key, row, deadline);
      }
      if (user) {
        return { id: user.id, email: user.email, banned: Boolean(user.banned) };
      }
    }
    return null;
  }

  async challenge(kid: string, aud: string): Promise<Response> {
    const origin = hubOrigin(aud);
    if (!kid || !origin) return highSecJson(HIGH_SEC_KEY_MISMATCH, 401);
    const actor = await this.principal(this.ctx.storage, kid);
    if (!actor.ok) return refuseKey(actor);
    const { user, key } = actor;
    if (!key) return refuseKey(KEY_REVOKED);
    const nonce = [...crypto.getRandomValues(new Uint8Array(32))]
      .map((b) => b.toString(16).padStart(2, "0"))
      .join("");
    const exp = Date.now() + CHALLENGE_TTL_MS;
    const live = (await this.ctx.storage.get<string[]>(`chals:${kid}`)) ?? [];
    const { list, dropped } = nextChallengeList(live, nonce);
    await Promise.all(dropped.map((n) => this.ctx.storage.delete(`chal:${n}`)));
    await this.ctx.storage.put(`chal:${nonce}`, { kid, userId: user.id, exp });
    await this.ctx.storage.put(`chals:${kid}`, list);
    const sig = await signChallenge({ privatePkcs8B64: key.priv, aud: origin, kid, nonce });
    if (!(await this.principal(this.ctx.storage, kid)).ok)
      return highSecJson(HIGH_SEC_KEY_MISMATCH, 401);
    return json({ nonce, kid, aud: origin, exp, sig });
  }

  async resolveWrap(kid: string, wrap: string): Promise<Response> {
    if (!kid || !wrap) return highSecJson(HIGH_SEC_KEY_MISMATCH, 401);
    const actor = await this.principal(this.ctx.storage, kid);
    if (!actor.ok) return refuseKey(actor);
    const { user, key } = actor;
    if (!key) return refuseKey(KEY_REVOKED);
    let opened: { sec: string; nonce: string };
    try {
      opened = await unwrapAuth({ privatePkcs8B64: key.priv, wrapB64: wrap });
    } catch {
      return highSecJson(HIGH_SEC_KEY_MISMATCH, 401);
    }
    const chal = await this.ctx.storage.get<{ kid: string; userId: string; exp: number }>(
      `chal:${opened.nonce}`,
    );
    await this.ctx.storage.delete(`chal:${opened.nonce}`);
    const live = (await this.ctx.storage.get<string[]>(`chals:${kid}`)) ?? [];
    await this.ctx.storage.put(`chals:${kid}`, dropChallengeNonce(live, opened.nonce));
    if (!chal || chal.kid !== kid || chal.userId !== user.id || chal.exp < Date.now()) {
      return highSecJson(HIGH_SEC_HANDSHAKE, 401);
    }
    const hash = await hashHubToken(opened.sec);
    if (hash !== key.tokenHash || !(await this.principal(this.ctx.storage, kid)).ok)
      return highSecJson(HIGH_SEC_KEY_MISMATCH, 401);
    return json({ id: user.id, email: user.email, kid, role: actor.role });
  }

  async resolveBearer(token: string): Promise<Response> {
    let claims: Awaited<ReturnType<typeof verifyTokenV1>>;
    try {
      claims = await verifyTokenV1(token);
    } catch (error) {
      return highSecJson(error instanceof Error ? error.message : HIGH_SEC_UPGRADE, 401);
    }
    const origin = configuredOrigin(this.env);
    if (claims.aud !== origin) return highSecJson(audMismatch(claims.aud, origin), 401);
    const hash = await hashHubToken(claims.sec);
    const actor = await this.principal(this.ctx.storage, claims.kid);
    if (!actor.ok) return refuseKey(actor);
    if (actor.key?.pub !== claims.pub || actor.key?.tokenHash !== hash) {
      return highSecJson(HIGH_SEC_KEY_MISMATCH, 401);
    }
    // Bearer is the MCP transport, which is control access.
    if (actor.role === "device") {
      return json({ error: DEVICE_TOKEN_DENIED, code: DEVICE_TOKEN_CODE }, 403);
    }
    const { user } = actor;
    return json({ id: user.id, email: user.email, kid: claims.kid });
  }

  async validateMcp(userId: string, kid: string): Promise<Response> {
    if (signedKid(kid)) {
      const actor = await this.principal(this.ctx.storage, kid, userId);
      if (!actor.ok) return json({ error: actor.error }, actor.status);
      if (actor.role !== "owner") return json({ error: DEVICE_TOKEN_DENIED }, 403);
      return json({ id: actor.user.id, email: actor.user.email });
    }
    const user = userId ? await this.userById(userId) : null;
    const banned = rejectIfBanned(user);
    if (banned) return json({ error: banned.error }, banned.status);
    if (
      !user ||
      !kid ||
      user.kid !== kid ||
      !user.tokenHash ||
      (await this.ctx.storage.get(`revoked:${kid}`))
    ) {
      return json({ error: "Hub token was reset or revoked" }, 401);
    }
    return json({ id: user.id, email: user.email });
  }

  async rtcTicket(body: Record<string, unknown>): Promise<Response> {
    const userId = String(body.user_id ?? "");
    const kid = String(body.kid ?? "");
    const user = userId ? await this.userById(userId) : null;
    const banned = rejectIfBanned(user);
    if (banned) return json({ error: banned.error }, banned.status);
    if (
      !user?.priv ||
      !kid ||
      user.kid !== kid ||
      !user.tokenHash ||
      (await this.ctx.storage.get(`revoked:${kid}`))
    ) {
      return json({ error: "Hub token was reset or revoked" }, 401);
    }
    const now = Date.now();
    const statement = {
      v: 1,
      kind: "rtc_session",
      sid: String(body.sid ?? ""),
      kid,
      device_id: String(body.device_id ?? ""),
      operator_id: String(body.operator_id ?? ""),
      offer_fp: String(body.offer_fp ?? ""),
      answer_fp: String(body.answer_fp ?? ""),
      iat: now,
      exp: Math.min(Number(body.exp) || now + RTC_SIGNAL_TTL_MS, now + RTC_SIGNAL_TTL_MS),
    };
    if (
      !validRtcSid(statement.sid) ||
      !statement.device_id ||
      !statement.operator_id ||
      !validRtcFingerprint(statement.offer_fp) ||
      !validRtcFingerprint(statement.answer_fp) ||
      statement.exp <= statement.iat
    ) {
      return json({ error: "invalid RTC ticket" }, 400);
    }
    const ticket = await signFleetStatement({ privatePkcs8B64: user.priv, statement });
    const deviceKid = String(body.device_kid ?? "") || kid;
    if (deviceKid === kid) return json({ statement: ticket, device_statement: ticket });
    // Each side verifies the ticket with its own token, so a machine on a
    // derived token needs the same statement under its own key.
    const device = await this.principal(this.ctx.storage, deviceKid, userId);
    if (!device.ok) return json({ error: device.error }, device.status);
    return json({
      statement: ticket,
      device_statement: await signFleetStatement({
        privatePkcs8B64: device.key.priv,
        statement: { ...statement, kid: deviceKid },
      }),
    });
  }

  async peerSessionTicket(record?: PeerSessionRecord): Promise<Response> {
    if (!record?.userId || !record.kid) return json({ error: "invalid peer session ticket" }, 400);
    const user = await this.userById(record.userId);
    const banned = rejectIfBanned(user);
    if (banned) return json({ error: banned.error }, banned.status);
    if (
      !user?.priv ||
      user.kid !== record.kid ||
      !user.tokenHash ||
      (await this.ctx.storage.get(`revoked:${record.kid}`))
    ) {
      return json({ error: "Hub token was reset or revoked" }, 401);
    }
    try {
      const statement = buildPeerSessionTicketStatement(record);
      const ticket = await signFleetStatement({
        privatePkcs8B64: user.priv,
        statement: { ...statement },
      });
      const statements = { source: ticket, target: ticket };
      for (const side of ["source", "target"] as const) {
        const kid = record.endpointKids?.[side];
        if (!kid || kid === record.kid) continue;
        const device = await this.principal(this.ctx.storage, kid, record.userId);
        if (!device.ok) return json({ error: device.error }, device.status);
        statements[side] = await signFleetStatement({
          privatePkcs8B64: device.key.priv,
          statement: { ...statement, kid },
        });
      }
      return json({ statement: ticket, statements });
    } catch {
      return json({ error: "invalid peer session ticket" }, 400);
    }
  }

  async revokeToken(user: UserRow) {
    if (user.tokenHash) await this.ctx.storage.delete(`tok:${user.tokenHash}`);
    if (user.kid) {
      const live = (await this.ctx.storage.get<string[]>(`chals:${user.kid}`)) ?? [];
      await Promise.all(live.map((n) => this.ctx.storage.delete(`chal:${n}`)));
      await this.ctx.storage.delete(`chals:${user.kid}`);
      await this.ctx.storage.delete(`kid:${user.kid}`);
    }
    user.tokenHash = undefined;
    user.tokenPrefix = undefined;
    user.kid = undefined;
    user.pub = undefined;
    user.priv = undefined;
    await this.ctx.storage.put(`u:${user.email}`, user);
  }

  async beginTokenRevocation(user: UserRow): Promise<Revocation | null> {
    if (!user.kid || !user.priv) return null;
    const kid = user.kid;
    // A kid is globally unique and old tokens must stay dead. One small marker
    // per reset is cheaper and safer than a bounded tombstone cache whose
    // eviction could reopen a delayed request.
    await this.ctx.storage.put(`revoked:${kid}`, Date.now());
    return authRevokedNotice(kid, user.priv);
  }

  private async withUserMutationLock<T>(userId: string, mutate: () => Promise<T>): Promise<T> {
    const previous = this.userMutationTails.get(userId) ?? Promise.resolve();
    let release!: () => void;
    const tail = new Promise<void>((resolve) => {
      release = resolve;
    });
    this.userMutationTails.set(userId, tail);
    await previous;
    try {
      return await mutate();
    } finally {
      release();
      if (this.userMutationTails.get(userId) === tail) this.userMutationTails.delete(userId);
    }
  }

  async kickUserDevices(userId: string, revocation: Revocation | null = null) {
    const devices = await this.list(userId);
    await this.kickDevices(
      devices.map((device) => device.id),
      revocation,
    );
  }

  private async kickDevices(devices: string[], revocation: Revocation | null) {
    if (devices.length === 0) return;
    const job = crypto.randomUUID();
    const root = this.env.REVOCATION.get(this.env.REVOCATION.idFromName(`${job}:root`));
    const response = await root.fetch(
      new Request("https://revocation/kick-tree", {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({
          devices,
          revocation,
          job,
          node: "root",
        }),
      }),
    );
    if (!response.ok) {
      const body = (await response.json().catch(() => ({}))) as { error?: string };
      throw new Error(body.error || `device revocation failed: ${response.status}`);
    }
  }

  async userById(userId: string): Promise<UserRow | null> {
    const email = await this.ctx.storage.get<string>(`id:${userId}`);
    if (!email) return null;
    return (await this.ctx.storage.get<UserRow>(`u:${email}`)) ?? null;
  }

  async listOpsUsers() {
    const map = await this.ctx.storage.list<UserRow>({ prefix: "u:" });
    return [...map.values()]
      .filter((u) => u && u.id && u.email)
      .map((u) => ({
        id: u.id,
        email: u.email,
        banned: Boolean(u.banned),
        hasToken: Boolean(u.tokenHash || u.kid),
      }));
  }

  async listOpsDevices() {
    const map = await this.ctx.storage.list<DeviceRow>({ prefix: "d:" });
    return [...map.values()]
      .filter((d) => d && d.id)
      .map((d) => ({
        id: d.id,
        os: d.os,
        arch: d.arch,
        agentVer: d.agentVer,
        online: Boolean(d.online),
        lastSeen: d.lastSeen,
        userId: d.userId,
      }));
  }

  async setUserBanned(id: string, banned: boolean | undefined) {
    if (typeof banned !== "boolean") return null;
    const userId = String(id || "").trim();
    if (!userId) return null;
    return this.withUserMutationLock(userId, async () => {
      const user = await this.userById(userId);
      if (!user) return null;
      applyBannedState(user, banned);
      await this.ctx.storage.put(`u:${user.email}`, user);
      return { id: user.id, banned: Boolean(user.banned), bannedAt: user.bannedAt };
    });
  }

  async register(email: string, password: string): Promise<Response> {
    email = email.trim().toLowerCase();
    if (!email.includes("@") || password.length < 8) {
      return json({ error: "email and password (8+) required" }, 400);
    }
    if (await this.ctx.storage.get(`u:${email}`)) return json({ error: "exists" }, 409);
    const salt = crypto.randomUUID().replace(/-/g, "");
    const user: UserRow = {
      id: crypto.randomUUID(),
      email,
      salt,
      pass: await pbkdf2(password, salt),
    };
    await this.ctx.storage.put(`u:${email}`, user);
    await this.ctx.storage.put(`id:${user.id}`, email);
    await markUserDeviceIndexReady(this.ctx.storage, user.id);
    return this.issueSession(user);
  }

  async oauthUser(email: string, provider: string): Promise<Response> {
    email = email.trim().toLowerCase();
    if (!email.includes("@")) return json({ error: "email required" }, 400);
    let user = await this.ctx.storage.get<UserRow>(`u:${email}`);
    const banned = rejectIfBanned(user);
    if (banned) return json({ error: banned.error }, banned.status);
    if (!user) {
      user = {
        id: crypto.randomUUID(),
        email,
        salt: provider,
        pass: `oauth:${provider}`,
      };
      await this.ctx.storage.put(`u:${email}`, user);
      await this.ctx.storage.put(`id:${user.id}`, email);
      await markUserDeviceIndexReady(this.ctx.storage, user.id);
    }
    return this.issueSession(user);
  }

  async login(email: string, password: string): Promise<Response> {
    email = email.trim().toLowerCase();
    const user = await this.ctx.storage.get<UserRow>(`u:${email}`);
    if (!user || (await pbkdf2(password, user.salt)) !== user.pass) {
      return json({ error: "invalid" }, 401);
    }
    const banned = rejectIfBanned(user);
    if (banned) return json({ error: banned.error }, banned.status);
    return this.issueSession(user);
  }

  async issueSession(user: UserRow): Promise<Response> {
    const banned = rejectIfBanned(user);
    if (banned) return json({ error: banned.error }, banned.status);
    const sid = crypto.randomUUID() + crypto.randomUUID();
    const now = Date.now();
    await putExpiring(
      this.ctx.storage,
      FLEET_EXPIRY_NAMESPACE,
      `sess:${sid}`,
      { userId: user.id, issuedAt: now, lastSeenAt: now } satisfies FleetSessionRow,
      now + FLEET_SESSION_IDLE_MS,
    );
    const res = json({ id: user.id, email: user.email });
    return withCookies(
      res,
      `fleet_session=${sid}; Path=/; Max-Age=2592000; HttpOnly; Secure; SameSite=Lax`,
    );
  }
}

class HubRpcError extends Error {
  status: number;
  body: Record<string, unknown>;

  constructor(status: number, body: Record<string, unknown>) {
    super(String(body.error || body.code || `hub returned ${status}`));
    this.status = status;
    this.body = body;
  }
}

type McpHttpStoredSession = {
  actorId: string;
  kid: string;
  fingerprint: string;
  protocolVersion: string;
  openedAt: number;
  lastActivityAt: number;
  operatorState: McpOperatorState;
};

const MCP_HTTP_STORAGE_KEY = "http:session";
// Meaningful activity is durably coalesced for five minutes, so idle cleanup
// has a matching five-minute grace. Absolute max-age remains exact.
const MCP_HTTP_DURABLE_IDLE_MS = MCP_SESSION_IDLE_MS + MCP_HTTP_TOUCH_MS;

function sameMcpOperatorState(left: McpOperatorState, right: McpOperatorState): boolean {
  return JSON.stringify(left) === JSON.stringify(right);
}

export class McpDO implements DurableObject {
  ctx: DurableObjectState;
  env: Env;
  private session: McpSseSession | null = null;
  private actor: Actor | null = null;
  private kid = "";
  private fingerprint = "";
  private httpSession: McpRpcSession | null = null;
  private httpStored: McpHttpStoredSession | null = null;
  private httpPersistedActivityAt = 0;
  private httpInFlight = 0;

  constructor(ctx: DurableObjectState, env: Env) {
    this.ctx = ctx;
    this.env = env;
  }

  async fetch(request: Request): Promise<Response> {
    const url = new URL(request.url);
    if (url.pathname === "/open" && request.method === "GET") {
      if (this.session) return json({ error: "MCP session already open" }, 409);
      const id = request.headers.get("x-fleet-actor") ?? "";
      const kid = request.headers.get("x-fleet-kid") ?? "";
      const sessionId = url.searchParams.get("sessionId") ?? "";
      if (!id || !kid || !sessionId) return json({ error: "unauthorized" }, 401);
      this.actor = { id, kid };
      this.kid = kid;
      this.fingerprint = crypto.randomUUID();
      this.session = new McpSseSession({ rpc: (path, body) => this.rpc(path, body) });
      return this.session.open(sessionId);
    }

    if (url.pathname === "/message" && request.method === "POST") {
      if (!this.session || this.session.closed || !this.actor || !this.kid) {
        return json({ error: "MCP session not found" }, 404);
      }
      if (!this.callerOwnsSession(request)) return json({ error: "MCP session not found" }, 404);
      const message = (await request.json().catch(() => null)) as JsonRpcMessage | null;
      if (!isJsonRpcMessage(message)) return json({ error: "invalid JSON-RPC message" }, 400);
      this.ctx.waitUntil(this.session.dispatch(message, () => this.authorize()));
      return new Response(null, { status: 202 });
    }

    if (url.pathname === "/http-open" && request.method === "POST") {
      if (await this.ctx.storage.get(MCP_HTTP_STORAGE_KEY)) {
        return json({ error: "MCP session already open" }, 409);
      }
      const actorId = request.headers.get("x-fleet-actor") ?? "";
      const kid = request.headers.get("x-fleet-kid") ?? "";
      const message = (await request.json().catch(() => null)) as JsonRpcMessage | null;
      if (!actorId || !kid) return json({ error: "unauthorized" }, 401);
      if (!isInitializeMessage(message) || message.id === undefined) {
        return jsonRpcError(null, -32600, "initialize request required", 400);
      }
      const now = Date.now();
      this.actor = { id: actorId, kid };
      this.kid = kid;
      this.fingerprint = crypto.randomUUID();
      this.httpStored = {
        actorId,
        kid,
        fingerprint: this.fingerprint,
        protocolVersion: negotiateStreamableProtocolVersion(message),
        openedAt: now,
        lastActivityAt: now,
        operatorState: {},
      };
      this.httpSession = this.newHttpSession(this.httpStored);
      await this.storeHttpSession();
      this.httpPersistedActivityAt = now;
      const response = await this.dispatchHttpMessage(message);
      return response ? json(response) : jsonRpcError(null, -32603, "initialize failed", 500);
    }

    if (url.pathname === "/http-message" && request.method === "POST") {
      if (!(await this.restoreHttpSession())) return json({ error: "MCP session not found" }, 404);
      if (!this.callerOwnsSession(request)) return json({ error: "MCP session not found" }, 404);
      const message = (await request.json().catch(() => null)) as JsonRpcMessage | null;
      if (!isJsonRpcMessage(message))
        return jsonRpcError(null, -32700, "invalid JSON-RPC message", 400);
      const response = await this.dispatchHttpMessage(message);
      return response ? json(response) : new Response(null, { status: 202, headers: CORS });
    }

    if (url.pathname === "/http-close" && request.method === "DELETE") {
      if (!(await this.restoreHttpSession()) || !this.callerOwnsSession(request)) {
        return json({ error: "MCP session not found" }, 404);
      }
      try {
        await this.authorize();
      } catch (error) {
        if (error instanceof HubRpcError) return json(error.body, error.status);
        throw error;
      }
      await this.clearHttpSession();
      return new Response(null, { status: 204, headers: CORS });
    }

    return new Response(null, { status: 405, headers: { allow: "GET, POST, DELETE" } });
  }

  async alarm(): Promise<void> {
    const durable = await this.ctx.storage.get<McpHttpStoredSession>(MCP_HTTP_STORAGE_KEY);
    const stored = this.httpStored ?? durable;
    if (!durable || !stored) {
      await this.ctx.storage.deleteAlarm();
      return;
    }
    const now = Date.now();
    const absoluteExpiresAt = stored.openedAt + MCP_SESSION_MAX_AGE_MS;
    // Absolute max-age is deliberately a hard cut, even for an in-flight call.
    if (now >= absoluteExpiresAt) {
      await this.clearHttpSession();
      return;
    }
    if (this.httpInFlight > 0) {
      await this.ctx.storage.setAlarm(Math.min(absoluteExpiresAt, now + MCP_HTTP_TOUCH_MS));
      return;
    }
    if (
      isMcpSessionExpired({
        now,
        expiresAt: absoluteExpiresAt,
        lastActivityAt: stored.lastActivityAt,
        idleMs: MCP_HTTP_DURABLE_IDLE_MS,
      })
    ) {
      await this.clearHttpSession();
      return;
    }
    this.httpStored = stored;
    this.httpPersistedActivityAt = durable.lastActivityAt;
    await this.scheduleHttpSessionAlarm();
  }

  private newHttpSession(stored: McpHttpStoredSession): McpRpcSession {
    return new McpRpcSession({
      rpc: (path, body) => this.rpc(path, body),
      state: stored.operatorState,
      protocolVersion: stored.protocolVersion,
    });
  }

  private async restoreHttpSession(): Promise<boolean> {
    const stored =
      this.httpStored ??
      (await this.ctx.storage.get<McpHttpStoredSession>(MCP_HTTP_STORAGE_KEY)) ??
      null;
    if (!stored) return false;
    if (
      isMcpSessionExpired({
        now: Date.now(),
        expiresAt: stored.openedAt + MCP_SESSION_MAX_AGE_MS,
        lastActivityAt: stored.lastActivityAt,
        idleMs: MCP_HTTP_DURABLE_IDLE_MS,
      })
    ) {
      await this.ctx.storage.delete(MCP_HTTP_STORAGE_KEY);
      await this.ctx.storage.deleteAlarm();
      this.httpStored = null;
      this.httpSession = null;
      this.httpPersistedActivityAt = 0;
      this.actor = null;
      this.kid = "";
      this.fingerprint = "";
      return false;
    }
    this.httpStored = stored;
    if (this.httpPersistedActivityAt === 0) {
      this.httpPersistedActivityAt = stored.lastActivityAt;
    }
    this.actor = { id: stored.actorId, kid: stored.kid };
    this.kid = stored.kid;
    this.fingerprint = stored.fingerprint;
    this.httpSession ??= this.newHttpSession(stored);
    return true;
  }

  private async dispatchHttpMessage(message: JsonRpcMessage): Promise<JsonRpcMessage | null> {
    if (!this.httpStored || !this.httpSession) return null;
    const meaningful = isMcpActivity(message.method);
    const beforeState = this.httpSession.getState();
    if (meaningful) {
      this.httpInFlight += 1;
      try {
        await this.touchHttpSessionBeforeDispatch();
      } catch (error) {
        this.httpInFlight -= 1;
        throw error;
      }
    }
    let response: JsonRpcMessage | null;
    try {
      response = await this.httpSession.dispatch(message, () => this.authorize());
    } finally {
      if (meaningful) this.httpInFlight -= 1;
    }
    if (meaningful) await this.persistHttpStateChange(beforeState);
    return response;
  }

  private async touchHttpSessionBeforeDispatch(): Promise<void> {
    if (!this.httpStored || !this.httpSession) return;
    const now = Date.now();
    this.httpStored.lastActivityAt = now;
    if (now - this.httpPersistedActivityAt < MCP_HTTP_TOUCH_MS) return;
    this.httpStored.operatorState = this.httpSession.getState();
    await this.storeHttpSession();
    this.httpPersistedActivityAt = now;
  }

  private async persistHttpStateChange(beforeState: McpOperatorState): Promise<void> {
    if (!this.httpStored || !this.httpSession) return;
    const afterState = this.httpSession.getState();
    if (sameMcpOperatorState(beforeState, afterState)) return;
    this.httpStored.operatorState = afterState;
    await this.storeHttpSession();
    this.httpPersistedActivityAt = this.httpStored.lastActivityAt;
  }

  private async storeHttpSession(): Promise<void> {
    if (!this.httpStored) return;
    const stored = this.httpStored;
    const alarmAt = this.httpSessionAlarmAt(stored);
    await this.ctx.storage.transaction(async (txn) => {
      await txn.put(MCP_HTTP_STORAGE_KEY, stored);
      await txn.setAlarm(alarmAt);
    });
  }

  private httpSessionAlarmAt(stored: McpHttpStoredSession): number {
    return Math.min(
      stored.openedAt + MCP_SESSION_MAX_AGE_MS,
      stored.lastActivityAt + MCP_HTTP_DURABLE_IDLE_MS,
    );
  }

  private async scheduleHttpSessionAlarm(): Promise<void> {
    if (!this.httpStored) return;
    await this.ctx.storage.setAlarm(this.httpSessionAlarmAt(this.httpStored));
  }

  private async clearHttpSession(): Promise<void> {
    await this.ctx.storage.delete(MCP_HTTP_STORAGE_KEY);
    await this.ctx.storage.deleteAlarm();
    this.httpStored = null;
    this.httpSession = null;
    this.httpPersistedActivityAt = 0;
    this.actor = null;
    this.kid = "";
    this.fingerprint = "";
  }

  private async authorize(): Promise<void> {
    if (!this.actor || !this.kid) throw new Error("MCP session not found");
    const fleet = this.env.FLEET.get(this.env.FLEET.idFromName("fleet"));
    const response = await fleet.fetch(
      new Request("https://fleet/validate-mcp", {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ id: this.actor.id, kid: this.kid }),
      }),
    );
    if (response.ok) return;
    const body = (await response.json().catch(() => ({}))) as Record<string, unknown>;
    throw new HubRpcError(response.status, body);
  }

  // These headers are set from verified Bearer identity by the public dispatcher,
  // never forwarded from the caller. The DO also checks the stored key generation.
  private callerOwnsSession(request: Request): boolean {
    return Boolean(
      this.actor && this.kid &&
      request.headers.get("x-fleet-actor") === this.actor.id &&
      request.headers.get("x-fleet-kid") === this.kid,
    );
  }

  private async rpc(path: string, body: Record<string, unknown>): Promise<Record<string, unknown>> {
    if (!this.actor) throw new Error("MCP session not found");
    const fleet = this.env.FLEET.get(this.env.FLEET.idFromName("fleet"));
    const request = new Request(`https://mcp.local${path}`, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        [FLEET_OPERATOR_HEADER]: this.fingerprint,
      },
      body: JSON.stringify(body),
    });
    const response =
      (await handleAuthorizedOperatorRequest(request, this.env, fleet, this.actor, true)) ??
      json({ error: "not found" }, 404);
    const value = (await response.json().catch(() => ({}))) as Record<string, unknown>;
    if (!response.ok) throw new HubRpcError(response.status, value);
    return wrapTransportRpc(value, isDeviceTransportPath(path) ? "ws" : null);
  }
}

export class DeviceDO implements DurableObject {
  ctx: DurableObjectState;
  env: Env;
  private lifecycleScheduled = false;
  private resultWaiters = new ResultWaiters({
    read: (corr: string) => this.readStoredResult(corr),
    isDone: isHubResultDone,
  });
  private sealed = new SealedRelay();
  private beatSeq = 0;
  private beatWaiters: Array<() => void> = [];
  private wakeWaiters = new Set<(ws: WebSocket) => void>();
  private lastWakeSentAt = 0;
  private sleeping = false;
  private desktopWaiters = new Map<
    string,
    {
      resolve: (body: Record<string, unknown> | undefined) => void;
      timer: ReturnType<typeof setTimeout>;
    }
  >();
  private rtcDesktopResults = new Map<
    string,
    { body: Record<string, unknown>; expiresAt: number }
  >();
  // Closes the tiny claim-before-accept race locally. If a kick reaches this
  // DO first, the pending old-kid handshake must not accept a socket later.
  private revokedKids = new Set<string>();

  constructor(ctx: DurableObjectState, env: Env) {
    this.ctx = ctx;
    this.env = env;
    this.ctx.setWebSocketAutoResponse(new WebSocketRequestResponsePair("ping", "pong"));
  }

  async fetch(request: Request): Promise<Response> {
    await this.ensureDeviceLifecycle();
    const url = new URL(request.url);

    if (url.pathname === "/kick" && request.method === "POST") {
      const revocation = (await request.json().catch(() => ({}))) as Partial<Revocation>;
      const notices = new Map<string, string>();
      for (const { kid, statement } of [revocation, ...(revocation.derived ?? [])]) {
        if (!kid) continue;
        this.revokedKids.add(kid);
        const signed = statement?.payload && statement.sig;
        notices.set(kid, signed ? JSON.stringify(envelope("auth_revoked", { kid, statement })) : "");
      }
      const mainNotice = notices.get(revocation.kid ?? "") ?? "";
      let closeFailures = 0;
      for (const ws of this.ctx.getWebSockets()) {
        const { kid = "" } = (ws.deserializeAttachment?.() ?? {}) as WsAttachment;
        if (revocation.only && kid !== revocation.kid) continue;
        const notice = notices.get(kid) ?? mainNotice;
        if (notice) {
          try {
            ws.send(notice);
          } catch {
            // Closing WSS is the old-client-compatible revocation path.
          }
        }
        try {
          ws.close(1008, "token reset");
        } catch {
          closeFailures += 1;
        }
      }
      if (closeFailures > 0) return json({ error: "device revocation incomplete" }, 500);
      return json({ ok: true });
    }

    if (url.pathname === "/plugin-peer-session-push" && request.method === "POST") {
      const ws = this.getOpenSocket();
      if (!ws) return json({ error: "offline" }, 409);
      const att = (ws.deserializeAttachment() ?? {}) as WsAttachment;
      if (!normalizeCaps(att.caps).includes(PEER_SESSION_PROTOCOL)) {
        return json({ error: "unsupported", code: "UNSUPPORTED_CAP" }, 409);
      }
      const push = (await request.json().catch(() => ({}))) as Record<string, unknown>;
      const type = String(push.type ?? "");
      const body = push.body;
      if (
        ![
          "peer_session_prepare",
          "peer_session_round_prepare",
          "peer_session_signal",
          "peer_session_ticket",
          "peer_session_update",
        ].includes(type)
      ) {
        return json({ error: "invalid peer session push" }, 400);
      }
      if (
        String(push.user_id ?? "") !== att.userId ||
        String(push.kid ?? "") !== att.kid ||
        String(push.device_id ?? "") !== att.deviceId ||
        !body ||
        typeof body !== "object" ||
        Array.isArray(body)
      ) {
        return json({ error: "peer session owner changed" }, 401);
      }
      const deliveryId = String(push.delivery_id ?? "");
      if (!/^ps:[a-zA-Z0-9:._@-]{1,384}$/.test(deliveryId)) {
        return json({ error: "invalid peer session delivery" }, 400);
      }
      const encoded = JSON.stringify({
        delivery_id: deliveryId,
        ...(body as Record<string, unknown>),
      });
      if (new TextEncoder().encode(encoded).byteLength > RTC_SDP_MAX_BYTES + 8192) {
        return json({ error: "peer session control frame too large" }, 413);
      }
      const deliveryState = await this.ctx.storage.transaction(async (txn) => {
        const key = "peer-delivery-ids";
        const now = Date.now();
        const current = ((await txn.get<PeerDeliveryState[]>(key)) ?? []).filter(
          (item) => item.at + PEER_SESSION_TTL_MS > now,
        );
        const known = current.find((item) => item.id === deliveryId);
        if (known?.state === "acked") return "acked" as const;
        if (known) return "pending" as const;
        if (current.length >= 4096) return "full" as const;
        await txn.put(key, [...current, { id: deliveryId, at: now, state: "pending" }]);
        return "fresh" as const;
      });
      if (deliveryState === "acked") return json({ ok: true, acknowledged: true });
      if (deliveryState === "full")
        return json({ error: "peer delivery dedupe backpressure" }, 409);
      if (
        !this.sendToActive(
          ws,
          JSON.stringify(envelope(type, JSON.parse(encoded) as Record<string, unknown>)),
        )
      ) {
        return json({ error: "offline" }, 409);
      }
      return json({ ok: true, replay: deliveryState === "pending" });
    }

    if (request.headers.get("Upgrade") === "websocket") {
      const id = deviceIdFrom(request) ?? "unknown";
      const userId = request.headers.get("x-fleet-user") ?? undefined;
      const kid = request.headers.get("x-fleet-kid") ?? undefined;
      if (!userId || !kid) {
        return json({ error: "device WebSocket requires a per-account Hub token" }, 401);
      }
      const connectionId = crypto.randomUUID();
      const claimed = await this.mark("claim", id, {
        name: request.headers.get("x-device-name") ?? id,
        os: request.headers.get("x-device-os") ?? "linux",
        userId,
        kid,
        connectionId,
      });
      if (!claimed.ok) {
        const body = (await claimed.json().catch(() => ({}))) as Record<string, unknown>;
        return json(body, claimed.status);
      }
      if (this.revokedKids.has(kid)) {
        await this.mark("release", id, {
          name: request.headers.get("x-device-name") ?? id,
          os: request.headers.get("x-device-os") ?? "linux",
          userId,
          kid,
          connectionId,
        });
        return json({ error: "Hub token was reset or revoked" }, 401);
      }
      const pair = new WebSocketPair();
      this.ctx.acceptWebSocket(pair[1]);
      for (const extra of this.ctx.getWebSockets()) {
        if (extra !== pair[1]) {
          try {
            extra.close(1012, "replaced");
          } catch {
            // Already closed.
          }
        }
      }
      pair[1].serializeAttachment({
        deviceId: id,
        name: request.headers.get("x-device-name") ?? id,
        os: request.headers.get("x-device-os") ?? "linux",
        userId,
        kid,
        connectionId,
      });
      pair[1].send(
        JSON.stringify(envelope("hello_ok", { heartbeat_s: 3600, ...updateAdvert(this.env) })),
      );
      return new Response(null, { status: 101, webSocket: pair[0] });
    }

    if (url.pathname === "/rtc-offer" && request.method === "POST") {
      const ws = this.getOpenSocket();
      if (!ws) return json({ error: "offline" }, 409);
      const att = (ws.deserializeAttachment() ?? {}) as WsAttachment;
      const body = (await request.json().catch(() => ({}))) as Record<string, unknown>;
      const sid = String(body.sid ?? "");
      const offer = String(body.offer ?? "");
      const userId = String(body.user_id ?? "");
      const kid = String(body.kid ?? "");
      const operatorId = String(body.operator_id ?? "");
      if (!validRtcSid(sid) || !validRtcSdp(offer) || !userId || !kid || !operatorId) {
        return json({ error: "invalid RTC offer" }, 400);
      }
      // The machine may hold a derived key. Both keys are checked again when
      // the ticket is signed.
      if (att.userId !== userId || !att.kid)
        return json({ error: "token session changed" }, 401);
      if (!normalizeCaps(att.caps).includes("rtc_v1")) {
        return json({ error: "unsupported", code: "UNSUPPORTED_CAP", missing: "rtc_v1" }, 409);
      }
      const now = Date.now();
      const row: RtcSignalRow = {
        sid,
        userId,
        kid,
        deviceKid: att.kid,
        deviceId: String(body.device_id ?? att.deviceId ?? ""),
        operatorId,
        offer,
        createdAt: now,
        exp: now + RTC_SIGNAL_TTL_MS,
      };
      await this.putDeviceExpiry(`rtc:${sid}`, row, row.exp);
      if (
        !this.sendToActive(
          ws,
          JSON.stringify(
            envelope("rtc_offer", {
              sid,
              offer,
              operator_id: operatorId,
              stun_urls: Array.isArray(body.stun_urls) ? body.stun_urls : [],
            }),
          ),
        )
      ) {
        return json({ error: "offline" }, 409);
      }
      return json({ sid, status: "offered" });
    }

    if (url.pathname === "/rtc-session" && request.method === "POST") {
      const body = (await request.json().catch(() => ({}))) as Record<string, unknown>;
      const sid = String(body.sid ?? "");
      const row = validRtcSid(sid)
        ? await this.getDeviceExpiry<RtcSignalRow>(`rtc:${sid}`, (value, now) =>
            Math.min(Number(value?.exp) || now, now + RTC_SIGNAL_TTL_MS),
          )
        : null;
      if (!row || row.exp < Date.now()) return json({ error: "RTC session not found" }, 404);
      if (!sameRtcOwner(row, body)) return json({ error: "RTC session not found" }, 404);
      if (!row.answer || !row.ticket) return json({ sid, status: "waiting" });
      return json({
        sid,
        status: "ready",
        answer: row.answer,
        statement: row.ticket,
        exp: row.exp,
      });
    }

    if (url.pathname === "/rtc-cancel" && request.method === "POST") {
      const body = (await request.json().catch(() => ({}))) as Record<string, unknown>;
      const sid = String(body.sid ?? "");
      const row = validRtcSid(sid)
        ? await this.getDeviceExpiry<RtcSignalRow>(`rtc:${sid}`, (value, now) =>
            Math.min(Number(value?.exp) || now, now + RTC_SIGNAL_TTL_MS),
          )
        : null;
      if (!row || !sameRtcOwner(row, body)) return json({ ok: true });
      for (const ws of this.getOpenSockets()) {
        this.safeSend(ws, JSON.stringify(envelope("rtc_cancel", { sid })));
      }
      await this.deleteDeviceExpiry(`rtc:${sid}`);
      return json({ ok: true });
    }

    if (url.pathname === "/rtc-result") {
      const corr = url.searchParams.get("corr") ?? "";
      const type = url.searchParams.get("type") ?? "";
      const fp = deviceFingerprint(request);
      const resolved = await this.resolveSession(fp, corr);
      if (resolved.drop || !resolved.corr || type !== "desktop") return json({ status: "pending" });
      const body = this.takeRtcDesktopResult(resolved.corr);
      return json(body ? { status: "done", body } : { status: "pending" });
    }

    if (url.pathname === "/run" && request.method === "POST") {
      const ws = await this.ensureDeviceSocket();
      if (!ws) return json({ error: "offline" }, 409);
      const body = (await request.json()) as {
        command: string;
        wait_ms?: number;
        fingerprint?: string;
        request_id?: string;
      };
      const fp = deviceFingerprint(request, body.fingerprint);
      const att = (ws.deserializeAttachment() ?? {}) as WsAttachment;
      if (body.request_id != null && !att.caps?.includes("operation_recovery_v1")) return json({ error: "operation recovery unsupported" }, 409);
      let corr: string;
      try { corr = body.request_id == null ? crypto.randomUUID() : await operationCorr(fp, body.request_id); }
      catch { return json({ error: "request_id must be a UUID" }, 400); }
      await this.claimSession(fp, corr);
      if (
        !this.sendToActive(
          ws,
          JSON.stringify(
            envelope("run", withFingerprint({ command: body.command, mode: "pane", ...(body.request_id != null ? { request_id: body.request_id } : {}) }, fp), corr),
          ),
        )
      ) {
        return json({ error: "offline" }, 409);
      }
      const waitMs = clampHubWaitMs(body.wait_ms);
      if (waitMs <= 0) return json({ corr, status: "running" });
      const row = await this.resultWaiters.wait(corr, waitMs, request.signal);
      return json(hubResultPayload(corr, row));
    }

    if (url.pathname === "/plugin" && request.method === "POST") {
      const ws = await this.ensureDeviceSocket();
      if (!ws) return json({ error: "offline" }, 409);
      const body = (await request.json()) as Record<string, unknown>;
      const fp = deviceFingerprint(request);
      const corr = crypto.randomUUID();
      await this.claimSession(fp, corr);
      await this.putDeviceExpiry(
        `res:${corr}`,
        { status: "pending" },
        Date.now() + DEVICE_ACTIVE_SESSION_TTL_MS,
      );
      if (!this.sendToActive(ws, JSON.stringify(envelope("plugin", body, corr)))) {
        return json({ error: "offline" }, 409);
      }
      return json({ corr, status: "pending" });
    }

    if (url.pathname === "/plugin-result") {
      const corr = url.searchParams.get("corr") ?? "";
      const fp = deviceFingerprint(request);
      const resolved = await this.resolveSession(fp, corr);
      if (resolved.drop || !resolved.corr) return json({ corr, status: "pending" });
      const row = await this.readStoredResult(resolved.corr);
      return json(
        row
          ? { corr: resolved.corr, ...publicStoredResult(row) }
          : { corr: resolved.corr, status: "pending" },
      );
    }

    if (url.pathname === "/type" && request.method === "POST") {
      const ws = await this.ensureDeviceSocket();
      if (!ws) return json({ error: "offline" }, 409);
      const body = (await request.json()) as {
        keys?: string;
        key?: string;
        corr?: string;
        fingerprint?: string;
      };
      const fp = deviceFingerprint(request, body.fingerprint);
      const resolved = await this.resolveSession(fp, body.corr);
      if (resolved.drop) return json({ ok: true, status: "typed" });
      if (
        !this.sendToActive(
          ws,
          JSON.stringify(
            envelope(
              "type",
              withFingerprint({ keys: body.keys, key: body.key, corr: resolved.corr }, fp),
            ),
          ),
        )
      ) {
        return json({ error: "offline" }, 409);
      }
      return json({ ok: true, status: "typed" });
    }

    if (url.pathname === "/screen") {
      const ticket = url.searchParams.get("corr") ?? "";
      const fp = deviceFingerprint(request);
      const resolved = await this.resolveSession(fp, ticket);
      if (resolved.drop || !resolved.corr) return json({ status: "empty", screen: null });
      const corr = resolved.corr;
      this.sendToActive(
        null,
        JSON.stringify(envelope("read_screen", withFingerprint({ corr }, fp), corr)),
      );
      const owned =
        (await this.getDeviceExpiry<Record<string, unknown>>(
          `screen:${corr}`,
          (_value, now) => now + DEVICE_SCREEN_TTL_MS,
        )) ?? null;
      return json({ status: owned ? "ok" : "empty", screen: owned });
    }

    if (url.pathname === "/panes" && request.method === "POST") {
      if (!this.sendToActive(null, JSON.stringify(envelope("list_panes", {})))) {
        return json({ panes: [] });
      }
      return json({ ok: true, status: "asked" });
    }

    if (url.pathname === "/result") {
      const ticket = url.searchParams.get("corr") ?? "";
      const fp = deviceFingerprint(request);
      const requestId = url.searchParams.get("request_id");
      if (requestId != null) {
        let expected: string;
        try { expected = await operationCorr(fp, requestId); }
        catch { return json({ error: "request_id must be a UUID" }, 400); }
        if (expected !== ticket) return json({ error: "operation does not belong to this operator" }, 400);
        // Proof is deterministic and operator-scoped. Rebuild ONLY routing
        // metadata after cache expiry; this never sends a run envelope.
        const known = await this.resolveSession(fp, ticket);
        if (known.drop) {
          const owner = await this.getDeviceExpiry<string>(`own:${ticket}`, (_value, now) => now + DEVICE_ACTIVE_SESSION_TTL_MS);
          const previous = await this.readStoredResult(ticket);
          if (owner !== undefined || previous) return json({ status: "pending" });
          await this.claimSession(fp, ticket);
        }
      }
      const resolved = await this.resolveSession(fp, ticket);
      if (resolved.drop || !resolved.corr) return json({ status: "pending" });
      const corr = resolved.corr;
      if (!isHubResultDone(await this.readStoredResult(corr))) {
        for (const ws of this.getOpenSockets()) {
          this.safeSend(ws, JSON.stringify(envelope("get_result", withFingerprint({ corr }, fp), corr)));
        }
      }
      const waitMs = clampHubWaitMs(url.searchParams.get("wait_ms"));
      const row =
        waitMs > 0
          ? await this.resultWaiters.wait(corr, waitMs, request.signal)
          : await this.readStoredResult(corr);
      return json(hubResultPayload(corr, row));
    }

    if (url.pathname === "/desktop" && request.method === "POST") {
      const ws = await this.ensureDeviceSocket();
      if (!ws) return json({ error: "offline" }, 409);
      const att = (ws.deserializeAttachment() ?? {}) as WsAttachment;
      if (!Array.isArray(att.caps)) {
        return json({ error: "not ready", code: "NOT_READY" }, 409);
      }
      const plan = (await request.json()) as { type?: string; body?: Record<string, unknown> };
      const type = (DESKTOP_TYPES as readonly string[]).includes(plan.type ?? "") ? plan.type! : "desktop_screenshot";
      // Checked again here: the live socket's caps may be newer than the catalog's.
      const gap = desktopCapGap({ caps: att.caps, agentVer: att.agentVer ?? "", os: att.os ?? "" }, type);
      if (gap) return json(gap, 409);
      const corr = crypto.randomUUID();
      const pending = this.waitDesktop(corr, desktopWaitBudgetMs(type, plan.body));
      if (!this.sendToActive(ws, JSON.stringify(envelope(type, plan.body ?? {}, corr)))) {
        return json({ error: "offline" }, 409);
      }
      const got = await pending;
      if (!got) return json(DESKTOP_TIMEOUT_BODY, 409);
      return json(got);
    }

    if (url.pathname === "/sealed" && request.method === "POST") {
      const body = (await request.json()) as Record<string, unknown>;
      return this.sealed.send(body, async (corr: string, box: string) => {
        const ws = await this.ensureDeviceSocket();
        return this.sendToActive(ws, JSON.stringify(envelope("sealed", { box }, corr)));
      });
    }

    if (url.pathname === "/sealed_parts" && request.method === "POST") {
      return this.sealed.collect((await request.json()) as Record<string, unknown>);
    }

    if (url.pathname === "/revocations" && request.method === "POST") {
      const { list } = (await request.json()) as { list: string };
      const ws = this.getOpenSocket();
      if (ws) this.sendToActive(ws, JSON.stringify(envelope("revocations", { list })));
      return json({ ok: true });
    }

    if (url.pathname === "/heartbeat" && request.method === "POST") {
      const body = (await request.json().catch(() => ({}))) as {
        device_id?: string;
        wait_ms?: number;
        wake?: boolean;
      };
      const ws = body.wake === false ? this.getOpenSocket() : await this.ensureDeviceSocket();
      if (!ws) return json({ error: "offline" }, 409);
      const att = (ws.deserializeAttachment() ?? {}) as { deviceId?: string };
      const id = body.device_id || att.deviceId || "unknown";
      const waitMs = clampHeartbeatWaitMs(body.wait_ms);
      const pending = this.waitNextBeat(waitMs);
      if (!this.sendToActive(ws, JSON.stringify(envelope("ask_heartbeat", updateAdvert(this.env))))) {
        return json({ error: "offline" }, 409);
      }
      const got = await pending;
      if (!got) return json({ error: "no heartbeat" }, 409);
      const res = await this.fleet().fetch(
        new Request(`https://fleet/device?id=${encodeURIComponent(id)}`),
      );
      const row = computerPublic(await res.json());
      if (!row) return json({ error: "not found" }, 404);
      return json(row);
    }

    return json({ ok: true });
  }

  async webSocketMessage(ws: WebSocket, message: string | ArrayBuffer) {
    await this.ensureDeviceLifecycle();
    if (typeof message !== "string") return;
    if (message.length > DEVICE_WS_TEXT_MAX_BYTES) {
      ws.close(1009, "frame too large");
      return;
    }
    const messageBytes = new TextEncoder().encode(message).byteLength;
    if (messageBytes > DEVICE_WS_TEXT_MAX_BYTES) {
      ws.close(1009, "frame too large");
      return;
    }
    let value: unknown;
    try {
      value = JSON.parse(message);
    } catch {
      return;
    }
    if (!isDeviceEnvelope(value)) {
      ws.close(1003, "bad proto");
      return;
    }
    const parsed = value;
    if (
      (parsed.type === "peer_session_ack" ||
        parsed.type === "peer_session_authorized" ||
        parsed.type === "peer_session_signal" ||
        parsed.type === "peer_session_event") &&
      messageBytes > PEER_SESSION_CONTROL_MAX_BYTES
    ) {
      ws.close(1009, "peer control frame too large");
      return;
    }
    const att = (ws.deserializeAttachment() ?? {}) as WsAttachment;
    // Attachments from pre-generation Workers are upgraded in place. The
    // Agent wire stays unchanged; only the Hub's internal socket identity is new.
    if (!validConnectionId(att.connectionId)) att.connectionId = crypto.randomUUID();

    if (parsed.type === "hello") {
      const os = String(parsed.body.os ?? att.os ?? "linux");
      const name = String(parsed.body.hostname ?? att.name ?? att.deviceId ?? "device");
      if (Array.isArray(parsed.body.caps)) att.caps = normalizeCaps(parsed.body.caps);
      else if (!Array.isArray(att.caps)) att.caps = [];
      const permit = normalizePermit(parsed.body.permit);
      if (permit) att.permit = permit;
      const agentVer = agentVerFromBody(parsed.body) ?? att.agentVer ?? "";
      att.agentVer = agentVer;
      const arch = archFromBody(parsed.body);
      ws.serializeAttachment({
        deviceId: att.deviceId,
        name,
        os,
        userId: att.userId,
        kid: att.kid,
        caps: att.caps,
        permit: att.permit,
        agentVer,
        connectionId: att.connectionId,
      });
      const marked = await this.mark("touch", att.deviceId ?? "unknown", {
        name,
        os,
        agentVer,
        userId: att.userId,
        kid: att.kid,
        connectionId: att.connectionId,
        ...(Array.isArray(parsed.body.caps) ? { caps: normalizeCaps(parsed.body.caps) } : {}),
        ...(permit ? { permit } : {}),
        ...(arch !== undefined ? { arch } : {}),
      });
      if (!marked.ok) {
        ws.close(1008, "token reset");
        return;
      }
      if (parsed.body.wake_push) {
        await this.storeWakePush(att.deviceId ?? "unknown", parsed.body.wake_push);
      }
      this.sleeping = false;
      await this.ctx.storage.delete("sleeping");
      for (const resolve of this.wakeWaiters) resolve(ws);
      this.wakeWaiters.clear();
      return;
    }

    if (parsed.type === "sleep") {
      if (parsed.body.wake_push) {
        await this.storeWakePush(att.deviceId ?? "unknown", parsed.body.wake_push);
      }
      this.sleeping = true;
      await this.ctx.storage.put("sleeping", true);
      this.safeSend(ws, JSON.stringify(envelope("sleep_ok", {}, parsed.id)));
      return;
    }

    if (parsed.type === "sealed_part" || parsed.type === "sealed_error") {
      this.sealed.receive(parsed.corr ?? "", parsed.type, parsed.body);
      return;
    }

    // A machine with its own key says nothing else in the clear. Whatever
    // claims otherwise must not reach storage as a result.
    if (signedKid(att.kid) && parsed.type !== "ping" && parsed.type !== "heartbeat") return;

    if (parsed.type === "desktop") {
      const corr = parsed.corr ?? "";
      const body = parsed.body ?? {};
      if (!this.noteDesktop(corr, body)) this.rememberRtcDesktopResult(corr, body);
      return;
    }

    if (parsed.type === "peer_session_ack") {
      await this.handlePeerSessionAck(att, parsed);
      return;
    }

    if (
      parsed.type === "peer_session_authorized" ||
      parsed.type === "peer_session_signal" ||
      parsed.type === "peer_session_event"
    ) {
      await this.handlePeerSessionMessage(ws, att, parsed);
      return;
    }

    if (parsed.type === "rtc_claim" && parsed.corr) {
      const operatorId = String(parsed.body?.operator_id ?? "").trim();
      const sid = String(parsed.body?.sid ?? "").trim();
      if (validRtcSid(sid) && validRtcOperatorId(operatorId) && validRtcCorr(parsed.corr)) {
        await this.claimSession(operatorId, parsed.corr);
      }
      return;
    }

    if (parsed.type === "rtc_answer") {
      const sid = String(parsed.body?.sid ?? "");
      const answer = String(parsed.body?.answer ?? "");
      const row = validRtcSid(sid)
        ? await this.getDeviceExpiry<RtcSignalRow>(`rtc:${sid}`, (value, now) =>
            Math.min(Number(value?.exp) || now, now + RTC_SIGNAL_TTL_MS),
          )
        : null;
      if (!row || row.exp < Date.now() || !validRtcSdp(answer)) return;
      const deviceKid = row.deviceKid ?? row.kid;
      if (row.userId !== att.userId || deviceKid !== att.kid || row.deviceId !== att.deviceId) return;
      const offerFp = rtcFingerprint(row.offer);
      const answerFp = rtcFingerprint(answer);
      if (!offerFp || !answerFp) return;
      const signed = await this.fleet().fetch(
        new Request("https://fleet/rtc-ticket", {
          method: "POST",
          headers: { "content-type": "application/json" },
          body: JSON.stringify({
            sid,
            user_id: row.userId,
            kid: row.kid,
            device_kid: deviceKid,
            device_id: row.deviceId,
            operator_id: row.operatorId,
            offer_fp: offerFp,
            answer_fp: answerFp,
            exp: row.exp,
          }),
        }),
      );
      if (!signed.ok) return;
      const value = (await signed.json()) as {
        statement?: SignedFleetStatement;
        device_statement?: SignedFleetStatement;
      };
      if (!value.statement || !value.device_statement) return;
      row.answer = answer;
      row.ticket = value.statement;
      await this.putDeviceExpiry(`rtc:${sid}`, row, row.exp);
      this.safeSend(ws, JSON.stringify(envelope("rtc_ticket", { sid, statement: value.device_statement })));
      return;
    }

    if (parsed.type === "rtc_closed") {
      const sid = String(parsed.body?.sid ?? "");
      if (validRtcSid(sid)) await this.deleteDeviceExpiry(`rtc:${sid}`);
      return;
    }

    if (parsed.type === "ping" || parsed.type === "heartbeat") {
      const body = parsed.body ?? {};
      const agentVer = agentVerFromBody(body);
      const arch = archFromBody(body);
      if (Array.isArray(body.caps)) att.caps = normalizeCaps(body.caps);
      const permit = normalizePermit(body.permit);
      if (permit) att.permit = permit;
      if (agentVer !== undefined) att.agentVer = agentVer;
      ws.serializeAttachment({
        deviceId: att.deviceId,
        name: att.name ?? att.deviceId ?? "device",
        os: att.os ?? "linux",
        userId: att.userId,
        kid: att.kid,
        caps: att.caps,
        permit: att.permit,
        agentVer: att.agentVer,
        connectionId: att.connectionId,
      });
      const marked = await this.mark("touch", att.deviceId ?? "unknown", {
        name: att.name ?? att.deviceId ?? "device",
        os: att.os ?? "linux",
        userId: att.userId,
        kid: att.kid,
        connectionId: att.connectionId,
        ...(agentVer !== undefined ? { agentVer } : {}),
        ...(Array.isArray(body.caps) ? { caps: normalizeCaps(body.caps) } : {}),
        ...(permit ? { permit } : {}),
        ...(arch !== undefined ? { arch } : {}),
      });
      if (!marked.ok) {
        ws.close(1008, "token reset");
        return;
      }
      this.noteBeat();
      this.safeSend(ws, JSON.stringify(envelope("pong", updateAdvert(this.env), parsed.id)));
      return;
    }

    if (parsed.type === "screen") {
      if (parsed.corr) {
        await this.putScreen(parsed.corr, boundedStoredPayload("screen", parsed.body));
      }
      return;
    }

    if (parsed.type === "accepted" && parsed.corr) {
      if (isHubResultDone(await this.readStoredResult(parsed.corr))) return;
      await this.putDeviceExpiry(
        `res:${parsed.corr}`,
        { status: "running", pane_id: parsed.body.pane_id },
        Date.now() + DEVICE_ACTIVE_SESSION_TTL_MS,
      );
      return;
    }

    if (parsed.type === "plugin_accepted" && parsed.corr) {
      if (isHubResultDone(await this.readStoredResult(parsed.corr))) return;
      await this.putDeviceExpiry(
        `res:${parsed.corr}`,
        { status: parsed.body.status ?? "running" },
        Date.now() + DEVICE_ACTIVE_SESSION_TTL_MS,
      );
      return;
    }

    if (parsed.type === "plugin_result" && parsed.corr) {
      const previous = await this.readStoredResult(parsed.corr);
      const stored = boundedStoredPayload("plugin_result", {
        status: "done",
        ok: parsed.body.ok ?? false,
        result: parsed.body.result,
        error: parsed.body.error ?? "",
        t: parsed.t,
      });
      if (previous && Object.hasOwn(previous, STORED_RESULT_OWNER)) {
        stored[STORED_RESULT_OWNER] = previous[STORED_RESULT_OWNER];
      }
      await this.putDeviceExpiry(`res:${parsed.corr}`, stored, Date.now() + DEVICE_RESULT_TTL_MS);
      await this.finishSession(parsed.corr);
      this.resultWaiters.notify(parsed.corr, stored);
      return;
    }

    if (parsed.type === "result" && parsed.corr) {
      const previous = await this.readStoredResult(parsed.corr);
      const stored = boundedStoredPayload("result", {
        ...parsed.body,
        ...(previous && Object.hasOwn(previous, STORED_RESULT_OWNER) ? { [STORED_RESULT_OWNER]: previous[STORED_RESULT_OWNER] } : {}),
        t: parsed.t,
      });
      await this.putDeviceExpiry(`res:${parsed.corr}`, stored, Date.now() + DEVICE_RESULT_TTL_MS);
      await this.finishSession(parsed.corr);
      this.resultWaiters.notify(parsed.corr, stored);
    }
  }

  async alarm() {
    const now = Date.now();
    const migration = await adoptLegacyExpiryRows(
      this.ctx.storage,
      DEVICE_EXPIRY_NAMESPACE,
      [
        {
          prefix: "res:",
          expiresAt: (value, observedAt) =>
            isHubResultDone(value as Record<string, unknown> | null)
              ? observedAt + DEVICE_RESULT_TTL_MS
              : observedAt + DEVICE_ACTIVE_SESSION_TTL_MS,
        },
        {
          prefix: "screen:",
          expiresAt: (_value, observedAt) => observedAt + DEVICE_SCREEN_TTL_MS,
        },
        {
          prefix: "own:",
          expiresAt: (_value, observedAt) => observedAt + DEVICE_ACTIVE_SESSION_TTL_MS,
        },
        {
          prefix: "live:",
          expiresAt: (_value, observedAt) => observedAt + DEVICE_ACTIVE_SESSION_TTL_MS,
        },
        {
          prefix: "alive:",
          expiresAt: (_value, observedAt) => observedAt + DEVICE_ACTIVE_SESSION_TTL_MS,
        },
        {
          prefix: "rtc:",
          expiresAt: (value, observedAt) => {
            const exp = Number(
              value && typeof value === "object" && !Array.isArray(value)
                ? (value as { exp?: unknown }).exp
                : 0,
            );
            return Number.isFinite(exp) && exp > 0
              ? Math.min(exp, observedAt + RTC_SIGNAL_TTL_MS)
              : observedAt + 1;
          },
        },
      ],
      now,
    );
    const nextExpiry = await sweepExpiryIndex(this.ctx.storage, DEVICE_EXPIRY_NAMESPACE, now);
    const next = Math.min(
      migration.pending ? now + 1 : migration.nextReconcileAt,
      nextExpiry || Number.POSITIVE_INFINITY,
    );
    await this.ctx.storage.setAlarm(next);
  }

  async webSocketClose(ws: WebSocket, code?: number, reason?: string) {
    try {
      // 1005 and 1006 report a close without a code. They cannot be sent back:
      // close() would throw and leave the socket half open.
      const echo = typeof code === "number" && (code === 1000 || (code >= 3000 && code <= 4999));
      ws.close(echo ? code : 1000, reason || "closed");
    } catch {
      // Already closed.
    }
    await this.releaseClosedSocket(ws);
  }

  async webSocketError(ws: WebSocket, _error: unknown) {
    try {
      ws.close(1011, "error");
    } catch {
      // Already closed.
    }
    await this.releaseClosedSocket(ws);
  }

  private async releaseClosedSocket(ws: WebSocket) {
    const att = (ws.deserializeAttachment() ?? {}) as {
      deviceId?: string;
      name?: string;
      os?: string;
      userId?: string;
      kid?: string;
      connectionId?: string;
    };
    if (att.deviceId) {
      const isSleeping = this.sleeping || Boolean(await this.ctx.storage.get<boolean>("sleeping"));
      const wake = await this.ctx.storage.get<{ provider?: string; token?: string }>("wake_push");
      if (isSleeping && wake?.provider === "fcm" && wake.token && this.env.FCM_SERVICE_ACCOUNT_JSON) {
        // Intentional Wake-on-Push sleep: keep the device wakeable/online in the
        // catalog so the next operator call triggers an FCM high-priority wake.
        return;
      }
      // Every socket releases its own generation. FleetDO's connection-id CAS
      // makes replacement closes harmless and still lets the newest socket
      // mark itself offline if close events arrive out of order.
      await this.mark("release", att.deviceId, {
        name: att.name ?? att.deviceId,
        os: att.os ?? "linux",
        userId: att.userId,
        kid: att.kid,
        connectionId: att.connectionId,
      });
    }
  }

  private async storeWakePush(deviceId: string, raw: unknown) {
    if (!raw || typeof raw !== "object" || Array.isArray(raw)) return;
    const obj = raw as Record<string, unknown>;
    const provider = String(obj.provider ?? "").trim().toLowerCase();
    const token = String(obj.token ?? "").trim();
    if (provider !== "fcm" || token.length < 20 || token.length > 512) return;
    await this.ctx.storage.put("wake_push", {
      provider,
      token,
      deviceId,
      updatedAt: Date.now(),
    });
  }

  private async ensureDeviceSocket(timeoutMs = WAKE_WAIT_MS): Promise<WebSocket | null> {
    const open = this.getOpenSocket();
    if (open) return open;
    if (!this.env.FCM_SERVICE_ACCOUNT_JSON) return null;
    const wake = await this.ctx.storage.get<{
      provider?: string;
      token?: string;
      deviceId?: string;
    }>("wake_push");
    if (!wake || wake.provider !== "fcm" || !wake.token) return null;

    let resolver: ((ws: WebSocket) => void) | null = null;
    const wait = new Promise<WebSocket | null>((resolve) => {
      const timer = setTimeout(() => {
        if (resolver) this.wakeWaiters.delete(resolver);
        resolve(null);
      }, timeoutMs);
      resolver = (ws: WebSocket) => {
        clearTimeout(timer);
        this.wakeWaiters.delete(resolver!);
        resolve(ws);
      };
      this.wakeWaiters.add(resolver);
    });

    const now = Date.now();
    if (now - this.lastWakeSentAt > 3000) {
      this.lastWakeSentAt = now;
      const res = await sendFcmWake(
        this.env.FCM_SERVICE_ACCOUNT_JSON,
        wake.token,
      );
      if (res.unregistered) {
        await this.ctx.storage.delete("wake_push");
        await this.ctx.storage.delete("sleeping");
        this.sleeping = false;
        if (resolver) this.wakeWaiters.delete(resolver);
        return null;
      }
    }

    const already = this.getOpenSocket();
    if (already) {
      if (resolver) this.wakeWaiters.delete(resolver);
      return already;
    }
    return await wait;
  }

  private isSocketOpen(ws: WebSocket): boolean {
    // WebSocket.OPEN === 1 in workerd & standard WebSocket API.
    const state = (ws as { readyState?: number }).readyState;
    return state === undefined || state === 1;
  }

  private getOpenSockets(): WebSocket[] {
    const raw = this.ctx.getWebSockets();
    const open: WebSocket[] = [];
    // Prefer newest sockets first so a freshly reconnected session wins over a
    // closing predecessor still draining its close handshake.
    for (let i = raw.length - 1; i >= 0; i -= 1) {
      const ws = raw[i]!;
      if (this.isSocketOpen(ws)) {
        open.push(ws);
      } else {
        try {
          ws.close(1000, "cleanup");
        } catch {
          // Already closed.
        }
      }
    }
    return open;
  }

  private getOpenSocket(): WebSocket | null {
    return this.getOpenSockets()[0] ?? null;
  }

  private safeSend(ws: WebSocket, payload: string): boolean {
    if (!this.isSocketOpen(ws)) return false;
    try {
      ws.send(payload);
      return true;
    } catch {
      try {
        ws.close(1011, "send failed");
      } catch {
        // Already closed.
      }
      return false;
    }
  }

  private sendToActive(preferred: WebSocket | null, payload: string): boolean {
    if (preferred && this.safeSend(preferred, payload)) {
      return true;
    }
    for (const ws of this.getOpenSockets()) {
      if (ws === preferred) continue;
      if (this.safeSend(ws, payload)) {
        return true;
      }
    }
    return false;
  }

  private fleet() {
    return this.env.FLEET.get(this.env.FLEET.idFromName("fleet"));
  }

  private async handlePeerSessionMessage(ws: WebSocket, att: WsAttachment, parsed: Envelope) {
    const sessionId = String(parsed.body?.session_id ?? "");
    if (
      !validPeerSessionId(sessionId) ||
      !att.userId ||
      !att.kid ||
      !att.deviceId ||
      !normalizeCaps(att.caps).includes(PEER_SESSION_PROTOCOL)
    ) {
      this.safeSend(
        ws,
        JSON.stringify(
          envelope("peer_session_update", {
            session_id: sessionId,
            ok: false,
            status: 400,
            error: "invalid peer session request",
          }),
        ),
      );
      return;
    }
    const action =
      parsed.type === "peer_session_authorized"
        ? "authorize"
        : parsed.type === "peer_session_signal"
          ? "signal"
          : "event";
    const reservation = await reservePeerSession(this.fleet(), att.userId, sessionId);
    if (!reservation.ok) {
      const value = (await reservation.json().catch(() => ({}))) as Record<string, unknown>;
      this.safeSend(
        ws,
        JSON.stringify(
          envelope("peer_session_update", {
            session_id: sessionId,
            ok: false,
            status: reservation.status,
            error: String(value.error ?? "peer session reservation failed"),
            ...value,
          }),
        ),
      );
      return;
    }
    const { session_id: _sessionId, ...payload } = parsed.body;
    const response = await this.env.PEER_SESSION.get(
      this.env.PEER_SESSION.idFromName(sessionId),
    ).fetch(
      new Request(`https://peer-session/${action}`, {
        method: "POST",
        headers: {
          "content-type": "application/json",
          "x-fleet-user": att.userId,
          "x-fleet-kid": att.kid,
          "x-peer-caller-kind": "device",
          "x-peer-caller-id": att.deviceId,
        },
        body: JSON.stringify(payload),
      }),
    );
    const value = (await response.json().catch(() => ({}))) as Record<string, unknown>;
    const session =
      value.session && typeof value.session === "object"
        ? (value.session as Record<string, unknown>)
        : null;
    this.safeSend(
      ws,
      JSON.stringify(
        envelope("peer_session_update", {
          session_id: sessionId,
          ok: response.ok,
          status: response.status,
          ...(typeof session?.phase === "string" ? { phase: session.phase } : {}),
          ...value,
        }),
      ),
    );
  }

  private async handlePeerSessionAck(att: WsAttachment, parsed: Envelope) {
    const sessionId = String(parsed.body?.session_id ?? "");
    const deliveryId = String(parsed.body?.delivery_id ?? "");
    if (
      !validPeerSessionId(sessionId) ||
      !/^ps:[a-zA-Z0-9:._@-]{1,384}$/.test(deliveryId) ||
      !att.userId ||
      !att.kid ||
      !att.deviceId ||
      !normalizeCaps(att.caps).includes(PEER_SESSION_PROTOCOL)
    ) {
      return;
    }
    const reservation = await reservePeerSession(this.fleet(), att.userId, sessionId);
    if (!reservation.ok) return;
    const response = await this.env.PEER_SESSION.get(
      this.env.PEER_SESSION.idFromName(sessionId),
    ).fetch(
      new Request("https://peer-session/delivery/ack", {
        method: "POST",
        headers: {
          "content-type": "application/json",
          "x-fleet-user": att.userId,
          "x-fleet-kid": att.kid,
          "x-peer-caller-kind": "device",
          "x-peer-caller-id": att.deviceId,
        },
        body: JSON.stringify({ delivery_id: deliveryId }),
      }),
    );
    if (!response.ok) return;
    await this.ctx.storage.transaction(async (txn) => {
      const key = "peer-delivery-ids";
      const now = Date.now();
      const current = ((await txn.get<PeerDeliveryState[]>(key)) ?? []).filter(
        (item) => item.at + PEER_SESSION_TTL_MS > now,
      );
      const known = current.find((item) => item.id === deliveryId);
      if (known) {
        known.state = "acked";
        known.at = now;
        await txn.put(key, current);
      }
    });
  }

  private noteBeat() {
    this.beatSeq += 1;
    const waiters = this.beatWaiters.splice(0);
    for (const w of waiters) w();
  }

  private waitDesktop(corr: string, waitMs: number): Promise<Record<string, unknown> | undefined> {
    return new Promise((resolve) => {
      const timer = setTimeout(() => {
        this.desktopWaiters.delete(corr);
        resolve(undefined);
      }, waitMs);
      this.desktopWaiters.set(corr, { resolve, timer });
    });
  }

  private noteDesktop(corr: string, body: Record<string, unknown>): boolean {
    if (!corr) return false;
    const waiter = this.desktopWaiters.get(corr);
    if (!waiter) return false;
    clearTimeout(waiter.timer);
    this.desktopWaiters.delete(corr);
    waiter.resolve(body);
    return true;
  }

  private rememberRtcDesktopResult(corr: string, body: Record<string, unknown>) {
    if (!validRtcCorr(corr)) return;
    const now = Date.now();
    for (const [key, row] of this.rtcDesktopResults) {
      if (row.expiresAt <= now) this.rtcDesktopResults.delete(key);
    }
    while (this.rtcDesktopResults.size >= 32) {
      const oldest = this.rtcDesktopResults.keys().next().value;
      if (typeof oldest !== "string") break;
      this.rtcDesktopResults.delete(oldest);
    }
    this.rtcDesktopResults.set(corr, { body, expiresAt: now + 15_000 });
  }

  private takeRtcDesktopResult(corr: string): Record<string, unknown> | undefined {
    const row = this.rtcDesktopResults.get(corr);
    this.rtcDesktopResults.delete(corr);
    if (!row || row.expiresAt <= Date.now()) return undefined;
    return row.body;
  }

  private waitNextBeat(waitMs: number): Promise<boolean> {
    const start = this.beatSeq;
    return new Promise((resolve) => {
      const onBeat = () => {
        clearTimeout(timer);
        resolve(true);
      };
      const timer = setTimeout(() => {
        this.beatWaiters = this.beatWaiters.filter((w) => w !== onBeat);
        resolve(this.beatSeq > start);
      }, waitMs);
      this.beatWaiters.push(onBeat);
    });
  }

  private async ensureDeviceLifecycle(): Promise<void> {
    if (this.lifecycleScheduled) return;
    try {
      await ensureExpiryLifecycle(this.ctx.storage, DEVICE_EXPIRY_NAMESPACE);
      this.lifecycleScheduled = true;
    } catch (error) {
      this.lifecycleScheduled = false;
      throw error;
    }
  }

  private putDeviceExpiry<T>(key: string, value: T, expiresAt: number): Promise<void> {
    return putExpiring(this.ctx.storage, DEVICE_EXPIRY_NAMESPACE, key, value, expiresAt);
  }

  private getDeviceExpiry<T>(
    key: string,
    legacyExpiresAt: (value: T, now: number) => number,
  ): Promise<T | undefined> {
    return getExpiring(this.ctx.storage, DEVICE_EXPIRY_NAMESPACE, key, legacyExpiresAt);
  }

  private deleteDeviceExpiry(key: string): Promise<void> {
    return deleteExpiring(this.ctx.storage, DEVICE_EXPIRY_NAMESPACE, key);
  }

  private putScreen(corr: string, value: Record<string, unknown>): Promise<void> {
    return putExpiringWithLazyRefresh(
      this.ctx.storage,
      DEVICE_EXPIRY_NAMESPACE,
      `screen:${corr}`,
      value,
      Date.now() + DEVICE_SCREEN_TTL_MS,
      Math.floor(DEVICE_SCREEN_TTL_MS / 2),
    );
  }

  private readStoredResult(corr: string): Promise<Record<string, unknown> | undefined> {
    return this.getDeviceExpiry<Record<string, unknown>>(`res:${corr}`, (value, now) =>
      isHubResultDone(value) ? now + DEVICE_RESULT_TTL_MS : now + DEVICE_ACTIVE_SESSION_TTL_MS,
    );
  }

  private async claimSession(fp: string, corr: string) {
    const expiresAt = Date.now() + DEVICE_ACTIVE_SESSION_TTL_MS;
    await this.putDeviceExpiry(`own:${corr}`, fp, expiresAt);
    await this.putDeviceExpiry(`live:${fp}`, corr, expiresAt);
    const alive =
      (await this.getDeviceExpiry<string[]>(
        `alive:${fp}`,
        (_value, now) => now + DEVICE_ACTIVE_SESSION_TTL_MS,
      )) ?? [];
    const next = alive.filter((value) => typeof value === "string" && value !== corr);
    next.push(corr);
    await this.putDeviceExpiry(`alive:${fp}`, next.slice(-DEVICE_ALIVE_LIMIT), expiresAt);
  }

  private async finishSession(corr: string) {
    const fp = await this.getDeviceExpiry<string>(
      `own:${corr}`,
      (_value, now) => now + DEVICE_ACTIVE_SESSION_TTL_MS,
    );
    if (fp === undefined) return;
    const result = await this.readStoredResult(corr);
    const expiresAt = Date.now() + DEVICE_RESULT_TTL_MS;
    if (result) {
      await this.putDeviceExpiry(
        `res:${corr}`,
        { ...result, [STORED_RESULT_OWNER]: fp },
        expiresAt,
      );
    }
    await this.deleteDeviceExpiry(`own:${corr}`);
    const alive =
      (await this.getDeviceExpiry<string[]>(
        `alive:${fp}`,
        (_value, now) => now + DEVICE_ACTIVE_SESSION_TTL_MS,
      )) ?? [];
    const nextAlive = alive.filter((c) => c !== corr);
    if (nextAlive.length > 0) {
      await this.putDeviceExpiry(
        `alive:${fp}`,
        nextAlive,
        Date.now() + DEVICE_ACTIVE_SESSION_TTL_MS,
      );
    } else {
      await this.deleteDeviceExpiry(`alive:${fp}`);
    }
    const live = await this.getDeviceExpiry<string>(
      `live:${fp}`,
      (_value, now) => now + DEVICE_ACTIVE_SESSION_TTL_MS,
    );
    if (live === corr) await this.putDeviceExpiry(`live:${fp}`, corr, expiresAt);
  }

  private async resolveSession(fp: string, ticket?: string | null) {
    const corr = ticket == null ? "" : String(ticket).trim();
    let owner = corr
      ? await this.getDeviceExpiry<string>(
          `own:${corr}`,
          (_value, now) => now + DEVICE_ACTIVE_SESSION_TTL_MS,
        )
      : undefined;
    if (corr && owner === undefined) {
      const result = await this.readStoredResult(corr);
      if (result && Object.hasOwn(result, STORED_RESULT_OWNER)) {
        owner = String(result[STORED_RESULT_OWNER] ?? "");
      }
    }
    const live =
      (await this.getDeviceExpiry<string>(
        `live:${fp}`,
        (_value, now) => now + DEVICE_ACTIVE_SESSION_TTL_MS,
      )) ?? "";
    return resolveTicket({ fingerprint: fp, ticket: corr, owner, live });
  }

  private async mark(
    mode: "claim" | "touch" | "release",
    id: string,
    extra: {
      name: string;
      os: string;
      agentVer?: string;
      arch?: string;
      userId?: string;
      kid?: string;
      connectionId?: string;
      caps?: string[];
      permit?: "off" | "ask" | "allow";
    },
  ): Promise<Response> {
    const row: DeviceRow = {
      id,
      name: extra.name,
      os: extra.os,
      online: mode !== "release",
      lastSeen: Date.now(),
      agentVer: extra.agentVer,
      arch: extra.arch,
      userId: extra.userId,
      connectionId: extra.connectionId,
    };
    if (Array.isArray(extra.caps)) row.caps = extra.caps;
    if (extra.permit) row.permit = extra.permit;
    if (!extra.userId || !extra.kid) {
      return json({ error: "device presence requires current token" }, 401);
    }
    const path = `/${mode}-device`;
    return this.fleet().fetch(
      new Request(`https://fleet${path}`, {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ ...row, kid: extra.kid }),
      }),
    );
  }
}

async function resolveSession(request: Request, fleet: DurableObjectStub): Promise<Actor | null> {
  const res = await fleet.fetch(new Request("https://fleet/resolve", { headers: request.headers }));
  const sess = (await res.json()) as Actor;
  return sess.id ? sess : null;
}

async function putOpsBanned(fleet: DurableObjectStub, id: string, banned: boolean) {
  const res = await fleet.fetch(
    new Request("https://fleet/ops-banned", {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ id, banned }),
    }),
  );
  if (!res.ok) return null;
  return (await res.json()) as { id: string; banned: boolean };
}

async function dispatchOps(
  request: Request,
  env: Env,
  fleet: DurableObjectStub,
  path: string,
): Promise<Response> {
  const sess = await resolveSession(request, fleet);
  if (!isOpsAdmin(sess, env.ADMIN_EMAILS)) {
    return handleOpsRoute({
      path,
      method: request.method,
      actor: sess,
      adminEmails: env.ADMIN_EMAILS,
    });
  }
  let catalog: { users?: unknown[]; devices?: unknown[] } = {};
  if (path !== "/ops") {
    const res = await fleet.fetch(new Request("https://fleet/ops-catalog"));
    catalog = (await res.json()) as { users?: unknown[]; devices?: unknown[] };
  }
  return handleOpsRoute({
    path,
    method: request.method,
    actor: sess,
    adminEmails: env.ADMIN_EMAILS,
    users: catalog.users,
    devices: catalog.devices,
    body:
      path === "/v1/ops/banned"
        ? ((await request.json().catch(() => ({}))) as { id?: string; banned?: boolean })
        : undefined,
    setBanned: (id, banned) => putOpsBanned(fleet, id, banned),
  });
}

async function dispatchMcpSse(request: Request, env: Env): Promise<Response> {
  const url = new URL(request.url);
  const origin = request.headers.get("origin");
  if (origin && origin !== url.origin) return json({ error: "origin not allowed" }, 403);
  if (request.method === "OPTIONS") return new Response(null, { status: 204, headers: CORS });

  if (request.method !== "GET" && request.method !== "POST") {
    return new Response(null, { status: 405, headers: { allow: "GET, POST" } });
  }
  const actor = await resolveMcpBearer(request, env);
  if (actor instanceof Response) return actor;

  if (request.method === "GET") {
    const sessionId = crypto.randomUUID();
    const stub = env.MCP.get(env.MCP.idFromName(sessionId));
    return stub.fetch(
      new Request(`https://mcp/open?sessionId=${encodeURIComponent(sessionId)}`, {
        headers: {
          "x-fleet-actor": actor.id,
          "x-fleet-kid": actor.kid,
        },
      }),
    );
  }

  if (request.method === "POST") {
    const sessionId = url.searchParams.get("sessionId") ?? "";
    if (!validMcpSessionId(sessionId)) {
      return json({ error: "MCP session not found" }, 404);
    }
    let body: string;
    try {
      body = await readBoundedText(request);
    } catch (error) {
      if (error instanceof BodyLimitError) return json({ error: error.message }, error.status);
      throw error;
    }
    const stub = env.MCP.get(env.MCP.idFromName(sessionId));
    return stub.fetch(
      new Request("https://mcp/message", {
        method: "POST",
        headers: {
          "content-type": request.headers.get("content-type") || "application/json",
          "x-fleet-actor": actor.id,
          "x-fleet-kid": actor.kid,
        },
        body,
      }),
    );
  }

  return new Response(null, { status: 405, headers: { allow: "GET, POST" } });
}

async function dispatchMcpHttp(request: Request, env: Env): Promise<Response> {
  const url = new URL(request.url);
  const origin = request.headers.get("origin");
  if (origin && origin !== url.origin) return json({ error: "origin not allowed" }, 403);
  if (request.method === "OPTIONS") return new Response(null, { status: 204, headers: CORS });

  if (request.method !== "POST" && request.method !== "DELETE") {
    return new Response(null, { status: 405, headers: { allow: "POST, DELETE", ...CORS } });
  }
  // Authenticate before parsing any body or looking up attacker-supplied session IDs.
  const actor = await resolveMcpBearer(request, env);
  if (actor instanceof Response) return actor;
  const headers = {
    "content-type": "application/json",
    "x-fleet-actor": actor.id,
    "x-fleet-kid": actor.kid,
  };

  const sessionId = request.headers.get("mcp-session-id")?.trim() ?? "";
  if (request.method === "DELETE") {
    if (!validMcpSessionId(sessionId)) return json({ error: "MCP session not found" }, 404);
    const stub = env.MCP.get(env.MCP.idFromName(sessionId));
    return stub.fetch(new Request("https://mcp/http-close", { method: "DELETE", headers }));
  }

  let message: JsonRpcMessage | null;
  try {
    message = JSON.parse(await readBoundedText(request));
  } catch (error) {
    if (error instanceof BodyLimitError) return json({ error: error.message }, error.status);
    if (!(error instanceof SyntaxError)) throw error;
    message = null;
  }
  if (!isJsonRpcMessage(message))
    return jsonRpcError(null, -32700, "invalid JSON-RPC message", 400);

  if (!sessionId) {
    if (!isInitializeMessage(message) || message.id === undefined) {
      return jsonRpcError(message.id ?? null, -32600, "initialize request required", 400);
    }
    const nextSessionId = crypto.randomUUID();
    const stub = env.MCP.get(env.MCP.idFromName(nextSessionId));
    const response = await stub.fetch(
      new Request("https://mcp/http-open", {
        method: "POST",
        headers,
        body: JSON.stringify(message),
      }),
    );
    if (!response.ok) return response;
    const responseHeaders = new Headers(response.headers);
    responseHeaders.set("Mcp-Session-Id", nextSessionId);
    for (const [key, value] of Object.entries(CORS)) responseHeaders.set(key, value);
    return new Response(response.body, { status: response.status, headers: responseHeaders });
  }

  if (!validMcpSessionId(sessionId)) return json({ error: "MCP session not found" }, 404);
  const stub = env.MCP.get(env.MCP.idFromName(sessionId));
  return stub.fetch(
    new Request("https://mcp/http-message", {
      method: "POST",
      headers,
      body: JSON.stringify(message),
    }),
  );
}

async function resolveMcpBearer(
  request: Request,
  env: Env,
): Promise<(Actor & { kid: string }) | Response> {
  const token = bearerToken(request.headers.get("authorization"));
  if (!token) {
    return json({ error: "Authorization: Bearer <Hub token> required" }, 401);
  }
  const fleet = env.FLEET.get(env.FLEET.idFromName("fleet"));
  const resolved = await fleet.fetch(
    new Request("https://fleet/resolve-bearer", {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ token }),
    }),
  );
  const actor = (await resolved.json().catch(() => ({}))) as Actor & {
    kid?: string;
    error?: string;
    code?: string;
  };
  if (!resolved.ok || !actor.id || !actor.kid) {
    const code = actor.code === DEVICE_TOKEN_CODE ? { code: actor.code } : {};
    return json(
      { error: actor.error || "unauthorized", ...code },
      resolved.ok ? 401 : resolved.status,
    );
  }
  return { ...actor, kid: actor.kid };
}

function validMcpSessionId(value: string): boolean {
  return /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i.test(value);
}

function configuredOrigin(env: Env): string {
  return hubOrigin(env.HUB_ORIGIN || "https://fleet.ginfo.cc") || "https://fleet.ginfo.cc";
}

function highSecJson(error: string, status = 401) {
  return json({ error, code: "HIGH_SEC" }, status);
}

function deny(resolved: Resolved) {
  if ("error" in resolved && resolved.error) {
    return json(
      resolved.code ? { error: resolved.error, code: resolved.code } : { error: resolved.error },
      resolved.status ?? 401,
    );
  }
  return json({ error: "unauthorized" }, 401);
}

function fleetChallenge(fleet: DurableObjectStub, kid: string, aud: string) {
  const q = new URLSearchParams({ kid, aud });
  return fleet.fetch(new Request(`https://fleet/challenge?${q}`));
}

/** A login made with a user-held key. A machine's opens its connection, an operator's the rest. */
async function resolveKeyLogin(
  ticket: string,
  fleet: DurableObjectStub,
  allowDevice: boolean,
  allowSigned: boolean,
): Promise<Resolved> {
  if (!allowSigned) {
    return { error: "this route does not take a login made with your own key", status: 403 };
  }
  const response = await fleet.fetch(
    new Request("https://fleet/resolve-ticket", {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ ticket }),
    }),
  );
  const data = (await response.json()) as Actor & { error?: string };
  if (!response.ok || !data.id) {
    if (response.status === 403) return { error: data.error || "refused", status: 403 };
    return { error: data.error || "login expired", status: 401, code: "LOGIN_EXPIRED" };
  }
  if ((data.role === "device") !== allowDevice) {
    return { error: DEVICE_TOKEN_DENIED, status: 403, code: DEVICE_TOKEN_CODE };
  }
  return { actor: data };
}

/**
 * Machine tokens are refused unless the route opts in, so a new route is closed
 * to them by default.
 */
async function resolveActor(
  request: Request,
  fleet: DurableObjectStub,
  { allowDevice = false, allowSigned = allowDevice } = {},
): Promise<Resolved> {
  const auth = parseAuthorization(request.headers.get("authorization"));
  if (auth.kind === "ticket") return resolveKeyLogin(auth.token, fleet, allowDevice, allowSigned);
  if (auth.kind === "oaep") {
    const wrapRes = await fleet.fetch(
      new Request("https://fleet/resolve-wrap", {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ kid: auth.kid, wrap: auth.wrap }),
      }),
    );
    const data = (await wrapRes.json()) as Actor & { error?: string; code?: string };
    if (data.error === "banned") return { error: "banned", status: 403 };
    if (wrapRes.ok && data.id) {
      if (data.role !== "owner" && !(allowDevice && data.role === "device")) {
        return { error: DEVICE_TOKEN_DENIED, status: 403, code: DEVICE_TOKEN_CODE };
      }
      return { actor: { id: data.id, email: data.email, kid: data.kid, role: data.role } };
    }
    return {
      error: data.error || HIGH_SEC_KEY_MISMATCH,
      status: wrapRes.status || 401,
      code: data.code || "HIGH_SEC",
    };
  }
  if (auth.kind === "bearer" && (isLegacyFlt(auth.token) || auth.token.startsWith("flt_1."))) {
    return { error: HIGH_SEC_UPGRADE, status: 401, code: "HIGH_SEC" };
  }
  if (cookie(request, "fleet_session")) {
    const sess = await resolveSession(request, fleet);
    if (sess) {
      if (sess.banned) return { error: "banned", status: 403 };
      return { actor: sess };
    }
  }
  return { error: "unauthorized", status: 401 };
}

async function resolveOwnedDevice(
  fleet: DurableObjectStub,
  actor: Actor,
  reference: string,
): Promise<DeviceRow | null> {
  const query = new URLSearchParams({ user: actor.id, ref: reference });
  const response = await fleet.fetch(new Request(`https://fleet/resolve-device?${query}`));
  if (!response.ok) return null;
  const row = (await response.json()) as DeviceRow;
  return row.id && row.userId === actor.id ? row : null;
}

function reservePeerSession(
  fleet: DurableObjectStub,
  userId: string,
  sessionId: string,
): Promise<Response> {
  return fleet.fetch(
    new Request("https://fleet/peer-session-reserve", {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ user_id: userId, session_id: sessionId }),
    }),
  );
}

type PeerProtocolSnapshot = {
  id: string;
  abi: "fleet.plugin.peer.v1";
  transport: "direct_ordered";
  approval: "both_once";
};

function peerEndpointSpec(
  value: unknown,
  protocolId: string,
  side: "source" | "target",
): { endpoint: Record<string, unknown>; protocol: PeerProtocolSnapshot } | null {
  if (!value || typeof value !== "object" || Array.isArray(value)) return null;
  const endpoint = value as Record<string, unknown>;
  const allowed = new Set(["kind", "id", "plugin_id", "plugin_version", "action", "role", "input"]);
  if (Object.keys(endpoint).some((key) => !allowed.has(key))) return null;
  const kind = String(endpoint.kind ?? "");
  const id = String(endpoint.id ?? "");
  if ((kind !== "tool" && kind !== "device") || !/^[a-zA-Z0-9._:@-]{1,128}$/.test(id)) {
    return null;
  }
  const pluginId = String(endpoint.plugin_id ?? "").trim();
  const pluginVersion = String(endpoint.plugin_version ?? "").trim();
  const action = String(endpoint.action ?? "").trim();
  const role = String(endpoint.role ?? "").trim();
  if (role !== side) return null;
  const plugin = officialPlugin(pluginId) as
    | (NonNullable<ReturnType<typeof officialPlugin>> & {
        runtime?: unknown;
        action_specs?: unknown;
        peer_protocols?: unknown;
      })
    | null;
  if (!plugin || plugin.version !== pluginVersion || plugin.runtime !== "peer") return null;
  const actionSpecs = plugin.action_specs;
  if (!actionSpecs || typeof actionSpecs !== "object" || Array.isArray(actionSpecs)) return null;
  const actionSpec = (actionSpecs as Record<string, unknown>)[action];
  if (!actionSpec || typeof actionSpec !== "object" || Array.isArray(actionSpec)) return null;
  const actionRow = actionSpec as Record<string, unknown>;
  if (actionRow.runtime !== "peer" || actionRow.role !== role) return null;
  if (!Array.isArray(plugin.peer_protocols)) return null;
  const peerProtocol = (plugin.peer_protocols as unknown[]).find((candidate: unknown) => {
    if (!candidate || typeof candidate !== "object" || Array.isArray(candidate)) return false;
    const row = candidate as Record<string, unknown>;
    const roles = row.roles;
    return (
      row.id === protocolId &&
      row.abi === "fleet.plugin.peer.v1" &&
      row.transport === "direct_ordered" &&
      row.approval === "both_once" &&
      roles !== null &&
      typeof roles === "object" &&
      !Array.isArray(roles) &&
      (roles as Record<string, unknown>)[role] === action
    );
  }) as Record<string, unknown> | undefined;
  if (!peerProtocol) return null;
  return {
    endpoint: {
      kind,
      id,
      plugin_id: pluginId,
      plugin_version: pluginVersion,
      action,
      role,
      input: endpoint.input ?? null,
    },
    protocol: {
      id: protocolId,
      abi: "fleet.plugin.peer.v1",
      transport: "direct_ordered",
      approval: "both_once",
    },
  };
}

export function isTaskPluginAction(
  plugin: {
    runtime?: unknown;
    actions?: unknown;
    action_specs?: unknown;
  },
  action: string,
): boolean {
  if (!action || !Array.isArray(plugin.actions) || !plugin.actions.includes(action)) return false;
  const specs = plugin.action_specs;
  const spec =
    specs && typeof specs === "object" && !Array.isArray(specs)
      ? (specs as Record<string, unknown>)[action]
      : undefined;
  if (spec !== undefined) {
    if (!spec || typeof spec !== "object" || Array.isArray(spec)) return false;
    return (spec as Record<string, unknown>).runtime === "task";
  }
  return plugin.runtime === undefined || plugin.runtime === "task";
}

function samePeerProtocol(left: PeerProtocolSnapshot, right: PeerProtocolSnapshot): boolean {
  return (
    left.id === right.id &&
    left.abi === right.abi &&
    left.transport === right.transport &&
    left.approval === right.approval
  );
}

function validPeerSessionId(value: string): boolean {
  return /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i.test(value);
}

function withCookies(res: Response, setCookie?: string): Response {
  const headers = new Headers(res.headers);
  if (setCookie) headers.append("set-cookie", setCookie);
  return new Response(res.body, { status: res.status, headers });
}

function withCors(res: Response): Response {
  const headers = new Headers(res.headers);
  for (const [key, value] of Object.entries(CORS)) headers.set(key, value);
  return new Response(res.body, { status: res.status, headers });
}

function cookie(request: Request, name: string): string | null {
  const raw = request.headers.get("cookie") ?? "";
  for (const part of raw.split(";")) {
    const [k, ...rest] = part.trim().split("=");
    if (k === name) return rest.join("=") || null;
  }
  return null;
}

async function pbkdf2(password: string, salt: string): Promise<string> {
  const key = await crypto.subtle.importKey(
    "raw",
    new TextEncoder().encode(password),
    "PBKDF2",
    false,
    ["deriveBits"],
  );
  const bits = await crypto.subtle.deriveBits(
    { name: "PBKDF2", hash: "SHA-256", salt: new TextEncoder().encode(salt), iterations: 100_000 },
    key,
    256,
  );
  return [...new Uint8Array(bits)].map((b) => b.toString(16).padStart(2, "0")).join("");
}

function deviceIdFrom(request: Request): string | null {
  const header = request.headers.get("x-device-id")?.trim();
  if (header) return header;
  const q = new URL(request.url).searchParams.get("id")?.trim();
  return q || null;
}

function validDeviceId(value: unknown): value is string {
  if (typeof value !== "string" || !value || value.trim() !== value) return false;
  return new TextEncoder().encode(value).byteLength <= 256 && !/[\p{Cc}\p{Cf}\p{Cs}]/u.test(value);
}

function validConnectionId(value: unknown): value is string {
  return typeof value === "string" && validPeerSessionId(value);
}

function rtcStunURLs(env: Env): string[] {
  return String(env.RTC_STUN_URLS ?? "")
    .split(",")
    .map((value) => value.trim())
    .filter((value) => value.startsWith("stun:") && value.length <= 512)
    .slice(0, 4);
}

function validRtcSid(value: unknown): value is string {
  return (
    typeof value === "string" &&
    /^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i.test(value)
  );
}

function validRtcSdp(value: unknown): value is string {
  return (
    typeof value === "string" &&
    value.length > 0 &&
    value.length <= RTC_SDP_MAX_BYTES &&
    value.includes("v=0")
  );
}

function rtcFingerprint(sdp: string): string {
  const match = sdp.match(/^a=fingerprint:sha-256\s+([0-9a-f:]+)\s*$/im);
  return match ? match[1]!.replaceAll(":", "").toLowerCase() : "";
}

function validRtcFingerprint(value: unknown): value is string {
  return typeof value === "string" && /^[0-9a-f]{64}$/i.test(value);
}

function validRtcOperatorId(value: string): boolean {
  return value.length > 0 && value.length <= 128 && !hasAsciiControl(value);
}

function validRtcCorr(value: string): boolean {
  return value.length > 0 && value.length <= 128 && !hasAsciiControl(value);
}

function hasAsciiControl(value: string): boolean {
  return [...value].some((char) => {
    const code = char.charCodeAt(0);
    return code <= 31 || code === 127;
  });
}

function sameRtcOwner(row: RtcSignalRow, body: Record<string, unknown>): boolean {
  return (
    row.userId === String(body.user_id ?? "") &&
    row.kid === String(body.kid ?? "") &&
    row.operatorId === String(body.operator_id ?? "")
  );
}

function envelope(type: string, body: Record<string, unknown> = {}, corr?: string): Envelope {
  const env: Envelope = { v: 1, type, id: crypto.randomUUID(), t: Date.now(), body };
  if (corr) env.corr = corr;
  return env;
}

function operatorHeaders(request: Request): Headers {
  const headers = new Headers({ "content-type": "application/json" });
  const fp = fingerprintFromHeaders(request.headers);
  if (fp) headers.set(FLEET_OPERATOR_HEADER, fp);
  return headers;
}

function deviceFingerprint(request: Request, bodyFp?: string): string {
  const headerFp = fingerprintFromHeaders(request.headers);
  if (headerFp) return headerFp;
  return bodyFp == null ? ANON_FINGERPRINT : String(bodyFp).trim();
}

function withFingerprint(body: Record<string, unknown>, fp: string): Record<string, unknown> {
  if (fp) return { ...body, fingerprint: fp };
  return body;
}

function json(data: unknown, status = 200) {
  return new Response(JSON.stringify(data), {
    status,
    headers: { "content-type": "application/json", ...CORS },
  });
}

function jsonRpcError(id: string | number | null, code: number, message: string, status = 200) {
  return json({ jsonrpc: "2.0", id, error: { code, message } }, status);
}

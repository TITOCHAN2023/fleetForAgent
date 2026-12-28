/**
 * Derived machine tokens.
 *
 * An account has one main hub token (role "owner": control and machines) and
 * any number of derived ones (role "device": may only connect a Fleet Sandbox).
 * A derived token is an ordinary flt_1 with its own RSA key, so released agents
 * accept it unchanged. The role lives only in the hub: agents compare the
 * signed payload byte for byte, and an extra claim would be refused.
 *
 * Every derived row names the main key it was issued under. Resetting the main
 * token therefore kills them all, even if cleanup is interrupted.
 */

export const DEVICE_TOKEN_CODE = "DEVICE_TOKEN";
export const DEVICE_TOKEN_DENIED =
  "DEVICE_TOKEN: this is a machine token and can only connect a Fleet Sandbox. Use the main hub token for Fleet Tool, MCP clients and all other control access.";
export const DEVICE_BOUND_CODE = "DEVICE_BOUND";
export const DEVICE_BOUND =
  "DEVICE_BOUND: this device id belongs to another token. Create a machine token that is allowed to replace this machine, or connect it with the main hub token.";

export const DEVICE_TOKEN_LIMIT = 50;
export const DEVICE_TOKEN_LABEL_MAX = 64;
export const DEVICE_TOKEN_MAX_DAYS = 365;
/** For people reading a prefix. Never use it to decide authority. */
export const DEVICE_TOKEN_KID_PREFIX = "d-";
export const DEVICE_TOKEN_EXPIRY_PREFIX = "dexp:";

const DAY_MS = 86_400_000;

export function deviceTokenKey(kid) {
  return `dkey:${kid}`;
}

export function deviceTokenIndexKey(userId) {
  return `dkeys:${userId}`;
}

/** Zero padded, so storage lists the earliest deadline first. */
export function deviceTokenExpiryKey(expiresAt, kid) {
  return `${DEVICE_TOKEN_EXPIRY_PREFIX}${String(expiresAt).padStart(15, "0")}:${kid}`;
}

export function deviceTokenExpiryAt(key) {
  return Number(String(key).slice(DEVICE_TOKEN_EXPIRY_PREFIX.length).split(":")[0]) || 0;
}

export function deviceTokenLive(row, ownerKid, now = Date.now()) {
  return Boolean(
    row &&
    ownerKid &&
    row.parentKid === ownerKid &&
    !row.revokedAt &&
    (!row.expiresAt || row.expiresAt > now),
  );
}

export function parseDeviceTokenRequest(body, now = Date.now()) {
  const value = body && typeof body === "object" && !Array.isArray(body) ? body : {};
  const label = String(value.label ?? "")
    .replace(/[\p{Cc}\p{Cf}]/gu, "")
    .trim();
  if ([...label].length > DEVICE_TOKEN_LABEL_MAX) {
    return { ok: false, error: `label must be at most ${DEVICE_TOKEN_LABEL_MAX} characters` };
  }
  const days = value.expires_in_days ?? 0;
  if (!Number.isInteger(days) || days < 0 || days > DEVICE_TOKEN_MAX_DAYS) {
    return {
      ok: false,
      error: `expires_in_days must be a whole number from 0 (never) to ${DEVICE_TOKEN_MAX_DAYS}`,
    };
  }
  const replace = value.replace_devices ?? [];
  if (
    !Array.isArray(replace) ||
    replace.length > 100 ||
    replace.some((id) => typeof id !== "string" || !id || id.length > 256)
  ) {
    return { ok: false, error: "replace_devices must be a list of device ids" };
  }
  return {
    ok: true,
    label,
    expiresAt: days ? now + days * DAY_MS : 0,
    replaceDevices: [...new Set(replace)],
  };
}

export function publicDeviceToken(row, accountDevices = []) {
  const refused = accountDevices.find((device) => device.id === row.refusedDevice);
  return {
    id: row.kid,
    label: row.label,
    prefix: row.prefix,
    createdAt: row.createdAt,
    expiresAt: row.expiresAt,
    lastUsedAt: row.lastUsedAt,
    // A failed disconnect leaves the dead key listed so it can be retried.
    revoking: Boolean(row.revokedAt),
    // Released agents only log "409", so the owner has to see the reason here.
    refused: refused ? refused.alias || refused.name || refused.id : "",
    devices: accountDevices
      .filter((device) => device.kid === row.kid)
      .map((device) => ({
        id: device.id,
        alias: device.alias ?? "",
        name: device.name ?? "",
        online: Boolean(device.online),
      })),
  };
}

import { getSql } from "@/lib/db";
import {
  DEVICE_TOKEN_KID_PREFIX,
  DEVICE_TOKEN_LIMIT,
  parseDeviceTokenRequest,
} from "../../../packages/fleet-worker/src/device-tokens.mjs";
import { mintTokenV1 } from "../../../packages/fleet-worker/src/tokenv1.mjs";
import { kickKey } from "./live";

export type HubKey = {
  userId: string;
  kid: string;
  priv: string;
  tokenHash: string;
  /** "device" keys may connect a machine and nothing else. */
  role: "owner" | "device";
};

export type MachineToken = {
  id: string;
  label: string;
  prefix: string;
  createdAt: string;
  expiresAt: string;
  lastUsedAt: string;
  devices: string[];
  /** Machine this token could not connect because another token holds it. */
  refused: string;
};

/** The live key with this id. Revoked, expired and orphaned keys are not found. */
export async function findHubKey(kid: string): Promise<HubKey | null> {
  if (!kid) return null;
  const sql = await getSql();
  const rows = await sql<{
    user_id: string;
    priv: string | null;
    token_hash: string;
    role: HubKey["role"];
  }>`
    select user_id, priv, token_hash, 'owner' as role from hub_tokens where kid = ${kid}
    union all
    select d.user_id, d.priv, d.token_hash, 'device' as role
    from hub_device_tokens d
    join hub_tokens t on t.user_id = d.user_id and t.kid = d.parent_kid
    where d.kid = ${kid} and (d.expires_at is null or d.expires_at > now())
  `;
  const row = rows[0];
  if (!row?.priv) return null;
  return {
    userId: row.user_id,
    kid,
    priv: row.priv,
    tokenHash: row.token_hash,
    role: row.role,
  };
}

/**
 * Bind a known device id to the connecting key. False means it belongs to
 * another live key. An id with no row yet is bound when the row is created.
 */
export async function bindDevice(key: HubKey, deviceId: string): Promise<boolean> {
  const sql = await getSql();
  const rows = await sql<{ kid: string | null }>`
    select kid from devices where id = ${deviceId} and user_id = ${key.userId}
  `;
  const bound = rows[0];
  if (key.role === "device" && !(await claimForMachineToken(key, deviceId, bound))) return false;
  if (!bound) return true;
  // Lose the race rather than overwrite a key that connected meanwhile.
  const updated = await sql`
    update devices set kid = ${key.kid}
    where id = ${deviceId} and user_id = ${key.userId} and kid is not distinct from ${bound.kid}
    returning id
  `;
  return updated.length > 0;
}

/** Use the token's right to this id, or record the refusal for its owner. */
async function claimForMachineToken(
  key: HubKey,
  deviceId: string,
  bound: { kid: string | null } | undefined,
): Promise<boolean> {
  const sql = await getSql();
  const rows = await sql<{ replace_devices: string }>`
    select replace_devices from hub_device_tokens where kid = ${key.kid}
  `;
  const replace = JSON.parse(rows[0]?.replace_devices ?? "[]") as string[];
  const allowed =
    !bound ||
    bound.kid === key.kid ||
    replace.includes(deviceId) ||
    (bound.kid !== null && !(await findHubKey(bound.kid)));
  if (!allowed) {
    await sql`update hub_device_tokens set refused_device = ${deviceId} where kid = ${key.kid}`;
    return false;
  }
  await sql`
    update hub_device_tokens
    set last_used_at = now(), refused_device = null,
        replace_devices = ${JSON.stringify(replace.filter((id) => id !== deviceId))}
    where kid = ${key.kid}
  `;
  return true;
}

export async function listMachineTokens(userId: string): Promise<MachineToken[]> {
  const sql = await getSql();
  const rows = await sql<{
    kid: string;
    label: string;
    token_prefix: string;
    created_at: string | Date;
    expires_at: string | Date | null;
    last_used_at: string | Date | null;
    refused_device: string | null;
  }>`
    select d.kid, d.label, d.token_prefix, d.created_at, d.expires_at, d.last_used_at,
           d.refused_device
    from hub_device_tokens d
    join hub_tokens t on t.user_id = d.user_id and t.kid = d.parent_kid
    where d.user_id = ${userId} and (d.expires_at is null or d.expires_at > now())
    order by d.created_at asc
  `;
  const devices = await sql<{ id: string; kid: string | null; label: string }>`
    select id, kid, coalesce(alias, name) as label from devices where user_id = ${userId}
  `;
  const iso = (value: string | Date | null) => (value ? new Date(value).toISOString() : "");
  return rows.map((row) => ({
    id: row.kid,
    label: row.label,
    prefix: row.token_prefix,
    createdAt: iso(row.created_at),
    expiresAt: iso(row.expires_at),
    lastUsedAt: iso(row.last_used_at),
    devices: devices.filter((device) => device.kid === row.kid).map((device) => device.label),
    refused: devices.find((device) => device.id === row.refused_device)?.label ?? "",
  }));
}

export async function createMachineToken(userId: string, aud: string, body: unknown) {
  const wanted = parseDeviceTokenRequest(body);
  if (!wanted.ok) throw new Error(wanted.error);
  const sql = await getSql();
  const main = await sql<{ kid: string | null }>`
    select kid from hub_tokens where user_id = ${userId}
  `;
  const parentKid = main[0]?.kid;
  if (!parentKid) throw new Error("create the main hub token first");
  // Expired and orphaned rows can never work again.
  await sql`
    delete from hub_device_tokens
    where user_id = ${userId} and (parent_kid <> ${parentKid} or expires_at <= now())
  `;
  const count = await sql<{ n: number | string }>`
    select count(*) as n from hub_device_tokens where user_id = ${userId}
  `;
  if (Number(count[0]?.n) >= DEVICE_TOKEN_LIMIT) {
    throw new Error(`at most ${DEVICE_TOKEN_LIMIT} machine tokens per account`);
  }
  const minted = await mintTokenV1({ aud, kidPrefix: DEVICE_TOKEN_KID_PREFIX });
  await sql`
    insert into hub_device_tokens
      (kid, user_id, parent_kid, pub, priv, token_hash, token_prefix, label, replace_devices, expires_at)
    values (
      ${minted.kid}, ${userId}, ${parentKid}, ${minted.pub}, ${minted.priv}, ${minted.hash},
      ${minted.prefix}, ${wanted.label}, ${JSON.stringify(wanted.replaceDevices)},
      ${wanted.expiresAt ? new Date(wanted.expiresAt).toISOString() : null}
    )
  `;
  return { token: minted.raw, id: minted.kid, prefix: minted.prefix };
}

/** One token, or every machine token of the account when kid is empty. */
export async function revokeMachineTokens(userId: string, kid = "") {
  const sql = await getSql();
  const gone = await sql<{ kid: string }>`
    delete from hub_device_tokens
    where user_id = ${userId} and (${kid} = '' or kid = ${kid})
    returning kid
  `;
  for (const row of gone) kickKey(userId, row.kid);
  return { revoked: gone.length };
}

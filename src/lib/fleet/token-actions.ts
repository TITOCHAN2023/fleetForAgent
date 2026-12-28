import { createServerFn } from "@tanstack/react-start";
import { authMiddleware } from "@/lib/auth/middleware";
import { getSql } from "@/lib/db";
import { createMachineToken, listMachineTokens, revokeMachineTokens } from "./device-tokens.server";
import { kickUser } from "./live";
import { hubOrigin, mintHubToken } from "./token";

export type HubTokenMeta = {
  hasToken: boolean;
  prefix: string;
  createdAt: string;
};

export const getHubTokenMeta = createServerFn({ method: "GET" })
  .middleware([authMiddleware])
  .handler(async ({ context }): Promise<HubTokenMeta> => {
    const sql = await getSql();
    const rows = await sql<{ token_prefix: string; created_at: string | Date }>`
      select token_prefix, created_at from hub_tokens where user_id = ${context.userId}
    `;
    const row = rows[0];
    if (!row) return { hasToken: false, prefix: "", createdAt: "" };
    return {
      hasToken: true,
      prefix: row.token_prefix,
      createdAt: row.created_at instanceof Date ? row.created_at.toISOString() : String(row.created_at),
    };
  });

export const issueHubToken = createServerFn({ method: "POST" })
  .middleware([authMiddleware])
  .validator(() => true)
  .handler(async ({ context }) => {
    const minted = await mintHubToken();
    const sql = await getSql();
    await sql`
      insert into hub_tokens (user_id, token_hash, token_prefix, created_at, kid, pub, priv, aud)
      values (
        ${context.userId}, ${minted.hash}, ${minted.prefix}, now(),
        ${minted.kid}, ${minted.pub}, ${minted.priv}, ${minted.aud}
      )
      on conflict (user_id) do update
        set token_hash = excluded.token_hash,
            token_prefix = excluded.token_prefix,
            created_at = now(),
            kid = excluded.kid,
            pub = excluded.pub,
            priv = excluded.priv,
            aud = excluded.aud
    `;
    // Already dead under the old main key. This only clears the rows.
    await revokeMachineTokens(context.userId);
    kickUser(context.userId);
    return { token: minted.raw, prefix: minted.prefix };
  });

export const getMachineTokens = createServerFn({ method: "GET" })
  .middleware([authMiddleware])
  .handler(async ({ context }) => {
    const sql = await getSql();
    const computers = await sql<{ id: string; label: string }>`
      select id, coalesce(alias, name) as label from devices
      where user_id = ${context.userId} order by created_at asc
    `;
    return { tokens: await listMachineTokens(context.userId), computers };
  });

export const issueMachineToken = createServerFn({ method: "POST" })
  .middleware([authMiddleware])
  .validator((data: { label: string; days: number; replace: string }) => data)
  .handler(({ context, data }) =>
    createMachineToken(
      context.userId,
      hubOrigin(process.env.FLEET_HUB_ORIGIN) || "https://fleet.ginfo.cc",
      {
        label: data.label,
        expires_in_days: data.days,
        replace_devices: data.replace ? [data.replace] : [],
      },
    ),
  );

/** An empty id revokes every machine token. */
export const revokeMachineToken = createServerFn({ method: "POST" })
  .middleware([authMiddleware])
  .validator((data: { id: string }) => ({ id: String(data.id) }))
  .handler(({ context, data }) => revokeMachineTokens(context.userId, data.id));

/**
 * What the hub knows about user-held keys (docs/rfcs/user-held-keys.zh.md):
 * public keys, certificates, and which account they belong to. None of it can
 * command a device. Devices pin the owner's key and check every signature, so a
 * wrong row here can hide a machine or misroute a message, and nothing more.
 */
import {
  PublicKey,
  Root,
  fromBase64url,
  toBase64url,
  verifyLogin,
} from "../../fleet-tool/trust-core.mjs";

export const TICKET_DEVICE_MS = 2 * 60_000;
export const TICKET_OPERATOR_MS = 10 * 60_000;
const JOIN_MS = 15 * 60_000;
const JOIN_LIMIT = 16;
/** Storage values are limited to 128 KB. This is about 2800 revoked keys. */
const REVOCATIONS_MAX_BYTES = 90_000;
const BATCH = 100;

export type KeyRole = "operator" | "device";
export type Ticket = { kid: string; userId: string; role: KeyRole; deviceId?: string; exp: number };

type Store = Pick<DurableObjectStorage, "get" | "put" | "delete">;
/** Rows that disappear by themselves. */
export type ExpiringStore = {
  get<T>(key: string): Promise<T | undefined>;
  put<T>(key: string, value: T, expiresAt: number): Promise<void>;
};

type RootRow = { userId: string; key: string; createdAt: number };
type CertRow = { role: "operator" | "enrol" | "device"; cert: string; enrol?: string };
type JoinRow = { key: string; label: string };

/** A refusal that the caller may read. */
export class TrustError extends Error {
  status: number;
  constructor(status: number, message: string) {
    super(message);
    this.status = status;
  }
}

/** Marks a connection or ticket that proved a user-held key. */
export const signedKid = (kid: unknown): kid is string =>
  typeof kid === "string" && kid.startsWith("2:");

export function parseSignedKid(kid: string) {
  const [, root = "", enrol = "", key = ""] = kid.split(":");
  return { root, enrol, key };
}

const rootKey = (root: string) => `trust:root:${root}`;
const userKey = (userId: string) => `trust:user:${userId}`;
const listKey = (root: string) => `trust:list:${root}`;
const goneKey = (root: string, key: string) => `trust:gone:${root}:${key}`;
const certKey = (root: string, key: string) => `trust:cert:${root}:${key}`;
const joinKey = (root: string) => `trust:join:${root}`;
const ticketKey = (hash: string) => `trust:ticket:${hash}`;

function bytes(value: unknown, what: string): Uint8Array {
  if (typeof value !== "string" || value.length > 200_000) throw new TrustError(400, `${what} is missing`);
  try {
    return Uint8Array.from(atob(value), (c) => c.charCodeAt(0));
  } catch {
    throw new TrustError(400, `${what} is not base64`);
  }
}

function base64(data: Uint8Array): string {
  let text = "";
  for (let i = 0; i < data.length; i += 4096) text += String.fromCharCode(...data.subarray(i, i + 4096));
  return btoa(text);
}

function fingerprint(value: unknown): string {
  if (typeof value !== "string" || !/^[\w-]{43}$/.test(value)) {
    throw new TrustError(400, "malformed fingerprint");
  }
  return value;
}

/** Turns a failed check into an answer instead of an internal error. */
function checked<T>(verify: () => T): T {
  try {
    return verify();
  } catch (error) {
    throw new TrustError(403, error instanceof Error ? error.message : "refused");
  }
}

async function ticketHash(ticket: string): Promise<string> {
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(ticket));
  return toBase64url(new Uint8Array(digest));
}

export class TrustAccounts {
  private store: Store;
  private expiring: ExpiringStore;
  private origin: string;

  constructor(store: Store, expiring: ExpiringStore, origin: string) {
    this.store = store;
    this.expiring = expiring;
    this.origin = origin;
  }

  /** The account of a key, or null once the key or its root no longer counts. */
  static async owner(store: Store, kid: string): Promise<{ userId: string; role: KeyRole } | null> {
    const { root, enrol, key } = parseSignedKid(kid);
    const row = root && key ? await store.get<RootRow>(rootKey(root)) : undefined;
    if (!row || (await store.get<string>(userKey(row.userId))) !== root) return null;
    for (const fp of [key, enrol]) {
      if (fp && (await store.get(goneKey(root, fp)))) return null;
    }
    return { userId: row.userId, role: enrol ? "device" : "operator" };
  }

  /** The account's current root, or an empty string. */
  static async rootOf(store: Store, userId: string): Promise<string> {
    return (await store.get<string>(userKey(userId))) ?? "";
  }

  private async root(id: unknown): Promise<{ id: string; row: RootRow; root: Root }> {
    const pin = fingerprint(id);
    const row = await this.store.get<RootRow>(rootKey(pin));
    if (!row || (await this.store.get<string>(userKey(row.userId))) !== pin) {
      throw new TrustError(404, "this hub does not know the owner key");
    }
    const root = new Root(fromBase64url(pin), bytes(row.key, "root key"));
    const list = await this.store.get<string>(listKey(pin));
    if (list) root.updateRevocations(bytes(list, "revocations"));
    return { id: pin, row, root };
  }

  /**
   * Links a root key to an account. The caller proved the account, and the
   * signature proves the key, so nobody can claim a key that is not theirs.
   */
  async link(userId: string, body: Record<string, unknown>): Promise<{ root: string }> {
    const raw = bytes(body.root_key, "root_key");
    const key = checked(() => new PublicKey(raw));
    const id = toBase64url(key.fingerprint);
    checked(() =>
      verifyLogin(key, key.fingerprint, this.origin, Number(body.at), bytes(body.sig, "sig")),
    );
    const known = await this.store.get<RootRow>(rootKey(id));
    if (known && known.userId !== userId) {
      throw new TrustError(409, "this owner key belongs to another account");
    }
    const current = await TrustAccounts.rootOf(this.store, userId);
    if (current && current !== id && body.replace !== true) {
      throw new TrustError(
        409,
        "this account already has an owner key; replacing it disconnects every machine that obeys it",
      );
    }
    if (!known) {
      await this.store.put(rootKey(id), {
        userId,
        key: base64(raw),
        createdAt: Date.now(),
      } satisfies RootRow);
    }
    await this.store.put(userKey(userId), id);
    return { root: id };
  }

  /** Public: everything here is signed, and the asker already has the fingerprints. */
  async certificate(rootId: unknown, keyId: unknown) {
    const { id, row } = await this.root(rootId);
    const cert = await this.store.get<CertRow>(certKey(id, fingerprint(keyId)));
    if (!cert) throw new TrustError(404, "this key has no certificate yet");
    return { root_key: row.key, cert: cert.cert, revocations: await this.list(id) };
  }

  private async list(root: string): Promise<string | undefined> {
    return this.store.get<string>(listKey(root));
  }

  /** What an operator needs to seal a command for one device. */
  async device(kid: string) {
    const { root, key } = parseSignedKid(kid);
    const device = await this.store.get<CertRow>(certKey(root, key));
    const enrol = device?.enrol && (await this.store.get<CertRow>(certKey(root, device.enrol)));
    if (!device || !enrol) throw new TrustError(404, "this machine has no certificate");
    return { enrol_cert: enrol.cert, device_cert: device.cert, revocations: await this.list(root) };
  }

  /** Keeps certificates that the root key signed, so machines can fetch them. */
  async addCertificates(rootId: string, certs: unknown): Promise<void> {
    if (!Array.isArray(certs) || certs.length === 0 || certs.length > 16) {
      throw new TrustError(400, "certs must hold 1 to 16 certificates");
    }
    const { id, root } = await this.root(rootId);
    for (const item of certs) {
      const raw = bytes(item, "certificate");
      let role: "operator" | "enrol" = "enrol";
      let cert;
      try {
        cert = root.verifyEnrol(raw);
      } catch {
        role = "operator";
        cert = checked(() => root.verifyOperator(raw));
      }
      await this.store.put(certKey(id, toBase64url(cert.key.fingerprint)), {
        role,
        cert: base64(raw),
      } satisfies CertRow);
    }
  }

  /** Returns the keys that this list revokes. */
  async revoke(rootId: string, raw: unknown): Promise<Set<string>> {
    const { id, root } = await this.root(rootId);
    const list = bytes(raw, "revocations");
    if (list.length > REVOCATIONS_MAX_BYTES) throw new TrustError(413, "revocation list too long");
    const text = base64(list);
    if (text !== (await this.list(id))) {
      checked(() => root.updateRevocations(list));
    }
    const revoked = root.revoked();
    // Marks first: a list that is stored counts as handled.
    for (let i = 0; i < revoked.length; i += BATCH) {
      const marks = revoked.slice(i, i + BATCH).map((fp) => [goneKey(id, fp), 1] as const);
      await this.store.put(Object.fromEntries(marks));
    }
    await this.store.put(listKey(id), text);
    return new Set(revoked);
  }

  /** Checks certificates and possession of the key, and hands out a ticket. */
  async login(body: Record<string, unknown>) {
    const { id, row, root } = await this.root(body.root);
    const rootFp = root.key.fingerprint;
    const role: KeyRole = body.role === "device" ? "device" : "operator";
    let enrolId = "";
    let deviceId: string | undefined;
    let key: PublicKey;
    if (role === "device") {
      const enrolCert = bytes(body.enrol_cert, "enrol_cert");
      const deviceCert = bytes(body.device_cert, "device_cert");
      const [enrol, device] = checked(() => [
        root.verifyEnrol(enrolCert),
        root.verifyDevice(enrolCert, deviceCert),
      ]);
      ({ key, deviceId } = device);
      enrolId = toBase64url(enrol.key.fingerprint);
      this.proof(key, rootFp, body);
      await this.keep(id, enrolId, { role: "enrol", cert: base64(enrolCert) });
      await this.keep(id, toBase64url(key.fingerprint), {
        role: "device",
        cert: base64(deviceCert),
        enrol: enrolId,
      });
    } else {
      const cert = bytes(body.cert, "cert");
      key = checked(() => root.verifyOperator(cert)).key;
      this.proof(key, rootFp, body);
      await this.keep(id, toBase64url(key.fingerprint), { role: "operator", cert: base64(cert) });
    }
    const ticket = toBase64url(crypto.getRandomValues(new Uint8Array(32)));
    const life = role === "device" ? TICKET_DEVICE_MS : TICKET_OPERATOR_MS;
    const value: Ticket = {
      kid: `2:${id}:${enrolId}:${toBase64url(key.fingerprint)}`,
      userId: row.userId,
      role,
      deviceId,
      exp: Date.now() + life,
    };
    // Only the hash is kept: whoever reads the database cannot use it.
    await this.expiring.put(ticketKey(await ticketHash(ticket)), value, value.exp);
    return { ticket, expires_in: life / 1000, revocations: await this.list(id), userId: row.userId };
  }

  private proof(key: PublicKey, root: Uint8Array, body: Record<string, unknown>): void {
    const signature = bytes(body.sig, "sig");
    checked(() => verifyLogin(key, root, this.origin, Number(body.at), signature));
  }

  private async keep(root: string, key: string, row: CertRow): Promise<void> {
    const name = certKey(root, key);
    if ((await this.store.get<CertRow>(name))?.cert !== row.cert) await this.store.put(name, row);
  }

  async ticket(ticket: unknown): Promise<Ticket | null> {
    if (typeof ticket !== "string" || !/^[\w-]{43}$/.test(ticket)) return null;
    const row = await this.expiring.get<Ticket>(ticketKey(await ticketHash(ticket)));
    return row && row.exp > Date.now() ? row : null;
  }

  /**
   * A new computer leaves its public key for the owner to approve. The owner
   * types the code that the new computer shows; it is part of the fingerprint,
   * so the hub cannot swap the key.
   */
  async requestJoin(body: Record<string, unknown>): Promise<void> {
    const { id } = await this.root(body.root);
    const raw = bytes(body.key, "key");
    const key = checked(() => new PublicKey(raw));
    const label = typeof body.label === "string" ? body.label.replace(/[^ -~]/g, "?").slice(0, 64) : "";
    const open = (await this.expiring.get<Record<string, JoinRow>>(joinKey(id))) ?? {};
    const fp = toBase64url(key.fingerprint);
    // Oldest out, so somebody who floods this cannot block it for long.
    const kept = Object.entries(open).filter(([name]) => name !== fp).slice(1 - JOIN_LIMIT);
    await this.expiring.put(
      joinKey(id),
      Object.fromEntries([...kept, [fp, { key: base64(raw), label }]]),
      Date.now() + JOIN_MS,
    );
  }

  async joinRequests(root: string): Promise<JoinRow[]> {
    return Object.values((await this.expiring.get<Record<string, JoinRow>>(joinKey(root))) ?? {});
  }
}

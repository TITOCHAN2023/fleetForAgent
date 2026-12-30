/**
 * The operator's private keys and what this computer knows about each machine.
 * Everything is in ~/.fleet, readable by this user only. The hub never gets any
 * of it, and nothing here can be restored by the hub.
 */
import { createHash, randomUUID } from "node:crypto";
import { mkdirSync, readFileSync, renameSync, rmSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";
import {
  Identity,
  MAX_OPERATOR_LIFE_MS,
  Root,
  fromBase64url,
  issueOperator,
  toBase64url,
} from "./trust.mjs";

const RENEW_BEFORE_MS = 10 * 86_400_000;

export const keyDirectory = (env = process.env) => env.FLEET_KEYS || join(homedir(), ".fleet");

const decode = (text) => Buffer.from(text, "base64");
const encode = (bytes) => Buffer.from(bytes).toString("base64");

function writePrivate(path, value) {
  const temp = `${path}.${randomUUID()}.tmp`;
  try {
    writeFileSync(temp, `${JSON.stringify(value, null, 2)}\n`, { mode: 0o600, flag: "wx", flush: true });
    renameSync(temp, path);
  } finally {
    rmSync(temp, { force: true });
  }
}

function readJson(path) {
  let text;
  try {
    text = readFileSync(path, "utf8");
  } catch (error) {
    if (error.code === "ENOENT") return null;
    throw error;
  }
  return JSON.parse(text);
}

/** The keys of one person. `root` is there only on the computer that holds it. */
export class KeyStore {
  constructor(directory = keyDirectory()) {
    this.directory = directory;
    this.path = join(directory, "keys.json");
    this.data = readJson(this.path);
    if (this.data && this.data.version !== 2) throw new Error(`${this.path} has an unknown version`);
  }

  get exists() {
    return Boolean(this.data);
  }

  save(changes) {
    const next = { version: 2, ...this.data, ...changes };
    mkdirSync(this.directory, { recursive: true, mode: 0o700 });
    writePrivate(this.path, next);
    this.data = next;
    this.cached = undefined;
  }

  get rootFingerprint() {
    return fromBase64url(this.data.root);
  }

  /** The root private key, or null on other computers. */
  rootIdentity() {
    return this.data?.root_seed ? new Identity(decode(this.data.root_seed)) : null;
  }

  requireRoot() {
    const root = this.rootIdentity();
    if (!root) throw new Error("the owner key is not on this computer; run this where you ran `fleet-tool init`");
    return root;
  }

  operator() {
    this.cached ??= new Identity(decode(this.data.operator_seed));
    return this.cached;
  }

  operatorCert() {
    return this.data.operator_cert ? decode(this.data.operator_cert) : null;
  }

  /** The pinned owner with the revocations known here. */
  root() {
    const root = new Root(this.rootFingerprint, decode(this.data.root_key));
    if (this.data.revocations) root.updateRevocations(decode(this.data.revocations));
    return root;
  }

  revocations() {
    return this.data.revocations ? decode(this.data.revocations) : null;
  }

  /** Takes a newer list from anywhere: the root key signed it. */
  learnRevocations(raw) {
    if (!raw?.length || encode(raw) === this.data.revocations) return;
    const root = this.root();
    const before = root.revocationSeq;
    try {
      root.updateRevocations(raw);
    } catch (error) {
      // An older list is normal when the hub is behind.
      if (before > 0) return;
      throw error;
    }
    this.save({ revocations: encode(raw) });
  }

  /** Where the owner key is, certificates renew themselves. */
  renew(now = Date.now()) {
    const root = this.rootIdentity();
    if (!root || (this.data.operator_expires ?? 0) - now > RENEW_BEFORE_MS) return;
    const expires = now + MAX_OPERATOR_LIFE_MS;
    const cert = issueOperator(root, this.operator().publicKey, now, expires);
    this.save({ operator_cert: encode(cert), operator_expires: expires });
  }
}

/**
 * Remembers the key of each machine and the machine behind each alias. A hub
 * that answers with another machine is then noticed instead of believed. One
 * small file per name, so that several agents can run side by side.
 */
export class KnownDevices {
  constructor(store) {
    this.directory = join(store.directory, "machines", store.data.root.slice(0, 16));
  }

  #path(kind, name) {
    const hash = createHash("sha256").update(`${kind}\0${name}`).digest("hex").slice(0, 40);
    return join(this.directory, `${hash}.json`);
  }

  #write(kind, name, value) {
    mkdirSync(this.directory, { recursive: true, mode: 0o700 });
    writePrivate(this.#path(kind, name), { name, value });
  }

  key(id) {
    return readJson(this.#path("key", id))?.value;
  }

  alias(name) {
    return readJson(this.#path("alias", name))?.value;
  }

  /** Is this name, or the machine behind it, known to have a key? */
  has(reference) {
    return Boolean(this.key(reference) || this.alias(reference));
  }

  /** Throws unless this is the machine that the name meant before. */
  check(reference, id, fingerprint) {
    const meant = this.key(reference) ? reference : this.alias(reference);
    if (meant && meant !== id) {
      throw new Error(
        `"${reference}" used to be machine ${meant}, and the hub now says ${id}. If you moved the name yourself, run: fleet-tool trust ${reference}`,
      );
    }
    const key = toBase64url(fingerprint);
    const known = this.key(id);
    if (known && known !== key) {
      throw new Error(
        `machine ${id} has a new key. If you set it up again, compare "Device key" on its settings page with ${key.slice(0, 12)} and run: fleet-tool trust ${reference}`,
      );
    }
    if (!known) this.#write("key", id, key);
    if (!meant && reference !== id) this.#write("alias", reference, id);
  }

  forget(reference) {
    const id = this.alias(reference) ?? reference;
    rmSync(this.#path("alias", reference), { force: true });
    rmSync(this.#path("key", id), { force: true });
  }
}

export { decode as fromBase64, encode as toBase64 };

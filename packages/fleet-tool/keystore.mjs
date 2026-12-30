/**
 * The operator's private keys and what this computer knows about each machine.
 * Everything is in ~/.fleet, readable by this user only. The hub never gets any
 * of it, and nothing here can be restored by the hub.
 */
import { createHash, randomUUID } from "node:crypto";
import { mkdirSync, readFileSync, renameSync, rmSync, statSync, writeFileSync } from "node:fs";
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

export const RENEW_BEFORE_MS = 10 * 86_400_000;
const LOCK_WAIT_MS = 5_000;
const LOCK_STALE_MS = 30_000;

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

/** Runs `work` while no other fleet-tool process changes the same file. */
function locked(path, work) {
  const lock = `${path}.lock`;
  for (const deadline = Date.now() + LOCK_WAIT_MS; ; ) {
    try {
      writeFileSync(lock, "", { mode: 0o600, flag: "wx" });
      break;
    } catch (error) {
      if (error.code !== "EEXIST") throw error;
    }
    const since = statSync(lock, { throwIfNoEntry: false })?.mtimeMs;
    // Left behind by a process that died: the work takes milliseconds.
    if (since !== undefined && Date.now() - since > LOCK_STALE_MS) rmSync(lock, { force: true });
    else if (Date.now() > deadline) throw new Error(`another fleet-tool is changing ${path}; try again`);
    else Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 20);
  }
  try {
    return work();
  } finally {
    rmSync(lock, { force: true });
  }
}

/** The keys of one person. `root` is there only on the computer that holds it. */
export class KeyStore {
  constructor(directory = keyDirectory()) {
    this.directory = directory;
    this.path = join(directory, "keys.json");
    this.reload();
  }

  /** Takes over what other fleet-tool processes saved. */
  reload() {
    const data = readJson(this.path);
    if (data && data.version !== 2) throw new Error(`${this.path} has an unknown version`);
    if (this.data && this.data.root !== data?.root) {
      throw new Error(`${this.path} was replaced or removed; start fleet-tool again`);
    }
    if (this.data?.operator_seed !== data?.operator_seed) this.cached = undefined;
    this.data = data;
  }

  get exists() {
    return Boolean(this.data);
  }

  /**
   * `change` sees the newest data and returns the fields to replace, or nothing.
   * An MCP server runs for days, so its own copy may be old.
   */
  update(change) {
    mkdirSync(this.directory, { recursive: true, mode: 0o700 });
    locked(this.path, () => {
      this.reload();
      const changes = change(this.data);
      if (!changes) return;
      writePrivate(this.path, { version: 2, ...this.data, ...changes });
      this.reload();
    });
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
    this.update(() => {
      const root = this.root();
      const before = root.revocationSeq;
      try {
        root.updateRevocations(raw);
      } catch (error) {
        // An older list is normal when the hub is behind.
        if (before > 0) return null;
        throw error;
      }
      return { revocations: encode(raw) };
    });
  }

  /** Where the owner key is, certificates renew themselves. */
  renew(now = Date.now()) {
    const due = () => (this.data.operator_expires ?? 0) - now <= RENEW_BEFORE_MS;
    if (!this.data.root_seed || !due()) return;
    this.update(() => {
      const root = this.rootIdentity();
      if (!root || !due()) return null;
      const expires = now + MAX_OPERATOR_LIFE_MS;
      const cert = issueOperator(root, this.operator().publicKey, now, expires);
      return { operator_cert: encode(cert), operator_expires: expires };
    });
  }
}

/**
 * Remembers the key of each machine, the machine behind each name, and which
 * machines the user still lets the hub command. A hub that answers with another
 * machine is then noticed instead of believed. One small file per name, so that
 * several agents can run side by side.
 */
export class KnownDevices {
  constructor(store) {
    this.directory = join(store.directory, "machines", store.data.root.slice(0, 16));
  }

  #path(kind, name) {
    const hash = createHash("sha256").update(`${kind}\0${name}`).digest("hex").slice(0, 40);
    return join(this.directory, `${hash}.json`);
  }

  #read(kind, name) {
    return readJson(this.#path(kind, name))?.value;
  }

  #write(kind, name, value) {
    mkdirSync(this.directory, { recursive: true, mode: 0o700 });
    writePrivate(this.#path(kind, name), { name, value });
  }

  key(id) {
    return this.#read("key", id);
  }

  /** The machine behind an ID, or behind another name that was used before. */
  id(reference) {
    return this.key(reference) ? reference : (this.#read("name", reference) ?? reference);
  }

  has(reference) {
    return Boolean(this.key(this.id(reference)));
  }

  /** The user said that this machine has no key and may get commands through the hub. */
  allowHub(id) {
    this.#write("hub", id, true);
  }

  usesHub(reference) {
    return this.#read("hub", this.id(reference)) === true && !this.has(reference);
  }

  /** Throws if the hub now means another machine by this name than before. */
  checkName(reference, id) {
    const meant = this.key(reference) ? reference : this.#read("name", reference);
    if (meant && meant !== id) {
      throw new Error(
        `"${reference}" used to be machine ${meant}, and the hub now says ${id}. If you moved the name yourself, run: fleet-tool trust ${reference}`,
      );
    }
    if (!meant && reference !== id) this.#write("name", reference, id);
  }

  /** Throws unless this is the machine that the name meant before, with the same key. */
  check(reference, id, fingerprint) {
    this.checkName(reference, id);
    const key = toBase64url(fingerprint);
    const known = this.key(id);
    if (known && known !== key) {
      throw new Error(
        `machine ${id} has a new key. If you set it up again, compare "Device key" on its settings page with ${key.slice(0, 12)} and run: fleet-tool trust ${reference}`,
      );
    }
    if (known) return;
    this.#write("key", id, key);
    // A machine with a key never goes back.
    rmSync(this.#path("hub", id), { force: true });
  }

  forgetName(reference) {
    rmSync(this.#path("name", reference), { force: true });
  }

  forgetKey(id) {
    rmSync(this.#path("key", id), { force: true });
  }
}

export { decode as fromBase64, encode as toBase64 };

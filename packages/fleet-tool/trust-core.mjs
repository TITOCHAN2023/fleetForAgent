/**
 * The half of protocol 2 that needs no private key: records, public keys,
 * certificates, revocations, and hub logins. It runs in Node and in a Worker.
 * The hub uses it to turn strangers away. That is housekeeping: devices and
 * operators verify everything themselves and never take the hub's word.
 */
import { ed25519 } from "@noble/curves/ed25519.js";
import { sha256 as digest } from "@noble/hashes/sha2.js";
import { ml_kem768_x25519 as xwing } from "@noble/post-quantum/hybrid.js";
import { ml_dsa65 } from "@noble/post-quantum/ml-dsa.js";

export const SEED_SIZE = 32;
export const FINGERPRINT_SIZE = 32;
/** Ed25519, ML-DSA-65, then X-Wing (ML-KEM-768 and X25519). */
export const PUBLIC_KEY_SIZE = 32 + 1952 + 1184 + 32;
export const SIGNATURE_SIZE = 64 + 3309;
export const CLOCK_SKEW_MS = 2 * 60_000;
/** The longest a hub can keep a revoked operator alive by withholding the news. */
export const MAX_OPERATOR_LIFE_MS = 30 * 86_400_000;
/** How far the clock of somebody who logs in to a hub may be off. */
export const LOGIN_WINDOW_MS = 5 * 60_000;

export const CERTIFICATE = "fleet/2 certificate";
export const REVOCATIONS = "fleet/2 revocations";
const LOGIN = "fleet/2 hub login";
const SIGN_KEY_SIZE = 32 + 1952;
export const MAX_REVOCATIONS = 4096;

/** Node callers get Buffers. A Worker has none and gets plain byte arrays. */
const view = (bytes) =>
  globalThis.Buffer ? Buffer.from(bytes.buffer, bytes.byteOffset, bytes.byteLength) : bytes;

export function concat(...parts) {
  const out = new Uint8Array(parts.reduce((size, part) => size + part.length, 0));
  let at = 0;
  for (const part of parts) {
    out.set(part, at);
    at += part.length;
  }
  return view(out);
}

const utf8 = new TextEncoder();
export const sha256 = (data) => view(digest(data));
export const labelled = (label, message) => concat(utf8.encode(label), Uint8Array.of(0), message);

export function same(a, b) {
  if (a.length !== b.length) return false;
  let diff = 0;
  for (let i = 0; i < a.length; i += 1) diff |= a[i] ^ b[i];
  return diff === 0;
}

export function fail(message) {
  throw new Error(`trust: ${message}`);
}

export function sized(bytes, size, what) {
  if (!(bytes instanceof Uint8Array) || bytes.length !== size) fail(`${what} must be ${size} bytes`);
  return concat(bytes);
}

export function toBase64url(bytes) {
  let text = "";
  for (let i = 0; i < bytes.length; i += 4096) {
    text += String.fromCharCode(...bytes.subarray(i, i + 4096));
  }
  return btoa(text).replaceAll("+", "-").replaceAll("/", "_").replace(/=+$/, "");
}

/** Accepts only the one spelling toBase64url produces. */
export function fromBase64url(text, what = "value") {
  if (typeof text !== "string" || !/^[\w-]*$/.test(text)) fail(`${what} is not base64url`);
  let raw;
  try {
    raw = atob(text.replaceAll("-", "+").replaceAll("_", "/"));
  } catch {
    return fail(`${what} is not base64url`);
  }
  const bytes = view(Uint8Array.from(raw, (c) => c.charCodeAt(0)));
  if (toBase64url(bytes) !== text) fail(`${what} is not base64url`);
  return bytes;
}

// Records: each field is a 4-byte big-endian length and its bytes; integers are
// 8 bytes. A signature covers the bytes as received.

export function encode(...fields) {
  const parts = [];
  for (const field of fields) {
    let bytes = field;
    if (typeof field === "string") bytes = utf8.encode(field);
    else if (typeof field === "number") {
      if (!Number.isSafeInteger(field) || field < 0) fail("bad integer");
      bytes = new Uint8Array(8);
      new DataView(bytes.buffer).setBigUint64(0, BigInt(field));
    }
    const length = new Uint8Array(4);
    new DataView(length.buffer).setUint32(0, bytes.length);
    parts.push(length, bytes);
  }
  return concat(...parts);
}

/** Names are printable ASCII, so both implementations, and people, see the same one. */
export const isText = (value) => typeof value === "string" && !/[^!-~]/.test(value);

/** The clock must be a number: any comparison with NaN would pass as "not expired". */
export function clock(now) {
  if (!Number.isSafeInteger(now) || now < 0) fail("bad time");
  return now;
}

export class Reader {
  constructor(bytes) {
    this.rest = view(bytes);
  }
  bytes(size) {
    if (this.rest.length < 4) fail("malformed record");
    const end = 4 + new DataView(this.rest.buffer, this.rest.byteOffset).getUint32(0);
    if (end > this.rest.length) fail("malformed record");
    const field = this.rest.subarray(4, end);
    this.rest = this.rest.subarray(end);
    if (size !== undefined && field.length !== size) fail("malformed record");
    return field;
  }
  text() {
    const value = String.fromCharCode(...this.bytes());
    if (!isText(value)) fail("malformed record");
    return value;
  }
  int() {
    const field = this.bytes(8);
    const value = new DataView(field.buffer, field.byteOffset).getBigUint64(0);
    if (value > BigInt(Number.MAX_SAFE_INTEGER)) fail("malformed record");
    return Number(value);
  }
  end() {
    if (this.rest.length) fail("malformed record");
  }
}

export function splitRecord(raw) {
  const reader = new Reader(raw);
  const record = [reader.bytes(), reader.bytes()];
  reader.end();
  return record;
}

export const signRecord = (identity, label, body) => encode(body, identity.sign(label, body));

/**
 * Verifies hybrid signatures and receives encrypted messages. The fingerprint
 * covers both parts: otherwise somebody could pair a known signing key with an
 * encryption key of their own and read along.
 */
export class PublicKey {
  constructor(raw) {
    this.bytes = sized(raw, PUBLIC_KEY_SIZE, "public key");
    this.fingerprint = sha256(labelled("fleet/2 key", this.bytes));
  }
  verify(label, message, signature) {
    const m = labelled(label, message);
    let good = false;
    try {
      good =
        signature.length === SIGNATURE_SIZE &&
        ed25519.verify(signature.subarray(0, 64), m, this.bytes.subarray(0, 32), { zip215: false }) &&
        ml_dsa65.verify(signature.subarray(64), m, this.bytes.subarray(32, SIGN_KEY_SIZE));
    } catch {
      // A malformed key or signature is a bad signature.
    }
    if (!good) fail("bad signature");
  }
  encapsulate() {
    return xwing.encapsulate(this.bytes.subarray(SIGN_KEY_SIZE));
  }
}

/** The rules that do not depend on who signed. */
export function checkCertificate(cert) {
  const device = cert.role === "device";
  if (!device && cert.role !== "operator" && cert.role !== "enrol") fail(`unknown role "${cert.role}"`);
  if (cert.role === "operator" && !cert.expires) fail("an operator certificate needs an end");
  if (cert.expires && cert.expires <= cert.issuedAt) fail("certificate ends before it starts");
  if (cert.role === "operator" && cert.expires - cert.issuedAt > MAX_OPERATOR_LIFE_MS) {
    fail("operator certificate lasts too long");
  }
  if (!isText(cert.deviceId) || device !== (cert.deviceId !== "") || cert.deviceId.length > 128) {
    fail("wrong device id in certificate");
  }
  return cert;
}

/** The pinned owner of an account, with the newest revocations known. */
export class Root {
  #revoked = new Set();
  revocationSeq = 0;

  /** The key may come from anywhere, because the pin decides. */
  constructor(pin, key) {
    this.key = new PublicKey(key);
    if (!same(this.key.fingerprint, pin)) fail("root key does not match the pinned fingerprint");
  }

  #verify(raw, issuer, role, now) {
    clock(now);
    const [body, signature] = splitRecord(raw);
    issuer.verify(CERTIFICATE, body, signature);
    const reader = new Reader(body);
    const cert = {
      role: reader.text(),
      issuer: reader.bytes(FINGERPRINT_SIZE),
      key: new PublicKey(reader.bytes()),
      deviceId: reader.text(),
      issuedAt: reader.int(),
      expires: reader.int(),
    };
    reader.end();
    checkCertificate(cert);
    if (cert.role !== role) fail(`certificate is for role ${cert.role}, not ${role}`);
    if (!same(cert.issuer, issuer.fingerprint)) fail("certificate names another issuer");
    if (cert.expires && now >= cert.expires) fail(`${role} certificate expired`);
    if (this.isRevoked(cert.key.fingerprint)) fail(`${role} key was revoked`);
    return cert;
  }

  isRevoked(fingerprint) {
    return this.#revoked.has(toBase64url(fingerprint));
  }

  /** Every revoked fingerprint, as base64url. */
  revoked() {
    return [...this.#revoked];
  }

  verifyOperator(cert, now = Date.now()) {
    return this.#verify(cert, this.key, "operator", now);
  }

  verifyEnrol(cert, now = Date.now()) {
    return this.#verify(cert, this.key, "enrol", now);
  }

  /** Checks root -> enrolment key -> device. */
  verifyDevice(enrolCert, deviceCert, now = Date.now()) {
    return this.#verify(deviceCert, this.verifyEnrol(enrolCert, now).key, "device", now);
  }

  /** Accepts only a newer list, so nobody can undo a revocation seen here. */
  updateRevocations(raw) {
    const [body, signature] = splitRecord(raw);
    this.key.verify(REVOCATIONS, body, signature);
    const reader = new Reader(body);
    const issuer = reader.bytes(FINGERPRINT_SIZE);
    const seq = reader.int();
    const joined = reader.bytes();
    reader.end();
    if (
      !same(issuer, this.key.fingerprint) ||
      joined.length % FINGERPRINT_SIZE ||
      joined.length > MAX_REVOCATIONS * FINGERPRINT_SIZE
    ) {
      fail("malformed record");
    }
    if (seq <= this.revocationSeq) {
      fail(`revocation list ${seq} is not newer than ${this.revocationSeq}`);
    }
    const next = new Set();
    for (let i = 0; i < joined.length; i += FINGERPRINT_SIZE) {
      next.add(toBase64url(joined.subarray(i, i + FINGERPRINT_SIZE)));
    }
    this.#revoked = next;
    this.revocationSeq = seq;
  }
}

const loginBody = (root, key, origin, at) => encode(root, key, origin, clock(at));

/** Prove possession of a key to one hub. It says nothing to any device. */
export const signLogin = (identity, root, origin, at) =>
  identity.sign(LOGIN, loginBody(root, identity.fingerprint, origin, at));

/** The origin stops another hub from passing a login on. */
export function verifyLogin(key, root, origin, at, signature, now = Date.now()) {
  if (Math.abs(clock(now) - clock(at)) > LOGIN_WINDOW_MS) {
    fail("login time is off; check the clock of this machine");
  }
  key.verify(LOGIN, loginBody(root, key.fingerprint, origin, at), signature);
}

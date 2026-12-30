/**
 * Key, certificate, and message formats of Fleet protocol 2
 * (docs/rfcs/user-held-keys.zh.md). packages/fleet-agent/internal/trust is the
 * Go counterpart; both must read trust-vectors.json.
 *
 * Every operation is hybrid: a signature needs Ed25519 and ML-DSA-65, and
 * encryption combines X25519 with ML-KEM-768 (X-Wing).
 */
import {
  createCipheriv,
  createDecipheriv,
  createHash,
  createHmac,
  createPrivateKey,
  createPublicKey,
  hkdfSync,
  randomBytes,
  sign as edSign,
  timingSafeEqual,
  verify as edVerify,
} from "node:crypto";
import { ml_kem768_x25519 as xwing } from "@noble/post-quantum/hybrid.js";
import { ml_dsa65 } from "@noble/post-quantum/ml-dsa.js";

export const SEED_SIZE = 32;
export const FINGERPRINT_SIZE = 32;
/** Ed25519, ML-DSA-65, then X-Wing (ML-KEM-768 and X25519). */
export const PUBLIC_KEY_SIZE = 32 + 1952 + 1184 + 32;
export const SIGNATURE_SIZE = 64 + 3309;
export const MAX_COMMAND_LIFE_MS = 10 * 60_000;
export const CLOCK_SKEW_MS = 2 * 60_000;
/** The longest a hub can keep a revoked operator alive by withholding the news. */
export const MAX_OPERATOR_LIFE_MS = 30 * 86_400_000;

const VERSION = 2;
const SIGN_KEY_SIZE = 32 + 1952;
const ENCAPSULATED_SIZE = 1088 + 32;
const MAX_REVOCATIONS = 4096;
const TOKEN_PREFIX = "flt_2m.";
const CERTIFICATE = "fleet/2 certificate";
const REVOCATIONS = "fleet/2 revocations";
const COMMAND = "fleet/2 command";
const RESULT = "fleet/2 result";
const EMPTY = Buffer.alloc(0);

const sha256 = (data) => createHash("sha256").update(data).digest();
const labelled = (label, message) => Buffer.concat([Buffer.from(label), Buffer.of(0), message]);
const same = (a, b) => a.length === b.length && timingSafeEqual(a, b);

function fail(message) {
  throw new Error(`trust: ${message}`);
}

function sized(bytes, size, what) {
  if (!(bytes instanceof Uint8Array) || bytes.length !== size) fail(`${what} must be ${size} bytes`);
  return Buffer.from(bytes);
}

// Records: each field is a 4-byte big-endian length and its bytes; integers are
// 8 bytes. A signature covers the bytes as received.

function encode(...fields) {
  const parts = [];
  for (const field of fields) {
    let bytes = field;
    if (typeof field === "string") bytes = Buffer.from(field);
    else if (typeof field === "number") {
      if (!Number.isSafeInteger(field) || field < 0) fail("bad integer");
      bytes = Buffer.alloc(8);
      bytes.writeBigUInt64BE(BigInt(field));
    }
    const length = Buffer.alloc(4);
    length.writeUInt32BE(bytes.length);
    parts.push(length, bytes);
  }
  return Buffer.concat(parts);
}

/** Names are printable ASCII, so both implementations, and people, see the same one. */
const isText = (value) => typeof value === "string" && !/[^!-~]/.test(value);

/** The clock must be a number: any comparison with NaN would pass as "not expired". */
function clock(now) {
  if (!Number.isSafeInteger(now) || now < 0) fail("bad time");
  return now;
}

class Reader {
  constructor(bytes) {
    this.rest = Buffer.from(bytes);
  }
  bytes(size) {
    if (this.rest.length < 4) fail("malformed record");
    const end = 4 + this.rest.readUInt32BE(0);
    if (end > this.rest.length) fail("malformed record");
    const field = this.rest.subarray(4, end);
    this.rest = this.rest.subarray(end);
    if (size !== undefined && field.length !== size) fail("malformed record");
    return field;
  }
  text() {
    const value = this.bytes().toString("latin1");
    if (!isText(value)) fail("malformed record");
    return value;
  }
  int() {
    const value = this.bytes(8).readBigUInt64BE();
    if (value > BigInt(Number.MAX_SAFE_INTEGER)) fail("malformed record");
    return Number(value);
  }
  end() {
    if (this.rest.length) fail("malformed record");
  }
}

function splitRecord(raw) {
  const reader = new Reader(raw);
  const record = [reader.bytes(), reader.bytes()];
  reader.end();
  return record;
}

const signRecord = (identity, label, body) => encode(body, identity.sign(label, body));

/**
 * Verifies hybrid signatures and receives encrypted messages. The fingerprint
 * covers both parts: otherwise somebody could pair a known signing key with an
 * encryption key of their own and read along.
 */
export class PublicKey {
  #ed;
  constructor(raw) {
    this.bytes = sized(raw, PUBLIC_KEY_SIZE, "public key");
    this.fingerprint = sha256(labelled("fleet/2 key", this.bytes));
    this.#ed = createPublicKey({
      key: { kty: "OKP", crv: "Ed25519", x: this.bytes.subarray(0, 32).toString("base64url") },
      format: "jwk",
    });
  }
  verify(label, message, signature) {
    const m = labelled(label, message);
    if (
      signature.length !== SIGNATURE_SIZE ||
      !edVerify(null, m, this.#ed, signature.subarray(0, 64)) ||
      !ml_dsa65.verify(signature.subarray(64), m, this.bytes.subarray(32, SIGN_KEY_SIZE))
    ) {
      fail("bad signature");
    }
  }
  encapsulate() {
    return xwing.encapsulate(this.bytes.subarray(SIGN_KEY_SIZE));
  }
}

const ED25519_PKCS8 = Buffer.from("302e020100300506032b657004220420", "hex");

/** Every private key derived from one seed. Keep one seed per role. */
export class Identity {
  #ed;
  #mldsa;
  #box;
  constructor(seed) {
    sized(seed, SEED_SIZE, "seed");
    const derive = (info) => Buffer.from(hkdfSync("sha256", seed, EMPTY, info, 32));
    this.#ed = createPrivateKey({
      key: Buffer.concat([ED25519_PKCS8, derive("fleet/2 ed25519")]),
      format: "der",
      type: "pkcs8",
    });
    const pq = ml_dsa65.keygen(derive("fleet/2 ml-dsa-65"));
    this.#mldsa = pq.secretKey;
    this.#box = xwing.keygen(derive("fleet/2 x-wing"));
    const ed = createPublicKey(this.#ed).export({ format: "jwk" }).x;
    this.publicKey = new PublicKey(
      Buffer.concat([Buffer.from(ed, "base64url"), pq.publicKey, this.#box.publicKey]),
    );
  }
  get fingerprint() {
    return this.publicKey.fingerprint;
  }
  sign(label, message) {
    const m = labelled(label, message);
    return Buffer.concat([edSign(null, m, this.#ed), ml_dsa65.sign(m, this.#mldsa)]);
  }
  decapsulate(encapsulated) {
    return xwing.decapsulate(encapsulated, this.#box.secretKey);
  }
}

export const newSeed = () => randomBytes(SEED_SIZE);
export const newMessageId = () => randomBytes(16);

const tokenChecksum = (seed, root) =>
  sha256(labelled("fleet/2 machine token", Buffer.concat([seed, root]))).subarray(0, 4);

/** What a new device is given. It can enrol devices, never drive one. */
export function machineToken(enrolSeed, rootFingerprint) {
  const seed = sized(enrolSeed, SEED_SIZE, "seed");
  const root = sized(rootFingerprint, FINGERPRINT_SIZE, "fingerprint");
  return TOKEN_PREFIX + [seed, root, tokenChecksum(seed, root)].map((b) => b.toString("base64url")).join(".");
}

export function parseMachineToken(token) {
  const text = String(token).trim();
  const parts = text.startsWith(TOKEN_PREFIX) ? text.slice(TOKEN_PREFIX.length).split(".") : [];
  const raw = parts.map((part) => Buffer.from(part, "base64url"));
  if (
    raw.length !== 3 ||
    raw.some((bytes, i) => bytes.toString("base64url") !== parts[i]) ||
    raw[0].length !== SEED_SIZE ||
    raw[1].length !== FINGERPRINT_SIZE ||
    !same(raw[2], tokenChecksum(raw[0], raw[1]))
  ) {
    fail("not a machine token, or it was copied incompletely");
  }
  return { enrolSeed: raw[0], root: raw[1] };
}

/** The rules that do not depend on who signed. */
function checkCertificate(cert) {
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

function issue(issuer, { role, key, deviceId = "", issuedAt, expires = 0 }) {
  checkCertificate({ role, deviceId, issuedAt: clock(issuedAt), expires });
  const body = encode(role, issuer.fingerprint, key.bytes, deviceId, issuedAt, expires);
  return signRecord(issuer, CERTIFICATE, body);
}

/** Times are milliseconds since 1970. An operator certificate always ends. */
export const issueOperator = (root, key, issuedAt, expires) =>
  issue(root, { role: "operator", key, issuedAt, expires });

/** An enrolment key without `expires` has no end. */
export const issueEnrol = (root, key, issuedAt, expires = 0) =>
  issue(root, { role: "enrol", key, issuedAt, expires });

export const issueDevice = (enrol, device, deviceId, issuedAt) =>
  issue(enrol, { role: "device", key: device.publicKey, deviceId, issuedAt });

export function issueRevocations(root, seq, fingerprints) {
  if (!(seq >= 1) || fingerprints.length > MAX_REVOCATIONS) fail("bad revocation list");
  const keys = fingerprints.map((fp) => sized(fp, FINGERPRINT_SIZE, "fingerprint"));
  return signRecord(root, REVOCATIONS, encode(root.fingerprint, seq, Buffer.concat(keys)));
}

/** The pinned owner of an account, with the newest revocations known. */
export class Root {
  #revoked = new Set();
  revocationSeq = 0;

  /** The key may come from anywhere, because the pin decides. */
  constructor(pin, key) {
    this.key = new PublicKey(key);
    if (!same(this.key.fingerprint, Buffer.from(pin))) {
      fail("root key does not match the pinned fingerprint");
    }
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
    if (this.#revoked.has(cert.key.fingerprint.toString("hex"))) fail(`${role} key was revoked`);
    return cert;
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
      next.add(joined.subarray(i, i + FINGERPRINT_SIZE).toString("hex"));
    }
    this.#revoked = next;
    this.revocationSeq = seq;
  }
}

// HPKE (RFC 9180) base mode for one message, with the KEM X-Wing (0x647a),
// HKDF-SHA256 (1), and AES-256-GCM (2). Node has no HPKE of its own.
const SUITE = Buffer.from("HPKE\x64\x7a\x00\x01\x00\x02", "latin1");

function extract(salt, label, ikm) {
  const key = salt.length ? salt : Buffer.alloc(32);
  return createHmac("sha256", key).update("HPKE-v1").update(SUITE).update(label).update(ikm).digest();
}

/** One HKDF-Expand block, enough for the 32 bytes that anything here needs. */
function expand(prk, label, info, length) {
  const mac = createHmac("sha256", prk).update(Buffer.of(0, length)).update("HPKE-v1").update(SUITE);
  return mac.update(label).update(info).update(Buffer.of(1)).digest().subarray(0, length);
}

function schedule(sharedSecret, info) {
  const context = Buffer.concat([
    Buffer.of(0),
    extract(EMPTY, "psk_id_hash", EMPTY),
    extract(EMPTY, "info_hash", info),
  ]);
  const secret = extract(Buffer.from(sharedSecret), "secret", EMPTY);
  const exporter = expand(secret, "exp", context, 32);
  return {
    key: expand(secret, "key", context, 32),
    nonce: expand(secret, "base_nonce", context, 12),
    replyKey: expand(exporter, "sec", Buffer.from(RESULT), 32),
  };
}

function gcmSeal(key, nonce, plain) {
  const cipher = createCipheriv("aes-256-gcm", key, nonce);
  return Buffer.concat([cipher.update(plain), cipher.final(), cipher.getAuthTag()]);
}

function gcmOpen(key, nonce, sealed) {
  if (sealed.length < 16) fail("malformed record");
  const decipher = createDecipheriv("aes-256-gcm", key, nonce, { authTagLength: 16 });
  decipher.setAuthTag(sealed.subarray(-16));
  try {
    return Buffer.concat([decipher.update(sealed.subarray(0, -16)), decipher.final()]);
  } catch {
    return fail("message was changed or is for another key");
  }
}

const commandInfo = (fingerprint) => labelled(COMMAND, fingerprint);

/**
 * Sign a command with the operator key and encrypt it to the device. It needs
 * nothing from the device, so the device may be asleep. `device` comes from
 * Root.verifyDevice.
 */
export function sealCommand(operator, operatorCert, rootFingerprint, device, command) {
  if (device.role !== "device") fail("commands go to devices only");
  if (!isText(command.type)) fail("bad command type");
  const id = sized(command.id, 16, "message id");
  const body = encode(
    sized(rootFingerprint, FINGERPRINT_SIZE, "fingerprint"),
    device.deviceId,
    device.key.fingerprint,
    operator.fingerprint,
    id,
    command.issuedAt,
    command.expires,
    command.revocationSeq,
    command.type,
    command.payload,
  );
  const plain = encode(operatorCert, signRecord(operator, COMMAND, body));
  const { cipherText, sharedSecret } = device.key.encapsulate();
  const keys = schedule(sharedSecret, commandInfo(device.key.fingerprint));
  return {
    sealed: Buffer.concat([Buffer.of(VERSION), cipherText, gcmSeal(keys.key, keys.nonce, plain)]),
    reply: new Reply(keys.replyKey, id, device.key.fingerprint),
  };
}

/**
 * Return a command only if an operator certified by root signed it for this
 * device and it is still current. The caller must still refuse an id it has
 * seen before, compare revocationSeq, and apply the local permission.
 */
export function openCommand(device, deviceId, root, sealed, now = Date.now()) {
  clock(now);
  if (sealed.length < 1 + ENCAPSULATED_SIZE || sealed[0] !== VERSION) fail("malformed record");
  const sharedSecret = device.decapsulate(sealed.subarray(1, 1 + ENCAPSULATED_SIZE));
  const keys = schedule(sharedSecret, commandInfo(device.fingerprint));
  const [cert, signed] = splitRecord(gcmOpen(keys.key, keys.nonce, sealed.subarray(1 + ENCAPSULATED_SIZE)));
  const operator = root.verifyOperator(cert, now);
  const [body, signature] = splitRecord(signed);
  operator.key.verify(COMMAND, body, signature);

  const reader = new Reader(body);
  const mine =
    same(reader.bytes(), root.key.fingerprint) &&
    reader.text() === deviceId &&
    same(reader.bytes(), device.fingerprint) &&
    same(reader.bytes(), operator.key.fingerprint);
  if (!mine) fail("command is addressed to someone else");
  const command = {
    id: reader.bytes(16),
    issuedAt: reader.int(),
    expires: reader.int(),
    revocationSeq: reader.int(),
    type: reader.text(),
    payload: reader.bytes(),
    operator,
  };
  reader.end();
  const life = command.expires - command.issuedAt;
  if (life <= 0 || life > MAX_COMMAND_LIFE_MS) fail("command has a bad lifetime");
  if (now >= command.expires) fail("command expired; check the clocks of both machines");
  if (command.issuedAt - now > CLOCK_SKEW_MS) {
    fail("command comes from the future; check the clocks of both machines");
  }
  return { command, reply: new Reply(keys.replyKey, command.id, device.fingerprint) };
}

/** Encrypts the answers to one command for its sender. */
class Reply {
  #key;
  constructor(key, id, device) {
    this.#key = key;
    this.id = id;
    this.device = device;
  }

  /**
   * Returns a function that seals the parts of one answer. Answering the same
   * command again takes a new writer.
   */
  writer(device) {
    if (!same(device.fingerprint, this.device)) fail("another device's reply");
    const answer = newMessageId();
    let next = 0;
    let done = false;
    return ({ final, payload }) => {
      if (done) fail("the answer has ended");
      const body = encode(this.device, this.id, answer, next, final ? 1 : 0, payload);
      const signed = signRecord(device, RESULT, body);
      next += 1;
      done = Boolean(final);
      // Random nonces: every answer to a command uses the same key.
      const nonce = randomBytes(12);
      return Buffer.concat([Buffer.of(VERSION), nonce, gcmSeal(this.#key, nonce, signed)]);
    };
  }

  /**
   * Returns a function that opens the parts of one answer in order, so the hub
   * cannot reorder them or mix two answers. The answer is complete only once a
   * part with `final` was returned. A refused part changes nothing.
   */
  reader(devicePublicKey) {
    if (!same(devicePublicKey.fingerprint, this.device)) fail("another device's reply");
    let answer;
    let next = 0;
    let done = false;
    return (sealed) => {
      if (sealed.length < 13 || sealed[0] !== VERSION) fail("malformed record");
      const [body, signature] = splitRecord(
        gcmOpen(this.#key, sealed.subarray(1, 13), sealed.subarray(13)),
      );
      devicePublicKey.verify(RESULT, body, signature);
      const reader = new Reader(body);
      const [from, id, partOf] = [reader.bytes(), reader.bytes(), reader.bytes(16)];
      const [index, final, payload] = [reader.int(), reader.int(), reader.bytes()];
      reader.end();
      if (!same(from, this.device) || !same(id, this.id) || final > 1) {
        fail("result belongs to another command");
      }
      if (answer && !same(partOf, answer)) fail("result belongs to another answer");
      if (done || index !== next) fail("result is out of order");
      answer = partOf;
      next += 1;
      done = final === 1;
      return { final: done, payload };
    };
  }
}

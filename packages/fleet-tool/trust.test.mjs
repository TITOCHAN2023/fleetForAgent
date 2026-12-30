import assert from "node:assert/strict";
import { readFileSync, writeFileSync } from "node:fs";
import { test } from "node:test";
import {
  Identity,
  MAX_COMMAND_LIFE_MS,
  PublicKey,
  Root,
  issueDevice,
  issueEnrol,
  issueOperator,
  issueRevocations,
  machineToken,
  newMessageId,
  openCommand,
  parseMachineToken,
  sealCommand,
} from "./trust.mjs";

const NOW = Date.UTC(2027, 0, 1);
const DAY = 86_400_000;
const ID = "device-1";
const seed = (n) => Buffer.alloc(32, n);
const root = new Identity(seed(1));
const operator = new Identity(seed(2));
const enrol = new Identity(seed(3));
const device = new Identity(seed(4));
const mallory = new Identity(seed(66));

const operatorCert = issueOperator(root, operator.publicKey, NOW, NOW + 30 * DAY);
const enrolCert = issueEnrol(root, enrol.publicKey, NOW);
const deviceCert = issueDevice(enrol, device, ID, NOW);
const pinned = () => new Root(root.fingerprint, root.publicKey.bytes);
const target = pinned().verifyDevice(enrolCert, deviceCert, NOW);

const command = (over = {}) => ({
  id: newMessageId(),
  issuedAt: NOW,
  expires: NOW + 120_000,
  revocationSeq: 0,
  type: "run",
  payload: Buffer.from('{"command":"uptime"}'),
  ...over,
});
const seal = (over, { by = operator, cert = operatorCert, to = target } = {}) =>
  sealCommand(by, cert, root.fingerprint, to, command(over));
const flip = (bytes, at) => {
  const out = Buffer.from(bytes);
  out[at < 0 ? out.length + at : at] ^= 1;
  return out;
};

test("a command reaches the device and its answer comes back", () => {
  const sent = seal();
  const got = openCommand(device, ID, pinned(), sent.sealed, NOW + 1000);
  assert.equal(got.command.type, "run");
  assert.equal(got.command.payload.toString(), '{"command":"uptime"}');
  const answer = got.reply.writer(device)({ final: true, payload: Buffer.from("ok") });
  const result = sent.reply.reader(target.key)(answer);
  assert.deepEqual([result.final, result.payload.toString()], [true, "ok"]);
});

test("the hub cannot make its own keys count", () => {
  assert.throws(() => new Root(root.fingerprint, mallory.publicKey.bytes), /pinned fingerprint/);
  const forgedOperator = issueOperator(mallory, mallory.publicKey, NOW, NOW + DAY);
  const forged = seal({}, { by: mallory, cert: forgedOperator });
  assert.throws(() => openCommand(device, ID, pinned(), forged.sealed, NOW), /bad signature/);
  // A real certificate next to somebody else's signature.
  assert.throws(() => openCommand(device, ID, pinned(), seal({}, { by: mallory }).sealed, NOW), /bad signature/);
  // A swapped device key would let the hub read commands.
  assert.throws(() => pinned().verifyDevice(enrolCert, issueDevice(mallory, mallory, ID, NOW), NOW), /bad signature/);
});

test("a leaked machine token cannot swap a device's encryption key", () => {
  const signing = device.publicKey.bytes.subarray(0, 32 + 1952);
  const mixed = new PublicKey(Buffer.concat([signing, mallory.publicKey.bytes.subarray(32 + 1952)]));
  assert.notDeepEqual(mixed.fingerprint, device.fingerprint);
});

test("machine tokens and devices cannot send commands", () => {
  const byEnrol = seal({}, { by: enrol, cert: enrolCert });
  assert.throws(() => openCommand(device, ID, pinned(), byEnrol.sealed, NOW), /role enrol, not operator/);
  const byDevice = seal({}, { by: device, cert: deviceCert });
  assert.throws(() => openCommand(device, ID, pinned(), byDevice.sealed, NOW), /bad signature/);
  const promoted = issueOperator(enrol, enrol.publicKey, NOW, NOW + DAY);
  assert.throws(() => openCommand(device, ID, pinned(), seal({}, { by: enrol, cert: promoted }).sealed, NOW), /bad signature/);
});

test("one half of a hybrid signature is not enough", () => {
  // The signature ends the certificate: Ed25519, then ML-DSA.
  assert.throws(() => pinned().verifyOperator(flip(operatorCert, -3373), NOW), /bad signature/);
  assert.throws(() => pinned().verifyOperator(flip(operatorCert, -1), NOW), /bad signature/);
});

test("changed, redirected, stale, and future commands are refused", () => {
  const { sealed } = seal();
  for (const at of [1, 1100, 1200, -1]) {
    assert.throws(() => openCommand(device, ID, pinned(), flip(sealed, at), NOW), /trust:/);
  }
  assert.throws(() => openCommand(device, ID, pinned(), flip(sealed, 0), NOW), /malformed/);
  assert.throws(() => openCommand(mallory, ID, pinned(), sealed, NOW), /another key/);
  assert.throws(() => openCommand(device, "device-2", pinned(), sealed, NOW), /someone else/);
  assert.throws(() => openCommand(device, ID, pinned(), sealed, NOW + 120_000), /expired/);
  assert.throws(() => openCommand(device, ID, pinned(), sealed, NOW - 121_000), /future/);
  const long = seal({ expires: NOW + MAX_COMMAND_LIFE_MS + 1 }).sealed;
  assert.throws(() => openCommand(device, ID, pinned(), long, NOW), /lifetime/);
});

test("certificates end, can be revoked, and revocations cannot be undone", () => {
  assert.throws(() => issueOperator(root, operator.publicKey, NOW, 0), /needs an end/);
  assert.throws(() => issueOperator(root, operator.publicKey, NOW, NOW + 30 * DAY + 1), /too long/);
  assert.throws(() => pinned().verifyOperator(operatorCert, NOW + 30 * DAY), /expired/);
  for (const bad of [NaN, "soon", null]) {
    assert.throws(() => pinned().verifyOperator(operatorCert, bad), /bad time/);
    assert.throws(() => openCommand(device, ID, pinned(), seal().sealed, bad), /bad time/);
  }
  for (const id of ["", "a b", "café", "a\n"]) {
    assert.throws(() => issueDevice(enrol, device, id, NOW), /device id/);
  }
  const owner = pinned();
  owner.updateRevocations(issueRevocations(root, 5, [operator.fingerprint, enrol.fingerprint]));
  assert.throws(() => openCommand(device, ID, owner, seal().sealed, NOW), /operator key was revoked/);
  assert.throws(() => owner.verifyDevice(enrolCert, deviceCert, NOW), /enrol key was revoked/);
  for (const seq of [4, 5]) {
    assert.throws(() => owner.updateRevocations(issueRevocations(root, seq, [])), /not newer/);
  }
  assert.throws(() => owner.updateRevocations(issueRevocations(mallory, 6, [])), /bad signature/);
  assert.throws(() => owner.verifyOperator(operatorCert, NOW), /revoked/);
});

test("the hub cannot forge, swap, or change results", () => {
  const first = seal();
  const second = seal();
  const { reply } = openCommand(device, ID, pinned(), first.sealed, NOW);
  const part = (text, final = false) => ({ final, payload: Buffer.from(text) });
  const [one, two] = [reply.writer(device), reply.writer(device)];
  const [a, b] = [one(part("a")), one(part("b", true))];
  two(part("c"));
  const d = two(part("d", true));
  assert.throws(() => one(part("e")), /has ended/);
  assert.throws(() => second.reply.reader(target.key)(a), /another key/);
  assert.throws(() => first.reply.reader(target.key)(flip(a, -1)), /was changed/);
  assert.throws(() => first.reply.reader(mallory.publicKey), /another device/);
  assert.throws(() => reply.writer(mallory), /another device/);

  const read = first.reply.reader(target.key);
  assert.throws(() => read(b), /out of order/);
  assert.equal(read(a).payload.toString(), "a");
  assert.throws(() => read(a), /out of order/);
  assert.throws(() => read(d), /another answer/);
  assert.deepEqual([read(b).final, first.reply.reader(target.key)(a).final], [true, false]);
});

test("a machine token survives copying or is refused", () => {
  const token = machineToken(seed(3), root.fingerprint);
  assert.ok(token.length < 110, `${token.length} characters`);
  const parsed = parseMachineToken(` ${token}\n`);
  assert.deepEqual([parsed.enrolSeed, parsed.root], [seed(3), root.fingerprint]);
  for (const bad of ["", "flt_1.a.b", token.slice(0, -1), token.replace("flt_2m.", "flt_2m.A"), `${token}.x`]) {
    assert.throws(() => parseMachineToken(bad), /not a machine token/);
  }
});

const vectorsURL = new URL("./trust-vectors.json", import.meta.url);

/** The JavaScript half of the shared vectors; the Go test writes the other. */
function makeVector() {
  const { sealed, reply } = seal({ id: Buffer.alloc(16, 9), revocationSeq: 7 });
  const opened = openCommand(device, ID, pinned(), sealed, NOW);
  const result = opened.reply.writer(device)({ final: true, payload: Buffer.from("done") });
  reply.reader(target.key)(result);
  const fields = {
    operatorCert,
    enrolCert,
    deviceCert,
    revocations: issueRevocations(root, 7, [mallory.fingerprint]),
    command: sealed,
    result,
  };
  return Object.fromEntries(Object.entries(fields).map(([name, bytes]) => [name, bytes.toString("base64")]));
}

test("both implementations read each other's messages", () => {
  const vectors = JSON.parse(readFileSync(vectorsURL, "utf8"));
  if (process.env.UPDATE_TRUST_VECTORS) {
    vectors.js = makeVector();
    writeFileSync(vectorsURL, `${JSON.stringify(vectors, null, 2)}\n`);
  }
  assert.equal(root.fingerprint.toString("base64url"), vectors.root);
  assert.equal(machineToken(seed(3), root.fingerprint), vectors.machineToken);
  for (const from of ["go", "js"]) {
    const v = Object.fromEntries(Object.entries(vectors[from]).map(([k, s]) => [k, Buffer.from(s, "base64")]));
    const owner = pinned();
    owner.updateRevocations(v.revocations);
    assert.equal(owner.verifyDevice(v.enrolCert, v.deviceCert, NOW).deviceId, ID, from);
    assert.equal(owner.verifyOperator(v.operatorCert, NOW).expires, NOW + 30 * DAY, from);
    const { command: got, reply } = openCommand(device, ID, owner, v.command, NOW);
    assert.equal(got.payload.toString(), '{"command":"uptime"}', from);
    assert.equal(got.revocationSeq, 7, from);
    assert.deepEqual(got.id, Buffer.alloc(16, 9), from);
    assert.equal(reply.reader(device.publicKey)(v.result).payload.toString(), "done", from);
  }
});

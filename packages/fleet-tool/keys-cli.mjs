/** The commands that make, share and revoke keys. */
import { randomInt } from "node:crypto";
import { hostname } from "node:os";
import { createInterface } from "node:readline/promises";
import { entropyToMnemonic, mnemonicToEntropy } from "@scure/bip39";
import { wordlist } from "@scure/bip39/wordlists/english.js";
import { RENEW_BEFORE_MS, fromBase64, toBase64 } from "./keystore.mjs";
import { createSignedClient, postHub } from "./signed-client.mjs";
import {
  Identity,
  MAX_OPERATOR_LIFE_MS,
  PublicKey,
  Root,
  fromBase64url,
  issueEnrol,
  issueOperator,
  issueRevocations,
  machineToken,
  newSeed,
  signLogin,
  toBase64url,
} from "./trust.mjs";

const JOIN_WAIT_MS = 15 * 60_000;
const JOIN_POLL_MS = 3_000;
const DAY_MS = 86_400_000;

const HELP = {
  init: "init [--restore] [--replace] make your owner key, or bring it back from the 24 words",
  keys: "keys                        show the keys and machine tokens of this computer",
  token: "token <label> [--days N]    make a machine token",
  join: "join <owner key>            ask to control machines from this computer",
  approve: "approve <code>              approve the computer that shows this code",
  revoke: "revoke <label|machine|key>  cut off a machine token, a machine, or a computer",
  trust: "trust <machine>             accept the new key of a machine you set up again",
  legacy: "legacy <machine...>         let the hub command machines that have no key of their own",
};
export const KEY_COMMANDS = Object.keys(HELP);
export const KEY_HELP = Object.values(HELP).join("\n  ");

/**
 * 80 bits of the fingerprint in letters that cannot be misread. The owner types
 * them, so the hub cannot offer a key of its own for approval.
 */
export function joinCode(fingerprint) {
  const letters = "0123456789ABCDEFGHJKMNPQRSTVWXYZ";
  let bits = BigInt(`0x${Buffer.from(fingerprint.subarray(0, 10)).toString("hex")}`);
  let code = "";
  for (let i = 0; i < 16; i += 1) {
    code = letters[Number(bits & 31n)] + code;
    bits >>= 5n;
  }
  return code.match(/.{4}/g).join("-");
}

const normalCode = (text) =>
  String(text ?? "").toUpperCase().replaceAll("O", "0").replace(/[IL]/g, "1").replace(/[^0-9A-Z]/g, "");

/** Questions need a person: the words must not end up in the log of an AI agent. */
export function terminal() {
  if (!process.stdin.isTTY || !process.stdout.isTTY) {
    throw new Error("run this yourself in a terminal; it shows or asks for the 24 words of your owner key");
  }
  const lines = createInterface({ input: process.stdin, output: process.stdout });
  return { ask: (text) => lines.question(text), close: () => lines.close() };
}

function option(args, name) {
  const at = args.indexOf(name);
  return at < 0 ? undefined : args.splice(at, 2)[1];
}

export async function runKeyCommand(command, args, context) {
  const { store, url, print = console.log } = context;
  if (!url) throw new Error("Need FLEET_URL (env or ~/.fleet/mcp.env)");
  if (command === "init") return init(args, context);
  if (command === "join") return join(args, context);
  if (!store.exists) throw new Error("this computer has no keys yet; run `fleet-tool init` first");
  const client = createSignedClient({ store, url, fetch: context.fetch });

  if (command === "keys") {
    const { root, root_seed: seed, operator_expires: expires, issued = {} } = store.data;
    print(`Owner key: ${root}`);
    print(`The owner key itself is ${seed ? "" : "not "}on this computer.`);
    print(`This computer: ${joinCode(store.operator().fingerprint)}, may send commands until ${expires ? new Date(expires).toISOString().slice(0, 10) : "(not approved)"}`);
    const gone = new Set(store.root().revoked());
    for (const [key, item] of Object.entries(issued)) {
      print(`${item.kind === "enrol" ? "Machine token" : "Computer"}: ${item.label}  ${key}${gone.has(key) ? "  (revoked)" : ""}`);
    }
    return;
  }

  if (command === "token") {
    const limited = args.includes("--days");
    const life = limited ? Number(option(args, "--days")) * DAY_MS : 0;
    const label = args.join(" ").trim();
    if (!label || (limited && !(life > 0 && Number.isSafeInteger(life)))) throw new Error("usage: token <label> [--days N]");
    const root = store.requireRoot();
    const seed = newSeed();
    const enrol = new Identity(seed);
    const at = Date.now();
    const cert = issueEnrol(root, enrol.publicKey, at, life ? at + life : 0);
    await client.hub("/v1/trust/certs", { certs: [toBase64(cert)] });
    remember(store, enrol.fingerprint, "enrol", label);
    print(machineToken(seed, root.fingerprint));
    print("Enter it as the token on the new machine. It can add machines to your account, and cannot control any.");
    return;
  }

  if (command === "approve") {
    const root = store.requireRoot();
    const code = normalCode(args.join(""));
    if (code.length !== 16) throw new Error("usage: approve <code>, 16 letters and digits as shown by `fleet-tool join`");
    const { requests = [] } = await client.hub("/v1/trust/requests", {});
    for (const request of requests) {
      const key = new PublicKey(fromBase64(request.key));
      if (normalCode(joinCode(key.fingerprint)) !== code) continue;
      const at = Date.now();
      const cert = issueOperator(root, key, at, at + MAX_OPERATOR_LIFE_MS);
      await client.hub("/v1/trust/certs", { certs: [toBase64(cert)] });
      const label = String(request.label ?? "").replace(/[^ -~]/g, "?").slice(0, 64) || "computer";
      remember(store, key.fingerprint, "operator", label);
      print(`Approved ${label}. It may control your machines for 30 days.`);
      return;
    }
    throw new Error("no computer with this code is waiting; run `fleet-tool join` there again and compare the code");
  }

  if (command === "revoke") return revoke(args.join(" ").trim(), { store, client, print });

  if (command === "trust") {
    const name = args.join(" ").trim();
    if (!name) throw new Error("usage: trust <machine>");
    const device = await client.device(name, { accept: true });
    if (!device) throw new Error("this machine has no key of its own yet; give it a machine token first");
    print(`${name} is now ${device.deviceId} with key ${toBase64url(device.key.fingerprint)}.`);
    print('Compare it with "Device key" on the settings page of that machine.');
    return;
  }

  if (command === "legacy") {
    if (!args.length) throw new Error("usage: legacy <machine...>");
    for (const name of args) {
      await client.allowHub(name);
      print(`${name}: this computer uses the hub token for it, so whoever runs the hub can control it. This ends when the machine gets its own key.`);
    }
    return;
  }
  throw new Error(`unknown command ${command}`);
}

/** Another process may have made keys while this one waited for a person. */
function onlyOwner(data, pin) {
  if (data && data.root !== pin) throw new Error("this computer already follows another owner key");
  return { root: pin };
}

function remember(store, fingerprint, kind, label) {
  const key = toBase64url(fingerprint);
  store.update(({ issued }) => ({ issued: { ...issued, [key]: { kind, label } } }));
}

async function init(args, { store, url, token, fetch: send, print = console.log, person = terminal }) {
  const restore = args.includes("--restore");
  const replace = args.includes("--replace");
  let seed = store.data?.root_seed ? fromBase64(store.data.root_seed) : null;
  if (seed && restore) throw new Error("the owner key is already on this computer");
  if (!seed) {
    if (store.exists && !restore) {
      throw new Error(`this computer already follows an owner key; move ${store.path} away to start over`);
    }
    const { ask, close } = person();
    try {
      seed = restore ? await readWords(ask) : await newWords(ask, print);
    } finally {
      close();
    }
  }
  const root = new Identity(seed);
  const pin = toBase64url(root.fingerprint);
  if (store.exists && store.data.root !== pin) throw new Error("these words belong to another owner key");
  if (!store.data?.root_seed) {
    store.update((data) => ({
      ...onlyOwner(data, pin),
      root_key: toBase64(root.publicKey.bytes),
      root_seed: toBase64(seed),
      operator_seed: data?.operator_seed ?? toBase64(newSeed()),
    }));
  }
  const origin = new URL(url).origin;
  const at = Date.now();
  // The account link only tells the hub which machines to list. Machines and
  // computers follow the key.
  if (token) {
    const { highSecAuthorization } = await import("../fleet-worker/src/tokenv1.mjs");
    const authorization = await highSecAuthorization(token, url, send ?? fetch);
    await postHub({
      url,
      path: "/v1/trust/root",
      fetch: send,
      authorization,
      body: {
        root_key: store.data.root_key,
        at,
        sig: toBase64(signLogin(root, root.fingerprint, origin, at)),
        replace,
      },
    });
  } else if (!restore) {
    throw new Error("Need FLEET_TOKEN once, to show the hub which account is yours. Your key is saved; run `fleet-tool init` again with it.");
  }
  // A list that this computer forgot must not shrink with the next revocation.
  const { computers = [] } = await createSignedClient({ store, url, fetch: send }).hub("/v1/list_computers", {});
  print(`Ready. Your owner key: ${pin}`);
  print("Next: `fleet-tool token <label>` makes a token for each machine.");
  if (computers.length) {
    print("From now on this computer refuses machines without a key of their own. To keep using one through the hub until you move it: fleet-tool legacy <machine>");
  }
}

async function newWords(ask, print) {
  const seed = newSeed();
  const words = entropyToMnemonic(seed, wordlist).split(" ");
  print("These 24 words are your owner key. Whoever has them controls your machines.");
  print("Nobody can bring them back for you, not even the hub. Write them on paper:\n");
  for (let i = 0; i < words.length; i += 4) {
    print(words.slice(i, i + 4).map((word, j) => `${String(i + j + 1).padStart(2)}. ${word.padEnd(9)}`).join(" "));
  }
  print("");
  const asked = new Set();
  while (asked.size < 3) asked.add(randomInt(words.length));
  for (const index of asked) {
    while ((await ask(`Word ${index + 1}: `)).trim().toLowerCase() !== words[index]) {
      print("That is not it. Look at your paper.");
    }
  }
  return seed;
}

async function readWords(ask) {
  const text = (await ask("Your 24 words: ")).trim().toLowerCase().split(/\s+/).join(" ");
  try {
    return Buffer.from(mnemonicToEntropy(text, wordlist));
  } catch {
    throw new Error("these are not the 24 words of an owner key; check the order and the spelling");
  }
}

async function join(args, { store, url, fetch: send, print = console.log, pause = (ms) => new Promise((r) => setTimeout(r, ms)) }) {
  const pin = args[0] ?? store.data?.root;
  if (!pin) throw new Error("usage: join <owner key>, as shown by `fleet-tool keys` on your first computer");
  if (fromBase64url(pin, "owner key").length !== 32) throw new Error("this is not a complete owner key");
  if (store.exists && store.data.root !== pin) {
    throw new Error(`this computer already follows another owner key; move ${store.path} away to start over`);
  }
  const seed = store.data?.operator_seed ? fromBase64(store.data.operator_seed) : newSeed();
  const operator = new Identity(seed);
  const key = toBase64url(operator.fingerprint);
  const post = (path, body) => postHub({ url, path, body, fetch: send });
  await post("/v1/trust/request", { root: pin, key: toBase64(operator.publicKey.bytes), label: hostname() });
  print("On the computer with your owner key, run:\n");
  print(`  fleet-tool approve ${joinCode(operator.fingerprint)}\n`);
  const query = new URLSearchParams({ root: pin, key });
  for (const end = Date.now() + JOIN_WAIT_MS; Date.now() < end; await pause(JOIN_POLL_MS)) {
    const response = await (send ?? fetch)(`${url}/v1/trust/cert?${query}`);
    if (response.status === 404) continue;
    const reply = await response.json();
    if (!response.ok) throw new Error(reply.error || `hub error ${response.status}`);
    const list = reply.revocations ? fromBase64(reply.revocations) : null;
    // What this computer already knows to be revoked stays revoked.
    if (store.exists) store.learnRevocations(list);
    const root = store.exists ? store.root() : new Root(fromBase64url(pin), fromBase64(reply.root_key));
    if (list && !store.exists) root.updateRevocations(list);
    let cert;
    try {
      cert = root.verifyOperator(fromBase64(reply.cert));
    } catch (error) {
      if (/expired/.test(error.message)) continue;
      throw error;
    }
    if (toBase64url(cert.key.fingerprint) !== key) throw new Error("the hub sent the approval of another computer");
    // The old approval may still be there while a new one is on its way.
    if (store.data?.operator_expires && cert.expires <= store.data.operator_expires && cert.expires - Date.now() < RENEW_BEFORE_MS) continue;
    store.update((data) => ({
      ...onlyOwner(data, pin),
      root_key: reply.root_key,
      operator_seed: toBase64(seed),
      operator_cert: reply.cert,
      operator_expires: cert.expires,
    }));
    store.learnRevocations(list);
    print(`Approved until ${new Date(cert.expires).toISOString().slice(0, 10)}.`);
    return;
  }
  throw new Error("nobody approved this computer in time; run the same command again");
}

async function revoke(name, { store, client, print }) {
  if (!name) throw new Error("usage: revoke <label|machine|key>");
  const root = store.requireRoot();
  const mine = toBase64url(store.operator().fingerprint);
  const issued = Object.entries(store.data.issued ?? {});
  const matches = issued.filter(([key, item]) => item.label === name || (name.length >= 12 && key.startsWith(name)));
  if (matches.length > 1) {
    throw new Error(`"${name}" fits several keys; use one of: ${matches.map(([key]) => key.slice(0, 12)).join(", ")}`);
  }
  let [key] = matches[0] ?? [];
  // After `init --restore` this computer has no list of what it issued.
  if (!key && /^[\w-]{43}$/.test(name)) key = name;
  if (!key) {
    key = client.known.key(client.known.id(name));
    if (!key) {
      const device = await client.device(name);
      if (!device) throw new Error("this machine has no key of its own; delete its old token on the website");
      key = toBase64url(device.key.fingerprint);
    }
  }
  if (key === mine) throw new Error("this is the computer you are using; revoke it from another one");
  // Logging in first brings the newest list, so nothing already revoked is lost.
  await client.hub("/v1/list_computers", {});
  const gone = new Set([key]);
  // A hub can hide a newer list after `init --restore`. A machine that has it
  // answers with it, and then the next list must contain both.
  for (let round = 1; ; round += 1) {
    let seq = 0;
    store.update(() => {
      const known = store.root();
      for (const old of known.revoked()) gone.add(old);
      seq = known.revocationSeq + 1;
      return { revocations: toBase64(issueRevocations(root, seq, [...gone].map((fp) => fromBase64url(fp)))) };
    });
    const missing = await spreadRevocations(store, client);
    if (store.root().revocationSeq > seq && round < 5) continue;
    print(`Revoked ${name} (${key.slice(0, 12)}).`);
    if (missing.length) {
      print(`Not confirmed by: ${missing.join(", ")}. They learn it with the next command or connection.`);
    }
    return;
  }
}

/** Returns the machines that did not confirm the list. */
async function spreadRevocations(store, client) {
  const { failed = [] } = await client.hub("/v1/trust/revocations", { revocations: store.data.revocations });
  // Do not take the hub's word for it: ask every machine that is online.
  const gone = new Set(store.root().revoked());
  const { computers = [] } = await client.hub("/v1/list_computers", {});
  const missing = new Set(failed);
  for (const computer of computers) {
    if (!computer.online) {
      const key = client.known.key(computer.id);
      if (key && !gone.has(key)) missing.add(computer.id);
      continue;
    }
    try {
      const device = await client.device(computer.id);
      if (device && !(await client.sendRevocations(device))) missing.add(computer.id);
    } catch (error) {
      if (error.json?.code !== "NO_OWN_KEY" && !/revoked/.test(error.message)) missing.add(computer.id);
    }
  }
  return [...missing];
}

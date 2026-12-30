import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { chmodSync, copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { test } from "node:test";

const root = join(dirname(fileURLToPath(import.meta.url)), "..");
const posix = process.platform === "win32" ? "bash and python3 needed" : false;

const APP_ID = "1:1:android:abc";

/** A copy of the script and a stand-in Gradle that records its input. */
function fixture(t, { agent = true, push = true } = {}) {
  const dir = mkdtempSync(join(tmpdir(), "fleet-android-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const app = join(dir, "packages/fleet-android-bridge/app");
  mkdirSync(join(dir, "scripts"));
  mkdirSync(app, { recursive: true });
  copyFileSync(join(root, "scripts/package-android.sh"), join(dir, "scripts/package-android.sh"));
  const files = { "resources.arsc": push ? APP_ID : "x", "classes.dex": push ? "fleet_wake" : "x" };
  if (agent) files["lib/arm64-v8a/libfleet.so"] = "x";
  const gradle = join(dir, "gradle");
  writeFileSync(
    gradle,
    `#!/usr/bin/env bash
set -e
test -s "${app}/google-services.json"
echo "$FLEET_ANDROID_VERSION_NAME $FLEET_ANDROID_VERSION_CODE" > "${dir}/version"
mkdir -p "${app}/build/outputs/apk/release"
python3 -I -c 'import json, sys, zipfile
with zipfile.ZipFile(sys.argv[1], "w") as z:
    for name, text in json.loads(sys.argv[2]).items():
        z.writestr(name, text)' "${app}/build/outputs/apk/release/app-release.apk" '${JSON.stringify(files)}'
`,
  );
  chmodSync(gradle, 0o755);
  writeFileSync(join(dir, "key.p12"), "key");
  const client = {
    mobilesdk_app_id: APP_ID,
    android_client_info: { package_name: "cc.ginfo.fleet.bridge" },
  };
  writeFileSync(join(dir, "firebase.json"), JSON.stringify({ client: [{ client_info: client }] }));
  return (version, env = {}) => {
    const run = spawnSync("bash", [join(dir, "scripts/package-android.sh"), version, join(dir, "out")], {
      encoding: "utf8",
      env: {
        ...process.env,
        GRADLE: gradle,
        ANDROID_KEYSTORE_PATH: join(dir, "key.p12"),
        ANDROID_KEYSTORE_PASS: "pass",
        GOOGLE_SERVICES_JSON: join(dir, "firebase.json"),
        ...env,
      },
    });
    assert.equal(existsSync(join(app, "google-services.json")), false, "the config copy is removed");
    return { ...run, version: () => readFileSync(join(dir, "version"), "utf8").trim() };
  };
}

test("versionCode grows with every release version", { skip: posix }, (t) => {
  const pack = fixture(t);
  const codes = ["0.6.9", "0.6.11", "0.7.0", "1.0.0"].map((version) => {
    const run = pack(version);
    assert.equal(run.status, 0, run.stderr);
    const [name, code] = run.version().split(" ");
    assert.equal(name, version);
    return Number(code);
  });
  assert.deepEqual(codes, [609, 611, 700, 10000]);
});

test("a release APK needs the release key, the built-in agent and push", { skip: posix }, (t) => {
  const pack = fixture(t);
  assert.match(pack("0.6.11", { ANDROID_KEYSTORE_PATH: "" }).stderr, /ANDROID_KEYSTORE_PATH/);
  assert.match(pack("0.6.11", { ANDROID_KEYSTORE_PASS: "" }).stderr, /ANDROID_KEYSTORE_PASS/);
  assert.match(pack("0.6.100").stderr, /parts below 100/);
  const bare = fixture(t, { agent: false })("0.6.11");
  assert.notEqual(bare.status, 0);
  assert.match(bare.stderr, /does not carry the built-in agent/);
  assert.match(pack("0.6.11", { GOOGLE_SERVICES_JSON: "" }).stderr, /GOOGLE_SERVICES_JSON/);
  const deaf = fixture(t, { push: false })("0.6.11");
  assert.notEqual(deaf.status, 0);
  assert.match(deaf.stderr, /does not carry the Firebase config/);
});

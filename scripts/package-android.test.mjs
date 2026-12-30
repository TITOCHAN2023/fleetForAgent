import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { chmodSync, copyFileSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { test } from "node:test";

const root = join(dirname(fileURLToPath(import.meta.url)), "..");
const posix = process.platform === "win32" ? "bash and python3 needed" : false;

/** A copy of the script next to a stand-in build-apk.sh that records its input. */
function fixture(t, { agent = true } = {}) {
  const dir = mkdtempSync(join(tmpdir(), "fleet-android-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  mkdirSync(join(dir, "scripts"));
  mkdirSync(join(dir, "packages/fleet-android-bridge"), { recursive: true });
  copyFileSync(join(root, "scripts/package-android.sh"), join(dir, "scripts/package-android.sh"));
  const build = join(dir, "packages/fleet-android-bridge/build-apk.sh");
  writeFileSync(
    build,
    `#!/usr/bin/env bash
echo "$FLEET_ANDROID_VERSION_NAME $FLEET_ANDROID_VERSION_CODE" > "${dir}/version"
python3 -I -c 'import sys, zipfile
zipfile.ZipFile(sys.argv[1], "w").writestr(sys.argv[2], "x")' "$1" ${agent ? "lib/arm64-v8a/libfleet.so" : "classes.dex"}
`,
  );
  chmodSync(build, 0o755);
  writeFileSync(join(dir, "key.p12"), "key");
  return (version, env = {}) => {
    const run = spawnSync("bash", [join(dir, "scripts/package-android.sh"), version, join(dir, "out")], {
      encoding: "utf8",
      env: { ...process.env, ANDROID_KEYSTORE_PATH: join(dir, "key.p12"), ANDROID_KEYSTORE_PASS: "pass", ...env },
    });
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

test("a release APK needs the release key and the built-in agent", { skip: posix }, (t) => {
  const pack = fixture(t);
  assert.match(pack("0.6.11", { ANDROID_KEYSTORE_PATH: "" }).stderr, /ANDROID_KEYSTORE_PATH/);
  assert.match(pack("0.6.11", { ANDROID_KEYSTORE_PASS: "" }).stderr, /ANDROID_KEYSTORE_PASS/);
  assert.match(pack("0.6.100").stderr, /parts below 100/);
  const bare = fixture(t, { agent: false })("0.6.11");
  assert.notEqual(bare.status, 0);
  assert.match(bare.stderr, /does not carry the built-in agent/);
});

import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const root = join(dirname(fileURLToPath(import.meta.url)), "..");
const workflows = [
  ".github/workflows/ci.yml",
  ".github/workflows/release-agent.yml",
  ".github/workflows/windows-plugin-process-tree.yml",
  ".github/workflows/deploy-hub.yml",
  ".github/workflows/release-self-hosted-hub.yml",
];

test("GitHub Actions are pinned to immutable commits with an exact version comment", () => {
  for (const relative of workflows) {
    const source = readFileSync(join(root, relative), "utf8");
    const uses = [...source.matchAll(/^\s*uses:\s*([^\s#]+)(?:\s+#\s*(v\d+\.\d+\.\d+))?\s*$/gm)];
    assert.ok(uses.length > 0, `${relative}: no actions found`);
    for (const [, action, version] of uses) {
      assert.match(
        action,
        /^[\w.-]+(?:\/[\w.-]+)+@[0-9a-f]{40}$/,
        `${relative}: floating action ${action}`,
      );
      assert.match(
        version ?? "",
        /^v\d+\.\d+\.\d+$/,
        `${relative}: missing exact version comment for ${action}`,
      );
    }
  }
});

test("release publication is rerunnable and verifies every uploaded asset", () => {
  const source = readFileSync(join(root, ".github/workflows/release-agent.yml"), "utf8");
  assert.match(source, /gh release view "\$GITHUB_REF_NAME"/);
  assert.match(source, /gh release create "\$GITHUB_REF_NAME"/);
  assert.match(source, /gh release upload "\$GITHUB_REF_NAME" --clobber "\$\{assets\[@\]\}"/);
  assert.match(source, /test "\$\{#tool_archives\[@\]\}" = "1"/);
  assert.match(source, /test "\$\{#tool_checksums\[@\]\}" = "1"/);
  assert.match(source, /"public\/dl\/checksums-\$\{version\}\.txt"/);
  assert.match(source, /for asset in "\$\{assets\[@\]\}"/);
  assert.match(source, /test -f "\$asset"/);
  assert.match(source, /grep -Fxc "\$name" "\$published"/);
});

test("an APK is published only when the release key signed it", () => {
  const source = readFileSync(join(root, ".github/workflows/release-agent.yml"), "utf8");
  const job = source.slice(source.indexOf("  build-android:"), source.indexOf("  publish:"));
  assert.match(job, /secrets\.ANDROID_KEYSTORE_BASE64/);
  assert.match(job, /secrets\.ANDROID_GOOGLE_SERVICES_JSON/);
  assert.match(job, /package-android\.sh "\$\{GITHUB_REF_NAME#v\}" public\/dl/);
  const steps = job.split("\n      - ").slice(1);
  for (const step of steps.filter((text) => !text.includes("id: key"))) {
    assert.match(step, /if: steps\.key\.outputs\.present == 'true'/);
  }
  assert.match(source, /ANDROID_BUILT: \$\{\{ needs\.build-android\.outputs\.built \}\}/);
  assert.match(source, /assets\+=\(public\/dl\/FleetBridge-android\.apk public\/dl\/FleetBridge-android\.apk\.sha256\)/);
});

test("macOS release validation serializes process and PTY packages", () => {
  const source = readFileSync(join(root, ".github/workflows/release-agent.yml"), "utf8");
  assert.match(
    source,
    /- name: Test Agent on macOS[\s\S]*?working-directory: packages\/fleet-agent[\s\S]*?run: go test -p 1 \.\/\.\.\./,
  );
});

test("hosted hub deploy bakes GITHUB_SHA and refuses a missing Cloudflare token", () => {
  const source = readFileSync(join(root, ".github/workflows/deploy-hub.yml"), "utf8");
  assert.match(source, /--var "SOURCE_COMMIT:\$\{GITHUB_SHA\}"/);
  assert.match(source, /secrets\.CLOUDFLARE_API_TOKEN/);
  assert.match(source, /CLOUDFLARE_API_TOKEN must live as a GitHub Actions secret/);
  assert.match(source, /wrangler deploy --dry-run --outdir/);
  assert.match(source, /actions\/attest@/);
  assert.doesNotMatch(source, /--keep-vars/);
  assert.match(source, /Do not keep dashboard vars/);
});

test("macOS release packaging selects ownership flags by tar implementation", () => {
  const source = readFileSync(join(root, "scripts/package-agent.sh"), "utf8");
  assert.match(source, /\*"GNU tar"\*\) tar_owner_args=\(--owner=0 --group=0 --numeric-owner\)/);
  assert.match(
    source,
    /\*bsdtar\*\|\*libarchive\*\) tar_owner_args=\(--uid 0 --gid 0 --numeric-owner\)/,
  );
  assert.match(source, /unsupported tar implementation; GNU tar or bsdtar required/);
});

test("hosted deploy requires verification on main and uploads the attested script without rebuilding", () => {
  const source = readFileSync(join(root, ".github/workflows/deploy-hub.yml"), "utf8");
  assert.match(source, /needs: verify/);
  assert.match(source, /if: github.ref == 'refs\/heads\/main'/);
  assert.match(source, /environment: production/);
  assert.match(source, /vars\.FLEET_HUB_DEPLOY_TARGET == 'cloudflare'/);
  const verification = source.slice(source.indexOf("  verify:"), source.indexOf("  deploy:"));
  assert.match(verification, /npm test/);
  assert.match(verification, /npm run typecheck/);
  assert.doesNotMatch(verification, /secrets\./);
  assert.match(source, /wrangler deploy "\$SOURCE_BUNDLE_PATH" --no-bundle --config wrangler\.toml/);
});

test("self-hosted releases require successful current-main CI and do not replace Agent latest", () => {
  const source = readFileSync(join(root, ".github/workflows/release-self-hosted-hub.yml"), "utf8");
  assert.match(source, /workflow_run:/);
  assert.match(source, /github\.event\.workflow_run\.conclusion == 'success'/);
  assert.match(source, /github\.event\.workflow_run\.head_repository\.full_name == github\.repository/);
  assert.match(source, /github\.event\.workflow_run\.head_sha == github\.sha/);
  assert.match(source, /--latest=false/);
  assert.match(source, /actions\/attest@/);
  assert.doesNotMatch(source, /--clobber|secrets\./);
});

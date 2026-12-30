/**
 * Build an npm-installable tarball of packages/fleet-tool for
 *   npx -y https://fleet.ginfo.cc/fleet-tool.tgz
 *
 * fleet-tool imports ../fleet-worker/src/tokenv1.mjs. npm pack of that
 * folder alone is not runnable, so this stages a self-contained package.
 */
import { cpSync, mkdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { execFileSync } from "node:child_process";

const ROOT = join(dirname(fileURLToPath(import.meta.url)), "..");
const TOOL_DIR = join(ROOT, "packages/fleet-tool");
const WORKER_SRC = join(ROOT, "packages/fleet-worker/src");
/** Worker modules that the tool shares. They are packed next to it. */
const WORKER_MODULES = ["tokenv1.mjs", "presence.mjs"];
/** Exact versions, because the tool holds keys. */
const DEPENDENCIES = {
  ...JSON.parse(readFileSync(join(TOOL_DIR, "package.json"), "utf8")).dependencies,
  ws: "8.18.3",
};
const WINDOWS_JOB_HOST_DIR = join(TOOL_DIR, "windows-job-host");
const WINDOWS_JOB_HOST_GO_TOOLCHAIN = "go1.25.0";
export const DEFAULT_OUT = join(ROOT, "packages/fleet-worker/public/fleet-tool.tgz");

const WORKER_IMPORT = 'from "../fleet-worker/src/tokenv1.mjs"';
const packImports = (src) => src.replaceAll('"../fleet-worker/src/', '"./');

function normalizedText(path) {
  return readFileSync(path, "utf8").replaceAll("\r\n", "\n");
}

export function fleetToolVersion(operatorSrc = readFileSync(join(TOOL_DIR, "operator.mjs"), "utf8")) {
  const m = operatorSrc.match(/export const FLEET_VERSION = "([^"]+)"/);
  if (!m) throw new Error("FLEET_VERSION missing from packages/fleet-tool/operator.mjs");
  return m[1];
}

export function rewriteToolIndex(src) {
  if (!src.includes(WORKER_IMPORT)) {
    throw new Error(`packages/fleet-tool/index.mjs must import tokenv1 via ${WORKER_IMPORT}`);
  }
  return packImports(src);
}

function buildWindowsJobHosts(stage) {
  const bin = join(stage, "bin");
  mkdirSync(bin, { recursive: true });
  for (const arch of ["amd64", "arm64"]) {
    execFileSync(
      "go",
      [
        "build",
        "-buildvcs=false",
        "-trimpath",
        "-ldflags=-s -w -buildid=",
        "-o",
        join(bin, `fleet-tool-windows-job-host-${arch}.exe`),
        ".",
      ],
      {
        cwd: WINDOWS_JOB_HOST_DIR,
        env: {
          ...process.env,
          CGO_ENABLED: "0",
          GOOS: "windows",
          GOARCH: arch,
          GOTOOLCHAIN: WINDOWS_JOB_HOST_GO_TOOLCHAIN,
          GOCACHE: process.env.FLEET_TOOL_GO_CACHE || join(tmpdir(), "fleet-tool-go-build-cache"),
        },
        stdio: "inherit",
      },
    );
  }
}

export function packFleetTool({ outFile = DEFAULT_OUT } = {}) {
  const stage = join(tmpdir(), `fleet-tool-pack-${process.pid}-${Date.now()}`);
  rmSync(stage, { recursive: true, force: true });
  mkdirSync(stage, { recursive: true });
  try {
    writeFileSync(join(stage, "index.mjs"), rewriteToolIndex(normalizedText(join(TOOL_DIR, "index.mjs"))));
    const modules = [
      "operator.mjs",
      "recovery.mjs",
      "mcp-protocol.mjs",
      "room-client.mjs",
      "rtc.mjs",
      "file-transfer-cli.mjs",
      "file-transfer-contract.mjs",
      "file-transfer-rtc.mjs",
      "port-forward.mjs",
      "plugin-peer-api.mjs",
      "plugin-peer-plugin.mjs",
      "plugin-peer-runtime.mjs",
      "official-plugins.generated.mjs",
      "trust-core.mjs",
      "trust.mjs",
      "keystore.mjs",
      "signed-client.mjs",
      "keys-cli.mjs",
    ];
    for (const module of modules) {
      const source = packImports(normalizedText(join(TOOL_DIR, module))).replaceAll('import("../fleet-room/client.mjs")', 'import("./room/client.mjs")');
      writeFileSync(join(stage, module), source);
    }
    mkdirSync(join(stage, "room"));
    writeFileSync(join(stage, "room/client.mjs"), normalizedText(join(ROOT, "packages/fleet-room/client.mjs")).replaceAll(WORKER_IMPORT, 'from "../tokenv1.mjs"'));
    writeFileSync(join(stage, "room/relay.mjs"), normalizedText(join(ROOT, "packages/fleet-room/relay.mjs")));
    buildWindowsJobHosts(stage);
    for (const module of WORKER_MODULES) {
      writeFileSync(join(stage, module), normalizedText(join(WORKER_SRC, module)));
    }
    writeFileSync(join(stage, "README.md"), normalizedText(join(TOOL_DIR, "README.md")));
    writeFileSync(
      join(stage, "package.json"),
      `${JSON.stringify(
        {
          name: "fleet-tool",
          version: fleetToolVersion(),
          license: "MIT",
          type: "module",
          bin: { "fleet-tool": "./index.mjs" },
          dependencies: DEPENDENCIES,
          files: [
            "index.mjs",
            ...modules,
            "room/client.mjs",
            "room/relay.mjs",
            "bin/fleet-tool-windows-job-host-amd64.exe",
            "bin/fleet-tool-windows-job-host-arm64.exe",
            ...WORKER_MODULES,
            "README.md",
          ],
        },
        null,
        2,
      )}\n`,
    );
    const npmCommand = process.platform === "win32" ? (process.env.ComSpec || "cmd.exe") : "npm";
    const npmArgs = process.platform === "win32"
      ? ["/d", "/s", "/c", "npm pack --json"]
      : ["pack", "--json"];
    const packed = JSON.parse(execFileSync(npmCommand, npmArgs, { cwd: stage, encoding: "utf8" }));
    const filename = packed[0]?.filename;
    if (!filename) throw new Error("npm pack did not return a filename");
    mkdirSync(dirname(outFile), { recursive: true });
    cpSync(join(stage, filename), outFile);
    return outFile;
  } finally {
    rmSync(stage, { recursive: true, force: true });
  }
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
  const out = packFleetTool();
  console.log(out);
}

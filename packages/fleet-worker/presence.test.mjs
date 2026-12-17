import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { test } from "node:test";
import {
  DEFAULT_UPDATE_BASE,
  DESKTOP_BATCH_WAIT_MAX_MS,
  DESKTOP_PATHS,
  DESKTOP_WAIT_MS,
  HEARTBEAT_WAIT_DEFAULT_MS,
  HEARTBEAT_WAIT_MAX_MS,
  advertisedUpdate,
  agentVerFromBody,
  archFromBody,
  checksumsURL,
  clampHeartbeatWaitMs,
  desktopCapGap,
  desktopPlan,
  desktopWaitBudgetMs,
  hasDesktopBatch,
  computerPublic,
  hasComputerUse,
  joinCaps,
  normalizeCaps,
  normalizePermit,
  parseChecksums,
  unsupportedCapBody,
  versionedUpdateBase,
} from "./src/presence.mjs";

const here = dirname(fileURLToPath(import.meta.url));

test("advertisedUpdate is empty without a version", () => {
  assert.deepEqual(advertisedUpdate({}), {});
  assert.deepEqual(advertisedUpdate({ latestAgentVer: "  " }), {});
});

test("advertisedUpdate includes version, channel URL, and checksums URL", () => {
  const got = advertisedUpdate({ latestAgentVer: "0.3.2" });
  assert.equal(got.latest_agent_ver, "0.3.2");
  assert.equal(got.update_base, DEFAULT_UPDATE_BASE.replace("latest/download", "download/v0.3.2"));
  assert.equal(got.update_checksums, checksumsURL(got.update_base, "0.3.2"));
  assert.equal(got.update_checksums.endsWith("/checksums-0.3.2.txt"), true);
});

test("held rollouts never mix latest binaries with an older checksum manifest", () => {
  const base = "https://github.com/TITOCHAN2023/fleetForAgent/releases/download/v0.6.6";
  for (const updateBase of [undefined, DEFAULT_UPDATE_BASE, `${DEFAULT_UPDATE_BASE}/`]) {
    const got = advertisedUpdate({ latestAgentVer: "0.6.6", updateBase });
    assert.equal(got.update_base, base);
    assert.equal(got.update_checksums, `${base}/checksums-0.6.6.txt`);
  }
  assert.equal(versionedUpdateBase(DEFAULT_UPDATE_BASE, "v0.6.7"), base.replace("0.6.6", "0.6.7"));
  assert.deepEqual(advertisedUpdate({ latestAgentVer: "../../latest" }), {});
});

test("advertisedUpdate can inline checksums.txt so the client does not guess", () => {
  const got = advertisedUpdate({
    latestAgentVer: "0.3.2",
    updateBase: "http://127.0.0.1:9/dl",
    checksumsText: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa  fleet-agent-linux-amd64.tar.gz\n",
  });
  assert.equal(got.update_base, "http://127.0.0.1:9/dl");
  assert.equal(got.update_checksums, "http://127.0.0.1:9/dl/checksums-0.3.2.txt");
  assert.equal(got.update_sums["fleet-agent-linux-amd64.tar.gz"], "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa");
  assert.deepEqual(parseChecksums("# skip\nnot-a-sum  x\n"), {});
});

test("heartbeat with version stores that agent_ver", () => {
  assert.equal(agentVerFromBody({ agent_ver: "0.2.8" }), "0.2.8");
  assert.equal(agentVerFromBody({ agent_ver: " 0.2.9 " }), "0.2.9");
});

test("agent version rejects control characters and oversized storage input", () => {
  assert.equal(agentVerFromBody({ agent_ver: "0.6.3\nforged" }), undefined);
  assert.equal(agentVerFromBody({ agent_ver: "x".repeat(65) }), undefined);
  assert.equal(agentVerFromBody({ agent_ver: "版本-0.6.3" }), "版本-0.6.3");
});

test("heartbeat without version is compat — leave stored agentVer alone", () => {
  assert.equal(agentVerFromBody({}), undefined);
  assert.equal(agentVerFromBody(undefined), undefined);
  assert.equal(agentVerFromBody({ agent_ver: "" }), undefined);
  assert.equal(agentVerFromBody({ agent_ver: "   " }), undefined);
  assert.equal(agentVerFromBody({ agent_ver: null }), undefined);
});

test("hello arch is stored; heartbeat without arch keeps the stored value", () => {
  assert.equal(archFromBody({ arch: "arm64" }), "arm64");
  assert.equal(archFromBody({ arch: " amd64 " }), "amd64");
  assert.equal(archFromBody({}), undefined);
  assert.equal(archFromBody(undefined), undefined);
  assert.equal(archFromBody({ arch: "" }), undefined);
  assert.equal(archFromBody({ arch: "   " }), undefined);
  assert.equal(archFromBody({ arch: null }), undefined);
});

test("computerPublic is the list_computers row and never leaks userId or IPs", () => {
  const row = computerPublic({
    id: "win-1",
    alias: "build-box",
    name: "MySuperPC",
    os: "windows",
    online: true,
    lastSeen: 2000,
    agentVer: "0.2.5",
    userId: "secret-user",
    ip: "10.0.0.8",
  });
  assert.deepEqual(row, {
    id: "win-1",
    alias: "build-box",
    name: "MySuperPC",
    os: "windows",
    online: true,
    lastSeen: 2000,
    agentVer: "0.2.5",
    caps: [],
    permit: null,
  });
  assert.equal(computerPublic({}), null);
  assert.equal(computerPublic(null), null);
});

test("worker heartbeat 404s a missing catalog row before DeviceDO offline", () => {
  const src = readFileSync(join(here, "src/index.ts"), "utf8");
  const start = src.indexOf('url.pathname === "/v1/heartbeat"');
  assert.notEqual(start, -1);
  const deviceDo = src.indexOf('url.pathname === "/heartbeat" && request.method === "POST"');
  assert.ok(deviceDo > start);
  const slice = src.slice(start, deviceDo);
  assert.match(slice, /resolveOwnedDevice/);
  assert.match(slice, /not found/);
  assert.ok(slice.indexOf("resolveOwnedDevice") < slice.indexOf("env.DEVICE.get"));
});

test("caps split from SQL text and stay arrays on the public row", () => {
  assert.deepEqual(normalizeCaps(undefined), []);
  assert.deepEqual(normalizeCaps("shell,pane,computer_use"), ["shell", "pane", "computer_use"]);
  assert.deepEqual(normalizeCaps(["shell", "pane"]), ["shell", "pane"]);
  assert.equal(joinCaps(["shell", "pane", "computer_use"]), "shell,pane,computer_use");
  assert.equal(normalizePermit("ask"), "ask");
  assert.equal(normalizePermit(""), null);
  assert.equal(normalizePermit("maybe"), null);
  const row = computerPublic({
    id: "win-1",
    name: "pc",
    os: "windows",
    online: true,
    lastSeen: 1,
    caps: "shell,pane,computer_use",
    permit: "ask",
  });
  assert.deepEqual(row.caps, ["shell", "pane", "computer_use"]);
  assert.equal(row.permit, "ask");
  assert.equal(hasComputerUse(row), true);
  assert.equal(hasComputerUse({ caps: ["shell", "pane"] }), false);
  const miss = unsupportedCapBody({ agentVer: "0.2.10", os: "darwin" });
  assert.equal(miss.code, "UNSUPPORTED_CAP");
  assert.equal(miss.os, "darwin");
  assert.equal(DESKTOP_WAIT_MS, 8_000);
});

test("worker desktop HTTP 409s missing cap before DeviceDO send", () => {
  const src = readFileSync(join(here, "src/index.ts"), "utf8");
  assert.deepEqual(DESKTOP_PATHS, ["/v1/desktop_screenshot", "/v1/desktop_action", "/v1/desktop_batch"]);
  assert.match(src, /desktopCapGap/);
  const shot = src.indexOf("DESKTOP_PATHS.includes(url.pathname)");
  const device = src.indexOf('url.pathname === "/desktop"');
  assert.notEqual(shot, -1);
  assert.notEqual(device, -1);
  assert.ok(shot < device);
  assert.match(src, /parsed\.type === "desktop"/);
  const desktopHandler = src.slice(src.indexOf('if (parsed.type === "desktop")'), src.indexOf('if (parsed.type === "desktop")') + 400);
  assert.equal(desktopHandler.includes("storage.put"), false);
  const desktopDo = src.slice(src.indexOf('url.pathname === "/desktop"'), src.indexOf('url.pathname === "/heartbeat"'));
  assert.match(desktopDo, /NOT_READY/);
  assert.match(desktopDo, /Array\.isArray\(att\.caps\)/);
  const notReady = desktopDo.indexOf("NOT_READY");
  const unsup = desktopDo.indexOf("desktopCapGap");
  assert.ok(notReady !== -1 && unsup !== -1 && notReady < unsup);
});

test("heartbeat wait is short so an offline or mute client cannot hang the hub", () => {
  assert.equal(HEARTBEAT_WAIT_DEFAULT_MS, 3_000);
  assert.equal(HEARTBEAT_WAIT_MAX_MS, 10_000);
  assert.equal(clampHeartbeatWaitMs(undefined), HEARTBEAT_WAIT_DEFAULT_MS);
  assert.equal(clampHeartbeatWaitMs(0), HEARTBEAT_WAIT_DEFAULT_MS);
  assert.equal(clampHeartbeatWaitMs(80), 80);
  assert.equal(clampHeartbeatWaitMs(60_000), HEARTBEAT_WAIT_MAX_MS);
});

test("desktop wait budget covers the agent's holds and settle watches", () => {
  assert.equal(desktopWaitBudgetMs("desktop_screenshot", {}), DESKTOP_WAIT_MS);
  // plain action without a screenshot: unchanged
  assert.equal(desktopWaitBudgetMs("desktop_action", { action: "left_click" }), DESKTOP_WAIT_MS);
  // post-action screenshot: default settle 1.5s, capped at 10s
  assert.equal(desktopWaitBudgetMs("desktop_action", { action: "key", return_screenshot: true }), DESKTOP_WAIT_MS + 1_500);
  assert.equal(desktopWaitBudgetMs("desktop_action", { action: "key", return_screenshot: true, settle_ms: 60_000 }), DESKTOP_WAIT_MS + 10_000);
  // confirm countdown up to 15s, wait up to 5s
  assert.equal(desktopWaitBudgetMs("desktop_action", { action: "confirm", duration_ms: 10_000 }), DESKTOP_WAIT_MS + 10_000);
  assert.equal(desktopWaitBudgetMs("desktop_action", { action: "confirm", duration_ms: 99_000 }), DESKTOP_WAIT_MS + 15_000);
  assert.equal(desktopWaitBudgetMs("desktop_action", { action: "wait", duration_ms: 99_000 }), DESKTOP_WAIT_MS + 5_000);
  // batch: 3s per step + per-step watch + final settle
  assert.equal(
    desktopWaitBudgetMs("desktop_batch", { settle_ms: 0, actions: [{ action: "key", key: "Return", until: "change" }] }),
    DESKTOP_WAIT_MS + 3_000 + 10_000,
  );
  assert.equal(
    desktopWaitBudgetMs("desktop_batch", { actions: [{ action: "key", settle_ms: 500 }] }),
    DESKTOP_WAIT_MS + 1_500 + 3_000 + 500,
  );
  const many = Array.from({ length: 40 }, () => ({ action: "key", until: "stable" }));
  assert.equal(desktopWaitBudgetMs("desktop_batch", { actions: many }), DESKTOP_BATCH_WAIT_MAX_MS);
  // typing can take up to 6s on Linux
  assert.equal(desktopWaitBudgetMs("desktop_batch", { settle_ms: 0, actions: [{ action: "type", text: "hi" }] }), DESKTOP_WAIT_MS + 3_000 + 6_000);
  // the hub can pass its own base
  assert.equal(desktopWaitBudgetMs("desktop_screenshot", {}, 800), 800);
});

test("desktop_batch needs its own cap", () => {
  assert.equal(hasDesktopBatch({ caps: ["computer_use", "desktop_batch"] }), true);
  assert.equal(hasDesktopBatch({ caps: ["computer_use"] }), false);
  assert.equal(unsupportedCapBody({}, "desktop_batch").missing, "desktop_batch");
});

test("desktopPlan forwards only the agent's fields, per request kind", () => {
  const extra = { device_id: "d", secret: "x" };
  assert.deepEqual(desktopPlan("/v1/desktop_screenshot", { ...extra, max_width: 800 }), {
    type: "desktop_screenshot",
    body: { max_width: 800, max_height: undefined },
  });
  // action:"screenshot" on desktop_action is an alias for desktop_screenshot
  assert.equal(desktopPlan("/v1/desktop_action", { action: "screenshot" }).type, "desktop_screenshot");
  const act = desktopPlan("/v1/desktop_action", { ...extra, action: "key", key: "a", return_screenshot: true, motion: "instant" });
  assert.equal(act.type, "desktop_action");
  assert.equal(act.body.return_screenshot, true);
  assert.equal(act.body.motion, "instant");
  assert.equal("secret" in act.body || "device_id" in act.body, false);
  const batch = desktopPlan("/v1/desktop_batch", { ...extra, actions: [{ action: "key" }], settle_ms: 0 });
  assert.equal(batch.type, "desktop_batch");
  assert.deepEqual(batch.body.actions, [{ action: "key" }]);
  assert.equal("secret" in batch.body, false);
});

test("desktopCapGap: computer_use first, then desktop_batch for batches", () => {
  assert.equal(desktopCapGap({ caps: ["shell"] }, "desktop_action").missing, "computer_use");
  assert.equal(desktopCapGap({ caps: ["computer_use"] }, "desktop_action"), null);
  assert.equal(desktopCapGap({ caps: ["computer_use"] }, "desktop_batch").missing, "desktop_batch");
  assert.equal(desktopCapGap({ caps: ["computer_use", "desktop_batch"] }, "desktop_batch"), null);
});

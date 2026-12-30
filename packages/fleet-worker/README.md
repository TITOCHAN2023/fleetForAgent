# fleet-hub (Cloudflare Worker)

Relay only. Machines dial **out** over WebSocket. Operators call HTTPS.

It shares the v1 Envelope and core routes with `packages/fleet-hub`, but not its authentication model: this Worker is multi-account and uses per-account `flt_1`; the Node hub is a single-user relay.

Jobs do **not** run on the Worker. The device keeps a pane buffer (tmux-style snapshot). The wire is latest-wins at ~4 Hz. `POST /v1/run` returns `accepted` immediately.

Agent 0.6.6 and fleet-tool 0.6.3 may negotiate a direct WebRTC DataChannel through this Worker for shell, pane, desktop, and task plugin traffic. WSS remains connected for control, signed token revocation, and fallback. New peers ACK terminal DataChannel replies; an unacknowledged result is replayed once through WSS, while healthy direct traffic still bypasses the Worker. The DataChannel carries the unchanged v1 Envelope, so those handlers do not fork. The shipped public `[vars]` config uses `stun:stun.cloudflare.com:3478` by default; replace `RTC_STUN_URLS` with up to four comma-separated STUN URLs when self-hosting. It is not a secret. There is no TURN relay in this version.

Current task fallback covers missing capability, setup failure, and synchronous send failure. It does not safely cover a request write accepted by the DataChannel but not yet confirmed by the Agent. The future hardened path requires an Agent receive ACK, the same caller-generated `corr` on both paths, a persisted Worker claim before execution, and bounded Agent/Worker idempotent replay. It must narrow today's generic plugin fast path to `invoke` of task actions and force list/install/uninstall onto WSS-only. Generic peer DATA has the opposite policy: it is direct-only and never falls back through this Worker.

Full steps: [English](../../docs/en/deploy.md) · [中文](../../docs/zh/deploy.md)

Hub tokens are `flt_1` (RSA-2048, bound to `HUB_ORIGIN` in `wrangler.toml`). Agents and stdio MCP authenticate with `Fleet-OAEP`. Remote Streamable HTTP uses `POST /mcp`, returns an opaque `Mcp-Session-Id`, and persists only the session identity plus operator selection inside its isolated `McpDO`. Classic SSE remains at `/mcp/sse`: Bearer is sent on the initial GET, then the server announces a random token-free message URL. Both transports revalidate the current key id on every JSON-RPC message. After deploy, users must issue a new token and run agent 0.2.9+.

### Machine tokens

`/v1/hub_tokens/device` lists (`GET`), derives (`POST {label, expires_in_days, replace_devices}`, website session only) and revokes (`DELETE`, optionally `/<id>`) tokens that may only connect a Sandbox. They are ordinary `flt_1` tokens with their own RSA key, so released agents need no update. The role is stored in `FleetDO`, never in the token.

- `resolveActor` refuses them with `403 DEVICE_TOKEN` unless a route opts in. Only `/v1/device` and `GET /v1/plugin-artifact/*` do. Room runners are control access and need the main token.
- A device id is bound to the key that last connected it. Another live machine token gets `409 DEVICE_BOUND`, unless it was created with that id in `replace_devices` (usable once). The main token can always reclaim an id.
- Resetting the main token revokes all of them. Expired tokens fail every check and their sockets are closed by the `FleetDO` alarm.
- RTC and peer session tickets are signed once per side, each with the key that side holds.

## Generic plugin peer sessions

`/v1/plugin-peer-session/*` is the control plane for direct, ordered plugin-to-plugin sessions. `PeerSessionDO` stores account and endpoint identity, the exact frozen registry protocol, per-endpoint Core nonce hashes, SDP fingerprints, a short-lived signed `plugin_peer` ticket, and a persistent delivery outbox. It never stores or relays plugin DATA.

Creation selects one registry `peer_protocols` entry and supplies `source` and `target` descriptors containing the exact plugin ID, version, action, role, plus at most 8 KiB of canonical opaque action input. The Worker validates `runtime`, `action_specs`, and `peer_protocols` from the build-pinned official registry. Missing or inconsistent declarations fail closed. The opaque input exists only in the initial prepare outbox and is not copied into the session record or ticket.

Each endpoint Core generates a 32-byte session nonce and a fresh round nonce, submits their unpadded base64url encodings to `authorize`, and retains the raw values locally. The DO decodes and hashes them; only the four SHA-256 hashes enter durable state and the ticket. After the DataChannel opens, the endpoint Cores exchange raw nonces directly and verify them against the signed hashes before allowing opaque FLPP DATA.

The DO generates every negotiation `round_id`. State mutation and outbox insertion are one storage transaction; DeviceDO/FleetDO calls happen afterward. A stable `delivery_id`, replay-until-Agent-ACK DeviceDO delivery, replayable tool inbox with `ack_delivery_ids`, and alarm backoff make control delivery at-least-once without turning the Worker into a byte relay. Every lifecycle event is bound to its round; `active` and `complete` are recorded per side and become global only after both endpoints report them. Old-round callbacks, signals, and ticket jobs cannot modify a newer round. See [`docs/PLUGIN_RUNTIME.md`](../../docs/PLUGIN_RUNTIME.md).

```bash
cd packages/fleet-worker
npm install
npx wrangler login
npx wrangler deploy
npx wrangler secret put ADMIN_EMAILS
```

`fleet.ginfo.cc` is deployed by `.github/workflows/deploy-hub.yml`, which bakes `SOURCE_COMMIT=$GITHUB_SHA`. Anyone can `curl https://fleet.ginfo.cc/source` and compare that SHA to this repo. Details: [docs/en/trust.md](../../docs/en/trust.md).

`workers_dev` is off. Bind a custom domain (this repo uses `fleet.ginfo.cc`) or set `workers_dev = true` for a `*.workers.dev` preview. Paste that origin into the agent.

`public/fleet-tool.tgz` is an npm-installable pack of `packages/fleet-tool` for setups that still use a hub token. Do not use this copy once you have keys of your own: whoever runs the hub could change it. The documentation points to the fixed GitHub Release instead. Rebuild it from the repo root with `npm run pack:fleet-tool` after tool changes. Do not rely on SPA fallback for that path — a missing file becomes `index.html`.

## Ops (`/ops`)

Same Worker (`fleet-hub` on `fleet.ginfo.cc`). Not a new Worker or repo.

`GET /ops` is an in-Worker page for usage and last-seen freshness (online/offline, OS / arch / agent version, stale vs recent). It does **not** claim packet loss, congestion, or traffic Mbps. Ban marks a row for abnormal-account identification; it cannot operate machines.

Only a **cookie session** whose email is listed in the `ADMIN_EMAILS` secret can open `/ops` or `/v1/ops/*`. Authorization credentials are ignored by this route, and the page offers no machine controls. This does not restrict the deployer, who can change the Worker's code and storage. Everyone else gets 404 — the page does not exist. Empty / unset secret means no admins (forks stay closed). Comma or whitespace separated; compared case-insensitively. Admins see a muted **Ops** control in the site header (no URL to type); it switches to the ops view, which searches accounts/devices and lists them by most recently active.

```bash
npx wrangler secret put ADMIN_EMAILS
```

Privacy: ops never includes device names, hostnames, or IPs.

Ban copy: 「操作不了你的机子，只是用于异常账号识别」 / “Cannot operate your machines. This is only for identifying abnormal accounts.”

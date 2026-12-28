import assert from 'node:assert/strict';
import { once } from 'node:events';
import { createServer } from 'node:http';
import { resolve } from 'node:path';
import { Readable } from 'node:stream';
import test from 'node:test';
import { createServer as createViteServer } from 'vite';
import { WebSocket } from 'ws';
import { highSecAuthorization, mintTokenV1 } from '../../../packages/fleet-worker/src/tokenv1.mjs';

// Real App modules, migrations, SQL and sockets, as in room.server.test.mjs.
test('App machine tokens connect a Sandbox and nothing else', { timeout: 90000 }, async (t) => {
  let app;
  const server = createServer(async (req, res) => {
    const init = { method: req.method, headers: req.headers };
    if (req.method !== 'GET') { init.body = Readable.toWeb(req); init.duplex = 'half'; }
    const response = await app.handleHubHttp(new Request(url + req.url, init));
    res.writeHead(response.status, Object.fromEntries(response.headers));
    res.end(Buffer.from(await response.arrayBuffer()));
  });
  server.on('upgrade', (req, socket, head) => void app.handleHubUpgrade(req, socket, head));
  server.listen(0, '127.0.0.1'); await once(server, 'listening');
  const url = `http://127.0.0.1:${server.address().port}`;
  const savedEnv = { ...process.env };
  Object.assign(process.env, { DATABASE_URL: '', VITE_AUTH_ENABLED: 'true', BETTER_AUTH_URL: url,
    BETTER_AUTH_SECRET: 'app-device-test-secret-at-least-thirty-two-characters', FLEET_HUB_ORIGIN: url });
  const vite = await createViteServer({ configFile: false, root: resolve('.'), appType: 'custom',
    resolve: { alias: { '@': resolve('src') } }, server: { middlewareMode: true, watch: null, ws: false }, logLevel: 'error' });
  let db;
  const sockets = [];
  let lastRefusal = '';
  t.after(async () => {
    for (const ws of sockets) ws.terminate();
    // Each close still writes "offline". Let those finish before the database goes.
    for (let i = 0; db && i < 100; i++) {
      const [row] = await (await db.getSql())`SELECT count(*)::int AS n FROM devices WHERE status='online'`;
      if (row.n === 0) break;
      await new Promise((r) => setTimeout(r, 20));
    }
    server.closeAllConnections(); await new Promise((r) => server.close(r));
    await vite.close();
    if (db) await (await db.getPglite()).close();
    for (const key of Object.keys(process.env)) if (!(key in savedEnv)) delete process.env[key];
    Object.assign(process.env, savedEnv);
  });
  app = await vite.ssrLoadModule('/src/lib/fleet/v1.server.ts');
  db = await vite.ssrLoadModule('/src/lib/db.ts');
  const tokens = await vite.ssrLoadModule('/src/lib/fleet/device-tokens.server.ts');
  const mcp = await vite.ssrLoadModule('/src/lib/fleet/mcp-sse.server.ts');
  const sql = await db.getSql();
  const user = 'account-a';
  const setMain = async () => {
    const main = await mintTokenV1({ aud: url });
    await sql`DELETE FROM hub_tokens WHERE user_id=${user}`;
    await sql`INSERT INTO hub_tokens (user_id,token_hash,token_prefix,kid,pub,priv,aud) VALUES (${user},${main.hash},${main.prefix},${main.kid},${main.pub},${main.priv},${url})`;
    return main.raw;
  };
  const derive = (body = {}) => tokens.createMachineToken(user, url, body);
  const post = async (token, path, body = {}) => fetch(url + path, { method: 'POST',
    headers: { authorization: await highSecAuthorization(token, url), 'content-type': 'application/json' }, body: JSON.stringify(body) });
  // Resolves to the open socket, or to the refusing HTTP status.
  const connect = async (token, id) => {
    const ws = new WebSocket(url.replace('http:', 'ws:') + '/v1/device', {
      headers: { authorization: await highSecAuthorization(token, url), 'x-device-id': id, 'x-device-name': id } });
    sockets.push(ws);
    return new Promise((done, fail) => {
      ws.once('message', () => done(ws));
      ws.once('unexpected-response', async (_, res) => {
        lastRefusal = Buffer.concat(await res.toArray()).toString(); done(res.statusCode); ws.terminate(); });
      ws.on('error', () => {}); setTimeout(() => fail(new Error('no answer for ' + id)), 5000).unref();
    });
  };
  const closed = async (ws) => (ws.readyState === WebSocket.CLOSED ? [1008] : once(ws, 'close', { signal: AbortSignal.timeout(5000) }));

  await assert.rejects(derive(), /main hub token first/);
  let main = await setMain();
  const nas = await derive({ label: 'nas' });
  const pi = await derive({ label: 'pi' });

  await t.test('control routes and MCP refuse a machine token', async () => {
    for (const path of ['/v1/run', '/v1/type', '/v1/get_computer', '/v1/set_computer_alias', '/v1/desktop_action', '/v1/plugin', '/v1/select_computer', '/v1/unknown']) {
      const response = await post(nas.token, path);
      assert.equal(response.status, 403, path);
      assert.equal((await response.json()).code, 'DEVICE_TOKEN', path);
    }
    assert.equal((await post(nas.token, '/v1/list_computers')).status, 401);
    assert.equal((await post(nas.token, '/v1/room-control')).status, 401);
    await assert.rejects(async () => {
      const operator = await mcp.authenticateHubOperator(new Request(url + '/mcp', { headers: { authorization: 'Bearer ' + nas.token } }));
      const result = await operator.callTool('list_computers', {});
      if (result?.isError || result?.error || result?.ok === false) throw new Error(JSON.stringify(result));
    });
  });

  await t.test('ids are bound, and a machine moves only by explicit choice', async () => {
    const socket = await connect(nas.token, 'nas');
    assert.ok(socket instanceof WebSocket);
    assert.ok(await connect(main, 'mac') instanceof WebSocket);
    assert.equal((await (await post(main, '/v1/list_computers')).json()).computers.length, 2);
    for (const id of ['nas', 'mac']) assert.equal(await connect(pi.token, id), 409, id);
    const refused = async () => (await tokens.listMachineTokens(user)).find((row) => row.id === pi.id).refused;
    assert.equal(await refused(), 'mac', 'the owner can see which machine was refused');
    assert.match(lastRefusal, /DEVICE_BOUND/, 'and the agent receives the reason');
    assert.equal(socket.readyState, WebSocket.OPEN);
    const moved = await derive({ replace_devices: ['mac'] });
    assert.ok(await connect(moved.token, 'mac') instanceof WebSocket);
    assert.ok(await connect(main, 'mac') instanceof WebSocket, 'the main token takes it back');
    assert.equal(await connect(moved.token, 'mac'), 409, 'the permission is used up');
  });

  await t.test('revoking disconnects only that key and frees its id', async () => {
    const other = await connect(pi.token, 'pi');
    assert.equal((await tokens.listMachineTokens(user)).find((row) => row.id === pi.id).refused, '');
    const socket = await connect(nas.token, 'nas');
    const gone = closed(socket);
    assert.deepEqual(await tokens.revokeMachineTokens(user, nas.id), { revoked: 1 });
    assert.equal((await gone)[0], 1008);
    assert.equal(other.readyState, WebSocket.OPEN);
    await assert.rejects(highSecAuthorization(nas.token, url), /HIGH_SEC/);
    assert.ok(await connect((await derive()).token, 'nas') instanceof WebSocket);
  });

  await t.test('expiry ends a live connection at the next heartbeat', async () => {
    const short = await derive({ expires_in_days: 30 });
    const socket = await connect(short.token, 'short');
    await sql`UPDATE hub_device_tokens SET expires_at = now() - interval '1 second' WHERE kid=${short.id}`;
    const gone = closed(socket);
    socket.send(JSON.stringify({ v: 1, type: 'heartbeat', body: {} }));
    assert.equal((await gone)[0], 1008);
    await assert.rejects(highSecAuthorization(short.token, url), /HIGH_SEC/);
    assert.equal((await tokens.listMachineTokens(user)).some((row) => row.id === short.id), false);
  });

  await t.test('a new main key kills every machine token', async () => {
    main = await setMain();
    await assert.rejects(highSecAuthorization(pi.token, url), /HIGH_SEC/);
    assert.deepEqual(await tokens.listMachineTokens(user), []);
    assert.ok(await connect((await derive()).token, 'pi') instanceof WebSocket);
  });
});

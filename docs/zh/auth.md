# 登录

产品登录一直是 **Google / X**。邮箱密码不是新设计，是把站点绑到 `fleet.ginfo.cc` Worker 时的临时方案，不要再当主路径。

## 两套环境，不要混

| 环境 | 怎么登 | 回调 |
|---|---|---|
| 本地 / Grok 预览 `*.grok-sandbox.com` | TanStack + Better Auth，经 **Grok broker**（`auth.grok.me`）转 Google/X | 预览 client 只允许 `*.grok-sandbox.com` |
| 生产 `https://fleet.ginfo.cc` | 同一套按钮，Worker 走 **原生 Google / X OAuth** | 见下 |

Grok 预览 client **不能**用在 `fleet.ginfo.cc`。redirect_uri 对不上，broker 会拒。不要把 `PREVIEW_CLIENT_ID` 配到生产域名。

## 生产必须配的 secret

在 `packages/fleet-worker`：

```bash
npx wrangler secret put GOOGLE_CLIENT_ID
npx wrangler secret put GOOGLE_CLIENT_SECRET
npx wrangler secret put X_CLIENT_ID
npx wrangler secret put X_CLIENT_SECRET
```

Google Cloud 里建 Web 应用，授权重定向 URI：

```
https://fleet.ginfo.cc/v1/auth/callback/google
```

X 开发者门户 OAuth 2.0，callback：

```
https://fleet.ginfo.cc/v1/auth/callback/x
```

未配置时按钮会打开明确错误页。不要再加邮箱密码登录。`/v1/register` 和 `/v1/login` 已关闭。

Google 必须返回已验证邮箱（`verified_email: true`）。X 账号按用户 id 绑定（`{id}@x.oauth.fleet`），改用户名不会换号。

## 高安全 Hub token（`flt_1`）

设置页为每个账号生成一对 RSA-2048 密钥。复制出来的字符串是 `flt_1.<payload>.<sig>`：里面装着公钥和一份 secret，并且绑定 `HUB_ORIGIN`（`https://fleet.ginfo.cc`），不绑 HTTP Host。

Agent 和本地 stdio MCP 不会把整串原样当 `Authorization: Bearer` 发出去。它们会：

1. `GET /v1/challenge?kid=…` — 中枢用对应私钥对 nonce 做 PSS 签名。
2. 用 token 里的公钥 OAEP 封装 `{sec, nonce}`。
3. 在 WSS `/v1/device` 和每次操作 HTTPS 上发送 `Authorization: Fleet-OAEP <kid>.<wrap>`。

远程 MCP 是明确的 Bearer 例外。推荐的 Streamable HTTP 入口是 `POST /mcp`：初始化请求携带 `Authorization: Bearer <token>`，响应通过 `Mcp-Session-Id` 返回随机会话标识，后续 JSON-RPC 仍发送到同一个 `/mcp`。经典 SSE 继续保留在 `/mcp/sse`：首次 GET 携带 Bearer，Worker 随后公布随机的 `/mcp/sse?sessionId=…` 消息端点。两种传输都不会把 token 放进 URL，而且每条 JSON-RPC 消息都会重新检查账号当前的 key id，所以重置 token 后下一次调用立即失效。

重置 token 会删掉旧密钥，并断开该账号下所有设备的 WebSocket（`1008 token reset`）。旧的 `flt_` hex Bearer 会被拒绝，报 `HIGH_SEC` 错误（英文）：请升级 Agent / MCP 客户端，再重新签发 token。

`HUB_ORIGIN` 写在 `packages/fleet-worker/wrangler.toml` 的 `[vars]`。公网 Worker 没有跨账号共享的机器控制凭据：OAEP 与 MCP 身份始终解析到单一账号，网页登录 cookie 也只属于同一账号。这不包括中枢的运营者，见下文。

可选的 `ADMIN_EMAILS` 只允许匹配邮箱的 cookie 会话打开同一 Worker 的 `/ops`。空 = 没有管理员。页面本身不提供机器控制功能，Authorization 头也不能获得 Ops 权限。中枢仍在信任范围内。它保存着账号的签名私钥，设备也不会验证一条指令是不是用户本人签发的。能修改线上程序或数据库的人，可以向设为自动执行的设备下发指令。

```bash
npx wrangler secret put ADMIN_EMAILS
```

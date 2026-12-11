# NEXT

**新会话从这里开始。** 本文件记录已核实的环境事实、待决策项、以及 M1 的具体开工步骤。
开场白（可直接粘贴）在 [OPENING.md](OPENING.md)。

规划文档在同目录，从 [PLAN.md](PLAN.md) 读起。

## 1. 已核实的环境事实（2026-12-09 实测）

### 1.1 Gemini 网页端入口 ✅

账号上**存在**自定义 MCP 应用入口：设置 → Gemini Apps Developer Mode → 选择应用 → **+ 新建** → "连接到 MCP 服务器"对话框，填 `https://<域名>/mcp`。

对话框有"其他设置"可展开，填 OAuth Client ID / Secret（仅在不做动态客户端注册时需要）。

### 1.2 工具链 ✅

| 项 | 版本 |
|---|---|
| Go | 1.27.4 windows/amd64 |
| Node | v26.12.1 |
| npm / pnpm | 11.20.0 / 12.25.1 |
| Git 身份 | `guohongxing <guohongxing@maisuitx.com>` |

### 1.3 cloudflared ✅

- 隧道以**计划任务**方式运行（不是 Windows 服务）：任务名 `cloudflared-digital-market-dev`，SYSTEM 身份，开机启动，正在运行。
- 二进制：`C:\ProgramData\MSI\cloudflared\cloudflared.exe`
- 配置：`C:\ProgramData\MSI\cloudflared\config.yml`
- 隧道 ID（从 token 解出）：`01668874-de24-43fe-a2a0-05505255947a`
- 现有 ingress（**不要动这两条**）：

  ```yaml
  ingress:
    - hostname: dev-api.zzkaho.com
      service: http://localhost:8080
    - hostname: dev.zzkaho.com
      service: http://localhost:3000
    - service: http_status:404
  ```

- token 模式 + 本地 config.yml 的 ingress 是生效的：两个现有域名返回 502（请求到达本地 origin，只是 8080/3000 没起），而非 404 或 530。
- 端口占用：8080、3000 已被占用。**20130 空闲**（已确认），用 `-port 20130`。
- **本机没有 `~/.cloudflared/cert.pem`**：隧道是纯 token 模式，没有 origin cert 登录。所以 `cloudflared tunnel route dns` 用不了。**但有 Cloudflare API token**（见 §1.3.3），DNS 记录已用 API 建好，不需要去面板。
- 注意本机 DNS 被 sing-box TUN 接管（`dev-api.zzkaho.com` 解析到 `198.18.13.59` 这类 fake IP）。**排查域名问题一律用 DoH**，例如：
  ```bash
  curl -sS -H 'accept: application/dns-json' \
    'https://cloudflare-dns.com/dns-query?name=bridge.zzkaho.cloud&type=A' | jq
  ```
  否则 `curl` / `nslookup` 的结果不可信。

### 1.3.1 域名（已确认）

- **本项目用 `bridge.zzkaho.cloud`。** `.com` 留给标准业务，其他业务统一用 `.cloud`。
- `zzkaho.cloud` 与 `zzkaho.com` 在同一个 Cloudflare 账号（NS 都是 `everton.ns.cloudflare.com` / `hadlee.ns.cloudflare.com`）。
- `bridge.zzkaho.cloud` **DNS 记录已建好**（2026-12-09，用 API token 创建），指向本机隧道 `01668874-…`，代理已开启，DoH 验证已生效。

### 1.3.2 接入步骤（✅ 全部完成）

**第 1 步：DNS 记录 ✅**

| 类型 | 名称 | 目标 | 代理 | 记录 ID |
|---|---|---|---|---|
| CNAME | `bridge` | `01668874-de24-43fe-a2a0-05505255947a.cfargotunnel.com` | 已启用 | `325fe1dce4233e218f5c7ce9e0a77732` |

DoH 验证通过：解析到 Cloudflare 边缘 IP `104.21.77.81` / `172.67.205.159`。

**第 2 步：ingress 规则 ✅**

`C:\ProgramData\MSI\cloudflared\config.yml` 里已经有这条规则（排在两条 dev 规则**之前**、兜底 404 之前，
当前实际内容）：

```yaml
ingress:
  - hostname: bridge.zzkaho.cloud
    service: http://localhost:20130
  - hostname: dev-api.zzkaho.com
    service: http://localhost:8080
  - hostname: dev.zzkaho.com
    service: http://localhost:3000
  - service: http_status:404
```

**第 3 步：重启隧道 ✅**（计划任务 `cloudflared-digital-market-dev` 在跑，状态 Running）

**第 4 步：验证 ✅**（2026-12-09 实测）

- DNS（DoH）：`Status: 0`，解析到 Cloudflare 边缘 IP。
- `curl https://bridge.zzkaho.cloud/`：桥接器未起时返回 **502**（规则已生效，请求到了 localhost:20130）；
  桥接器以 `-origin https://bridge.zzkaho.cloud` 起来后，`/.well-known/*` 返回 200 JSON，
  `/api/*` 与面板返回 401，`POST /mcp` 无令牌返回 401 + `WWW-Authenticate`。

> 之前文档写的是「ingress 与重启隧道仍待手动完成」，实测已全部到位，无需再操作。
> 若日后要改这条规则，仍需管理员权限并 `Restart-ScheduledTask`（会短暂影响两个 dev 站点）。

### 1.3.3 Cloudflare API token ✅ 可用

环境变量 `CF_API_TOKEN`（53 字符，`cfut…` 前缀）。2026-12-09 实测：

| 项 | 结果 |
|---|---|
| `/user/tokens/verify` | `success: true`，`status: active`，**无过期时间** |
| 账号 | 1 个：`arisu`（`24141d39da42f743412079bc08064d9f`，与隧道 token 的 `a` 字段一致） |
| zones | 2 个：`zzkaho.cloud`（`f18ebf72bfee48cccb3e4a5a6015ce15`）、`zzkaho.com`（`e5f0e48fe8f0427e5ec1ce026de3e004`） |
| DNS 读 | ✅ 可用 |
| DNS 写 | ✅ 可用（已成功创建 `bridge` 记录） |
| tunnel 读 | ✅ 可用（`GET .../cfd_tunnel` 返回 2 条） |
| tunnel 配置写 | 探测返回配置校验错误（1056）而非鉴权错误，**有**权限 |
| 读 token 自身 policy | ❌ `9109 Unauthorized`（需要 `User Details:Read`，不影响使用） |

账号下的隧道：

| ID | 名称 | 状态 |
|---|---|---|
| `01668874-de24-43fe-a2a0-05505255947a` | `digital-market-dev` | healthy，4 连接（**本机这条**） |
| `75398fba-384c-4c64-b1cf-586395742ecc` | `zzkaho-main` | healthy，4 连接（`dav` / `gw` / `sub` / `xray`.zzkaho.cloud 用的） |

**不要用 API 改隧道配置。** 本机这条隧道用的是**本地 `config.yml` 的 ingress**（证据：现有两个域名返回 502 说明请求到了 localhost:8080/3000；API 读远端配置超时）。API 写入的远端配置不会生效，只会造成混淆。隧道只改 `config.yml`。

常用命令（DNS 排查/管理）：

```bash
ZID=f18ebf72bfee48cccb3e4a5a6015ce15
# 查记录
curl -sS -H "Authorization: Bearer $CF_API_TOKEN" \
  "https://api.cloudflare.com/client/v4/zones/$ZID/dns_records?name=bridge.zzkaho.cloud" | jq
# 删记录（回滚用）
curl -sS -X DELETE -H "Authorization: Bearer $CF_API_TOKEN" \
  "https://api.cloudflare.com/client/v4/zones/$ZID/dns_records/325fe1dce4233e218f5c7ce9e0a77732" | jq
```

> `CF_API_TOKEN` 只在当前 shell 会话的环境变量里（不在 Windows 用户级/系统级环境变量中）。新会话若需要用它，得先确认变量还在。

### 1.4 go-sdk ✅

- 最新版本 **v1.9.1**（2026-12-07）。
- `auth` 包只有 `RequireBearerToken`（bearer 校验中间件）、`ProtectedResourceMetadataHandler`、`TokenInfo`、`ErrInvalidToken` / `ErrForbidden` / `ErrOAuth`。**授权服务器要自己写。**
- `oauthex` 包提供 `AuthServerMeta`（含 `CodeChallengeMethodsSupported`）、`ClientRegistrationMetadata`、`ClientRegistrationResponse`、`ProtectedResourceMetadata`、`MatchesResource`。
- `ToolAnnotations`：`ReadOnlyHint bool`，`DestructiveHint *bool`，`OpenWorldHint *bool`，`IdempotentHint bool`，`Title string`。
- 工具处理器里取令牌信息：`req.Extra.TokenInfo`（`RequestExtra.TokenInfo *auth.TokenInfo`，`UserID` 字段放连接 ID）。
- `StreamableHTTPOptions`：`Stateless`、`JSONResponse`、`DisableLocalhostProtection`、`CrossOriginProtection`、`SessionTimeout`、`EventStore`。
- `ServerOptions`：`Instructions`、`SupportedProtocolVersions`、`HasTools` 等。

### 1.5 平台硬约束（已核实，务必遵守）

| 约束 | 值 |
|---|---|
| MCP 协议版本上限 | `2025-11-25`（更新版本不支持） |
| 传输 | 仅 Streamable HTTP，单端点 POST；不支持旧 HTTP+SSE |
| GET 流 | 返回 `405 Method Not Allowed` 是官方支持的做法 |
| `structuredContent` | **不支持**，结构化结果手工序列化进 `TextContent` |
| 发现顺序 | `/.well-known/oauth-authorization-server` → `/.well-known/openid-configuration`，**第一个有响应的就算数，包括错误响应** |
| `registration_endpoint` | **必须提供**（平台依赖 DCR），否则只能手填 client id/secret |
| `response_types_supported` | 必须含 `"code"`（平台自动检查） |
| refresh token | **不能轮换**：刷新时原样返回同一个 token 并延长有效期 |
| redirect URI 白名单 | `https://oauth-redirect{,-sandbox,-test}.googleusercontent.com/{r,a}/*` |
| Cloudflare 524 | 默认读超时 **125 秒** → 工具调用前台预算 ≤ 45 秒 |

### 1.6 Antigravity 定制发现（已核实）

- 工作区：`.agents/` 目录 + `AGENTS.md` + `GEMINI.md`，检查工作区文件夹及到仓库根的每级父目录。
- `.agents/` 内只扫一层：`rules/*.md`、`AGENTS.md`、`GEMINI.md`、`skills/<name>/SKILL.md`、`agents/<name>.md`、`mcp_config.json`、`hooks.json`。
- **`.agents/handoff.md` 不会被自动加载** → 交接文件由工具显式读写，"何时该写"写进项目根 `AGENTS.md`。
- 规则每轮对话前重新读取，新增/修改下一条消息即生效，无需重启。

详见 [HANDOFF.md](HANDOFF.md)。

## 2. 待决策项（开工前确认）

| # | 问题 | 建议 | 状态 |
|---|---|---|---|
| 1 | 公网域名用哪个？ | **`bridge.zzkaho.cloud`**（已定）。`.com` 留给标准业务。接入步骤见 §1.3.2。 | ✅ 已定 |
| 2 | 面板是否只允许本机访问？ | 是。`/api/*` 与面板 HTML 仅接受真实来源为 loopback 的请求；其余一律 401。注意 cloudflared 回连时 `RemoteAddr` 恒为 `127.0.0.1`，必须解析 `CF-Connecting-IP` / `X-Forwarded-For` 才能判断真实来源，见 [SECURITY.md](SECURITY.md) §2.1。 | ✅ 已定 |
| 3 | 审批通知方式 | 面板 SSE + 系统通知（`gen2brain/beeep`）。不做浏览器扩展。 | ✅ 已定 |
| 4 | 命令执行是否启用 | M4 再做，M1–M3 不碰。授权预设里 `command` 最高到 `ask`，`push` 最高到 `ask`，任何预设都不自动 `allow`。 | ✅ 已定 |
| 5 | 交接文件路径 | `<工作区>/.agents/handoff.md`，工具显式读写 + 项目根 `AGENTS.md` 规则触发。 | ✅ 已定 |
| 6 | 状态目录 | `~/.cyrene-bridge/`（Windows 即 `%USERPROFILE%\.cyrene-bridge\`）。不要同步到云盘。 | ✅ 已定 |
| 7 | 配对是否需要"窗口" | 是。配对窗口默认关闭，需在面板手动打开 10 分钟。窗口关闭时 `/oauth/authorize` 不创建任何记录——这样"知道域名"这一条件彻底失效。 | ✅ 已定 |
| 8 | 新连接的初始权限 | 零权限。策略按 `(connection_id, workspace_id)` 存，缺行 = 全部 deny。批准配对只给连接身份，工作区权限逐个显式授予。 | ✅ 已定 |
| 9 | 是否启用 DCR 注册令牌（`-dcr-token`） | 先不启用（Gemini 是否支持带 `initial_access_token` 的 DCR 未核实）。M1 实测后再决定；配对窗口已足够。 | ⬜ M1 后定 |

**决策 1 已定，§1.3.2 的三步也全部完成**（DNS 记录 + ingress 规则 + 重启隧道），公网链路已验证可用。
后续改动隧道配置仍由用户决定时机。

## 3. M1 开工步骤

目标：Gemini 网页端能连上 `/mcp`，跑通 `initialize` → `tools/list` → `tools/call`（一个只读工具）。这是风险最高的里程碑，先做。

### 步骤

1. **域名接入**：✅ 已完成（见 §1.3.2），无需再操作。
2. **初始化 Go 模块**
   ```bash
   cd C:\Code\cyrene-bridge
   go mod init github.com/arisvia/cyrene-bridge
   go get github.com/modelcontextprotocol/go-sdk@v1.9.1
   go get modernc.org/sqlite
   go get github.com/gen2brain/beeep
   ```
   go-sdk 的 `go.mod` 要求 Go 1.26，本机 1.27.4 满足。
3. **搭骨架**（按 [DATA.md](DATA.md) §1 的目录布局）
   - `internal/config`：`DATA.md` §2 的 flag 表。
   - `internal/store`：SQLite 迁移（`DATA.md` §3 的表）。
   - `cmd/bridge/main.go`：配置 → 数据库 → HTTP server → 优雅停机。
4. **写 `/mcp`**（[PROTOCOL.md](PROTOCOL.md) §1–§2）
   - `mcp.NewServer` + `SupportedProtocolVersions: []string{"2025-11-25", "2025-06-18", "2025-03-26"}`。
   - `mcp.NewStreamableHTTPHandler(..., &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, DisableLocalhostProtection: true})`。
   - Host 白名单中间件（允许 `-origin` 配置的 host、`127.0.0.1:port`、`localhost:port`、`[::1]:port`）。
   - 用 `mcp.AddTool` 注册一个 `workspace_status`（先返回硬编码 JSON）。
   - 处理器返回 `*mcp.CallToolResult`，Content 里一个 `*mcp.TextContent`（JSON 字符串）。**不要**让泛型 `Out` 生成 `outputSchema` / `structuredContent`。
5. **写 OAuth 授权服务器**（[PROTOCOL.md](PROTOCOL.md) §3–§4）
   - `GET /.well-known/oauth-authorization-server` 与 `GET /.well-known/openid-configuration`：都返回 200 + 同一份 JSON。**必须显式注册，绝不能落到兜底路由。**
   - `GET /.well-known/oauth-protected-resource`（及 `/mcp` 变体）：可用 `auth.ProtectedResourceMetadataHandler`。
   - `POST /oauth/register`：DCR，校验 redirect URI 白名单；按真实 IP 限速。**不要**把它当安全边界（无 client secret）。
   - `GET /oauth/authorize`：**先查配对窗口**（默认关闭 → 返回提示页，不创建记录）；窗口内才校验参数、限速、生成配对码与 `pairing_requests` 记录。等待页只显示配对码，`no-store`、严格 CSP、`X-Frame-Options: DENY`、4 秒自动刷新。
   - `POST /oauth/token`：`authorization_code`（PKCE S256 校验、code 原子删除防重放）与 `refresh_token`（**原样返回同一 refresh token**）。
   - `POST /oauth/revoke`。
   - `/mcp` 外层包 `auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{Scopes: []string{"bridge"}, ResourceMetadataURL: ...})`。
   - 令牌与配对码**只存 SHA-256 哈希**。
6. **最小面板**：一个 HTML 页 + 三条 API
   - `GET /api/status`：服务状态、配对窗口状态、连接列表、待配对列表（含 `client_name` / `client_ip` / `redirect_uri`）。
   - `POST /api/pairing/open` 与 `POST /api/pairing/close`：开关配对窗口。
   - `POST /api/pairing/approve`：批准配对码。**批准后不写任何 `policies` 行**——新连接零权限。
   - `POST /api/policies/grant`：显式授予某个 `(connection_id, workspace_id)` 权限（写 `policies` 行 + `granted_at`）。
   - 面板鉴权：真实来源为 loopback 免登录；其余一律 401（M1 阶段不开放远程面板）。判断逻辑见 [SECURITY.md](SECURITY.md) §2.1。
7. **写自测脚本** `scripts/m1-selftest.mjs`（或 Go 测试）
   - `GET /.well-known/oauth-authorization-server` → 200 且含必需字段。
   - `POST /oauth/register` → 拿到 `client_id`。
   - `POST /api/pairing/open` → `GET /oauth/authorize?...` → 拿到配对码 → `POST /api/pairing/approve` → 再 GET 拿到 `code`。
   - **窗口关闭时** `GET /oauth/authorize` → 返回提示页且 `oauth_pending` 表无新增行。
   - `POST /oauth/token`（code + verifier）→ 拿到 token。
   - `POST /mcp`：`initialize` → `tools/list` → `tools/call`，全部 200。
   - **未授权工作区时** `tools/call` → 明确拒绝（策略查不到行 = deny），不是成功。
   - `POST /oauth/token`（refresh）→ access 换新，**refresh 不变**。
   - 不带 token 的 `POST /mcp` → 401 且带 `WWW-Authenticate`。
   - 错误 `Host` 头 → 421/403。
   - 连续刷 `/oauth/authorize` → 429（限速生效）。
8. **本地验证**
   - `npx @modelcontextprotocol/inspector` 连 `http://127.0.0.1:20130/mcp`（Inspector 的 OAuth 流程也能顺带验证）。
   - 跑自测脚本，全绿。
9. **公网验证**（需先完成第 1 步）
   - 桥接器以 `-origin https://bridge.zzkaho.cloud` 启动。
   - `curl https://bridge.zzkaho.cloud/.well-known/oauth-authorization-server` → 200 JSON。
   - Gemini Developer Mode → + 新建 → 填 `https://bridge.zzkaho.cloud/mcp` → 连接（"其他设置"里的 Client ID / Secret **留空**，见 PROTOCOL.md §4.1）。
   - 连接时**先在面板打开配对窗口**，否则会看到"当前不接受新连接"的提示页。
   - 批准配对后，"Available actions" 里出现工具；Tool Schemas 页显示 Read-only 徽章。
   - 在面板里显式授予该工作区 `read` 权限，再发一条 `@应用名 看下工作区状态`，Event Log 里 `tools/call` 返回 200。
   - 授权前先试一次：`tools/call` 应被明确拒绝（零权限起步）。

### M1 验收清单

本地（`http://127.0.0.1:20130`）与公网（`https://bridge.zzkaho.cloud`，走真实 cloudflared 链路）都跑过
`scripts/m1-selftest.mjs`，分别 81 / 84 项全绿；Inspector 2.18.0 三个方法全部通过。

- [x] well-known 两个 URL 都返回 200 JSON（不落到兜底路由）
- [x] `registration_endpoint` 存在且 DCR 可用
- [x] **配对窗口关闭时 `/oauth/authorize` 不创建 pending 记录**
- [x] **批准配对后不写任何 `policies` 行；未授权工作区调用被拒**
- [x] `/oauth/authorize` 限速生效（连续刷返回 429）
- [x] 配对等待页只显示配对码，无版本 / 主机 / 工作区信息
- [x] 不带 token 的 `/mcp` 返回 401 + `WWW-Authenticate`
- [x] 错误 Host 头被拒（421）
- [x] 协议版本协商在 `2025-11-25`（Inspector 与自测均可见）
- [x] `GET /mcp` 返回 405
- [x] refresh 后 refresh token 不变
- [x] 令牌与配对码在库里只有哈希（自测第 11b 节直接读库断言）
- [x] 自测脚本全绿（作为后续版本的回归基线）
- [ ] Gemini 网页端能列工具并在显式授权后成功调用一次（**待用户实操**，见下）

### 留给用户的一步：Gemini 网页端实连

服务端已就绪，剩下只能在 Gemini 网页端里做：

1. 桥接器以生产配置常驻（面板密码见下一步）：
   ```powershell
   cd C:\Code\cyrene-bridge
   go build -o cyrene-bridge.exe ./cmd/bridge
   .\cyrene-bridge.exe -origin https://bridge.zzkaho.cloud
   ```
   首次启动会在状态目录生成 `panel.password`，启动日志会打印它的完整路径；也可以用 `-password <密码>` 指定。
2. 打开 <http://127.0.0.1:20130/> 面板，用上一步的密码**登录**，点「允许新连接配对」。
3. Gemini → 设置 → Gemini Apps Developer Mode → 选择应用 → **+ 新建** → 填 `https://bridge.zzkaho.cloud/mcp`，
   「其他设置」里的 Client ID / Secret **留空**。
4. 浏览器出现等待页并显示配对码 → 把配对码粘到面板里批准。
5. 先在 Gemini 里试一次调用，应被明确拒绝（零权限起步）；在面板把该连接对某个工作区的 `read` 改为 `allow`，
   再发一条 `@应用名 看下工作区状态`，Event Log 里 `tools/call` 应返回 200。

### M1 之后做了什么（独立审查与修复）

M1 实现完成后做了两轮独立代码审查（安全 + 正确性），修掉的问题与对应验证见
[docs/REVIEW.md](REVIEW.md)。其中最要紧的一条：**面板原本只检查"请求来自本机"，没有任何鉴权**，
本机任意进程（以及配合 Host 不校验时的任意恶意网页）都能直接授予工作区读权限。现在面板要求
密码登录会话 + 写操作 CSRF 令牌 + 精确同源 Origin，Host 白名单也提升为全局中间件。

### M1 之后的待办（截至 M5 的现状）

- 面板仍是内嵌单文件 HTML（`internal/panel/html.go`），**没有**换成 SolidJS + Vite。
  换成前端框架时要移除 CSP 里的 `'unsafe-inline'`。当前规模下内嵌单文件够用，未做。
- 面板密码会话已实现（Argon2id + HMAC cookie + CSRF）。放开远程面板前还需要 HTTPS 下的 `Secure` cookie
  与登录审计。
- 决策 9（`-dcr-token`）仍未定：M1 实测不需要它也能走通 DCR，保持关闭。
- `ListConnections` 的 `first_seen` / `last_seen` 语义仍不准（由 `expires_at` 反推，refresh 延长后失真）。
- 令牌签发（access + refresh）应合并为单事务；`client_secret_post` 分支缺少测试。
- **M5 之后**：`write_handoff` 与 `read_handoff` 之外没有 `delete_handoff`；交接说明只能被整体替换，
  不能按小节改。

### 全部里程碑之后的状态

M1–M5 均已实现并通过两轮独立审查。自测 396 项全绿、`go test -race` 全绿。
**唯一剩下的用户侧动作是 Gemini 网页端实连**（见上文「留给用户的一步」）。
## 4. 给新会话的提示

- 本项目与 `C:\Code\cyrene-gateway` **无关**，不要去改网关。
- 先读 [PLAN.md](PLAN.md)（目标与边界）、[PROTOCOL.md](PROTOCOL.md)（协议硬约束与 OAuth 设计）、[DATA.md](DATA.md)（目录与 schema）。
- 写代码前先跑一次 `go doc` 确认 go-sdk v1.9.1 的实际签名——文档可能与实现有出入，以本地 `go doc` 为准：
  ```bash
  go doc github.com/modelcontextprotocol/go-sdk/mcp.StreamableHTTPOptions
  go doc github.com/modelcontextprotocol/go-sdk/mcp.ServerOptions
  go doc github.com/modelcontextprotocol/go-sdk/auth.RequireBearerToken
  go doc github.com/modelcontextprotocol/go-sdk/oauthex.AuthServerMeta
  ```
- 每完成一步就更新本文件的验收清单。
- 遇到与文档不符的平台行为，记到 [PROTOCOL.md](PROTOCOL.md) §7 的坑位清单里。

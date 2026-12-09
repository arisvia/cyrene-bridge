# NEXT

**新会话从这里开始。** 本文件记录已核实的环境事实、待决策项、以及 M1 的具体开工步骤。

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
- 现有 ingress（**不要动**）：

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
| 1 | 公网域名用哪个？ | 新增子域 `bridge.zzkaho.com`，在 Cloudflare DNS 加一条 CNAME 指向 `<隧道ID>.cfargotunnel.com`，并在 `config.yml` ingress 加规则（放在兜底 404 之前）。**改 config.yml 需要重启计划任务**（`Restart-ScheduledTask`），会短暂影响 dev-api / dev。 | ⬜ 待确认 |
| 2 | 面板是否只允许本机访问？ | 是。`/api/*` 与面板 HTML 仅接受真实来源为 loopback 的请求；其余一律 401。注意 cloudflared 回连时 `RemoteAddr` 恒为 `127.0.0.1`，必须解析 `CF-Connecting-IP` / `X-Forwarded-For` 才能判断真实来源，见 [SECURITY.md](SECURITY.md) §2.1。 | ✅ 已定 |
| 3 | 审批通知方式 | 面板 SSE + 系统通知（`gen2brain/beeep`）。不做浏览器扩展。 | ✅ 已定 |
| 4 | 命令执行是否启用 | M4 再做，M1–M3 不碰。授权预设里 `command` 最高到 `ask`，`push` 最高到 `ask`，任何预设都不自动 `allow`。 | ✅ 已定 |
| 5 | 交接文件路径 | `<工作区>/.agents/handoff.md`，工具显式读写 + 项目根 `AGENTS.md` 规则触发。 | ✅ 已定 |
| 6 | 状态目录 | `~/.cyrene-bridge/`（Windows 即 `%USERPROFILE%\.cyrene-bridge\`）。不要同步到云盘。 | ✅ 已定 |
| 7 | 配对是否需要"窗口" | 是。配对窗口默认关闭，需在面板手动打开 10 分钟。窗口关闭时 `/oauth/authorize` 不创建任何记录——这样"知道域名"这一条件彻底失效。 | ✅ 已定 |
| 8 | 新连接的初始权限 | 零权限。策略按 `(connection_id, workspace_id)` 存，缺行 = 全部 deny。批准配对只给连接身份，工作区权限逐个显式授予。 | ✅ 已定 |
| 9 | 是否启用 DCR 注册令牌（`-dcr-token`） | 先不启用（Gemini 是否支持带 `initial_access_token` 的 DCR 未核实）。M1 实测后再决定；配对窗口已足够。 | ⬜ M1 后定 |

**决策 1 是唯一的阻塞项**：M1 需要一个稳定的公网 HTTPS origin 来验证 OAuth 流程（`issuer`、`resource`、redirect 白名单、Host 白名单都以它为准）。若暂时不想动现有隧道，可以先用 cloudflared 的 Quick Tunnel（`cloudflared tunnel --url http://127.0.0.1:20130`）拿到临时 `*.trycloudflare.com` 域名做 M1 验证，URL 每次重启都会变，只适合打通链路。

## 3. M1 开工步骤

目标：Gemini 网页端能连上 `/mcp`，跑通 `initialize` → `tools/list` → `tools/call`（一个只读工具）。这是风险最高的里程碑，先做。

### 步骤

1. **确认决策 1**（域名），或决定先用 Quick Tunnel。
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
9. **公网验证**
   - 起隧道（现有隧道加 ingress，或 Quick Tunnel）。
   - `curl https://<域名>/.well-known/oauth-authorization-server` → 200 JSON。
   - Gemini Developer Mode → + 新建 → 填 `https://<域名>/mcp` → 连接。
   - 连接时**先在面板打开配对窗口**，否则会看到"当前不接受新连接"的提示页。
   - 批准配对后，"Available actions" 里出现工具；Tool Schemas 页显示 Read-only 徽章。
   - 在面板里显式授予该工作区 `read` 权限，再发一条 `@应用名 看下工作区状态`，Event Log 里 `tools/call` 返回 200。
   - 授权前先试一次：`tools/call` 应被明确拒绝（零权限起步）。

### M1 验收清单

- [ ] well-known 两个 URL 都返回 200 JSON（不落到兜底路由）
- [ ] `registration_endpoint` 存在且 DCR 可用
- [ ] **配对窗口关闭时 `/oauth/authorize` 不创建 pending 记录**
- [ ] **批准配对后不写任何 `policies` 行；未授权工作区调用被拒**
- [ ] `/oauth/authorize` 限速生效（连续刷返回 429）
- [ ] 配对等待页只显示配对码，无版本 / 主机 / 工作区信息
- [ ] 不带 token 的 `/mcp` 返回 401 + `WWW-Authenticate`
- [ ] 错误 Host 头被拒
- [ ] 协议版本协商在 `2025-11-25`（Inspector 的 Event Log 可见）
- [ ] `GET /mcp` 返回 405
- [ ] refresh 后 refresh token 不变
- [ ] 令牌与配对码在库里只有哈希
- [ ] Gemini 网页端能列工具并在显式授权后成功调用一次
- [ ] 自测脚本全绿（作为后续版本的回归基线）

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

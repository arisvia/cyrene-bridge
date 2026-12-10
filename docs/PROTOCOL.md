# PROTOCOL

Gemini 侧（Connected Apps 平台）的硬约束，以及本项目的 OAuth 授权服务器设计。
来源：[OAuth 2.1 实现指南](https://developers.google.com/connected-apps/mcp/oauth)、[MCP 集成标准](https://developers.google.com/connected-apps/mcp/server-optimization)、[Developer Mode](https://developers.google.com/connected-apps/mcp/dev-mode)。

## 1. 协议版本与传输

| 项 | 要求 |
|---|---|
| MCP 协议版本 | 平台支持到 **`2025-11-25`**，更新版本不支持。 |
| 传输 | 仅 Streamable HTTP（`2025-03-26` 及以上）。**不支持** 旧的 HTTP+SSE 双端点传输。 |
| 端点 | 单一 URL（`https://<域名>/mcp`），所有 JSON-RPC（`initialize` / `tools/list` / `tools/call`）走标准 `POST`。 |
| 响应类型 | 出站请求带 `Accept: application/json, text/event-stream`，可返回 JSON 或在 POST 响应体里用 `text/event-stream` 流式返回。 |
| GET 流 | 客户端可能尝试可选的 `GET` 流。若服务端无状态或只做请求-响应，**返回 `405 Method Not Allowed` 是官方支持的做法**。 |
| `structuredContent` | **尚不支持**。结构化数据必须手工 JSON 序列化后放进 `TextContent`。 |

### go-sdk 配置

```go
server := mcp.NewServer(&mcp.Implementation{Name: "cyrene-bridge", Version: version}, &mcp.ServerOptions{
    Instructions:            instructions,
    SupportedProtocolVersions: []string{"2025-11-25", "2025-06-18", "2025-03-26"},
    // 不要包含 "2026-07-28"：平台不支持，且该版本强制要求 Stateless。
})

handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
    Stateless:                    true,  // 不读不写 Mcp-Session-Id，每个请求一个临时会话
    JSONResponse:                 true,  // 返回 application/json，而非 text/event-stream
    DisableLocalhostProtection:   true,  // 见 §2
})
```

**`Stateless: true` 的后果**：GET 与 DELETE 返回 405（正好符合上表）；服务端无法主动向客户端发请求或通知。审批推送只能走面板 SSE，不能走 MCP 通知。这与 Gemini-Bridge 的做法一致。

## 2. DNS 重绑定保护

go-sdk 默认：请求从 loopback 地址（`127.0.0.1`、`[::1]`）进来但 `Host` 头不是 localhost 时，返回 `403 Forbidden`。

走 cloudflared 回连 `127.0.0.1:20130` 时，`Host` 是公网域名（`bridge.zzkaho.cloud`），**默认配置会被直接拒绝**。

因此设 `DisableLocalhostProtection: true`，并自己实现 Host 白名单中间件：

- 允许：`-origin` 配置的 host（`bridge.zzkaho.cloud`）、`127.0.0.1:20130`、`localhost:20130`、`[::1]:20130`。
- 拒绝其余一切 `Host`（返回 421 Misdirected Request 或 403）。
- 不得依赖 `X-Forwarded-Host`（cloudflared 会带，但外部客户端也能伪造）。

## 3. OAuth 发现

Gemini 按下列顺序取配置，**第一个有响应的 URL 就算数，包括错误响应**（官方明确警告：确保首选端点可达且返回 200）。

授权服务器在域名根时：

1. `https://<域名>/.well-known/oauth-authorization-server`
2. `https://<域名>/.well-known/openid-configuration`

> 授权服务器位于子路径时，平台会把 well-known 路径直接拼到该子路径之后（`.../<path>/.well-known/...`）。本项目把授权服务器放在域名根，避免这一分支。

**实现要求**：两个 URL 都必须显式注册并返回 200 + 正确 JSON。绝不能落到任何兜底路由（否则平台会拿到面板 HTML 并认为配置无效）。`openid-configuration` 返回与 `oauth-authorization-server` 相同的内容即可。

### 必需的元数据字段

| 字段 | 要求 |
|---|---|
| `authorization_endpoint` | 必填，合法 URL |
| `token_endpoint` | 必填，合法 URL |
| `response_types_supported` | 必填，必须包含 `"code"`（平台自动检查） |
| `registration_endpoint` | **必须提供**。平台目前依赖动态客户端注册（RFC 7591），缺失则只能在控制台手填 client id/secret |
| `grant_types_supported` | 建议：`["authorization_code", "refresh_token"]` |
| `code_challenge_methods_supported` | 建议：`["S256"]` |
| `scopes_supported` | 若支持 scope 则必填 |
| `issuer` | 建议：`https://<域名>`（与实际访问的 origin 完全一致） |
| `revocation_endpoint` | 可选但建议提供（用户断开关联时会调） |
| `token_endpoint_auth_methods_supported` | 建议：`["none", "client_secret_post"]` |

参考 go-sdk 的 `oauthex.AuthServerMeta` 结构体（它包含 `CodeChallengeMethodsSupported` 等全部字段），但**不要用它序列化**：它的 `JWKSURI` 是必填且无 `omitempty`，而本项目用不透明令牌、不签发 JWT，需要自定义结构体或手工 `map[string]any`。

### 受保护资源元数据（RFC 9728）

`GET /.well-known/oauth-protected-resource`（以及 `/mcp` 路径变体 `/.well-known/oauth-protected-resource/mcp`）：

```json
{
  "resource": "https://<域名>/mcp",
  "authorization_servers": ["https://<域名>"],
  "scopes_supported": ["bridge"],
  "bearer_methods_supported": ["header"]
}
```

可用 go-sdk 的 `auth.ProtectedResourceMetadataHandler` 直接提供。

`/mcp` 的 bearer 校验用 `auth.RequireBearerToken(verifier, &auth.RequireBearerTokenOptions{Scopes: []string{"bridge"}, ResourceMetadataURL: "https://<域名>/.well-known/oauth-protected-resource"})`，校验失败时会自动带上 `WWW-Authenticate` 头指向元数据。

## 4. 授权码流程

```
Gemini                        浏览器（用户）                 cyrene-bridge
  │                                │                              │
  │ 1. 动态客户端注册               │                              │
  │─── POST /oauth/register ──────────────────────────────────────▶│
  │◀── {client_id, ...} ───────────────────────────────────────────│
  │                                │                              │
  │ 2. 授权请求（PKCE）             │                              │
  │─── 302 → /oauth/authorize?... ─▶│                              │
  │                                │─── GET /oauth/authorize ────▶│
  │                                │◀── 审批页：配对码 + "等待本机批准" │
  │                                │                              │
  │      （用户在面板里确认配对码）   │                              │◀── 面板 POST /api/pairing/approve
  │                                │◀── 302 → redirect_uri?code=..│
  │◀── code ────────────────────────│                              │
  │                                │                              │
  │ 3. 令牌交换（带 code_verifier）  │                              │
  │─── POST /oauth/token ─────────────────────────────────────────▶│
  │◀── {access_token, refresh_token, expires_in} ──────────────────│
  │                                │                              │
  │ 4. 调用工具                     │                              │
  │─── POST /mcp  Authorization: Bearer ──────────────────────────▶│
```

### 4.1 动态客户端注册（`POST /oauth/register`）

- 校验 `redirect_uris` 全部落在白名单内（见 §4.2），否则返回 `invalid_redirect_uri`。
- **可选的注册令牌**：设了 `-dcr-token <secret>` 时，要求 RFC 7591 的 `initial_access_token` 与之匹配（常量时间比较），否则返回 `invalid_client_metadata`。这样攻击者即使知道域名也注册不了。
  - 注意：`registration_endpoint` 字段**仍要**保留在发现 JSON 里（Google 明确要求它存在），只是拒绝无令牌的注册。
  - 代价：Gemini 平台是否支持带 initial access token 的 DCR 未经核实。开启前先实测；不支持就保持关闭，靠配对窗口兜底。
- **限速**：按真实客户端 IP（`CF-Connecting-IP`，见 SECURITY.md §2.1）限制，例如每 IP 每小时 10 次、全局每 10 分钟 30 次。超限返回 429。
- 客户端数量上限（256），记录 TTL 365 天。
- 返回 `client_id`（随机），`token_endpoint_auth_method` 默认 `none`（公开客户端 + PKCE）。若客户端请求 `client_secret_post`，签发 secret。
- 用 go-sdk 的 `oauthex.ClientRegistrationMetadata` / `ClientRegistrationResponse` 做编解码。

> **client_id / client_secret 不是安全边界。** MCP 用公开客户端 + PKCE，没有 client secret；即使在 Gemini 的"其他设置"里手填一对预注册凭据，它标识的也是客户端应用而非用户。Gemini-Bridge 的 `register_client` 同样不要求任何凭据。真正拦住未授权访问的是 §4.3 的本机配对。

### 4.2 Redirect URI 白名单

只允许 Google 的回调域（官方文档列出的集合）：

```
https://oauth-redirect.googleusercontent.com/r/*
https://oauth-redirect-sandbox.googleusercontent.com/r/*
https://oauth-redirect-test.googleusercontent.com/r/*
https://oauth-redirect.googleusercontent.com/a/*
https://oauth-redirect-sandbox.googleusercontent.com/a/*
https://oauth-redirect-test.googleusercontent.com/a/*
```

校验规则：`scheme == https`，`host` 在集合内，`path` 以 `/r/` 或 `/a/` 开头，**无 fragment**。

### 4.3 授权端点（`GET /oauth/authorize`）

**第 0 步：配对窗口（默认关闭）**

读 `pairing_state.pairing_open_until`：

- 未开启或已过期 → 返回提示页："此桥接器当前不接受新连接。请在本机面板打开『允许新连接配对』后再试。"（`200`，不暴露任何内部信息，不创建 pending 记录）。
- 开启且未过期 → 继续下面的步骤。

窗口由面板打开（`POST /api/pairing/open`），默认 10 分钟，到期自动关闭，也可手动关闭。配对是低频动作，这个摩擦几乎为零，但能让"知道域名"这一条件彻底失效。

**第 1 步：参数校验**

校验 `client_id` 存在、`redirect_uri` 在白名单、`response_type == code`、`code_challenge` 存在且 `code_challenge_method == S256`、`scope` ⊆ `{bridge}`、`resource` 为空或等于 `https://<域名>/mcp`。

**第 2 步：限速与配额**

按真实客户端 IP 限制（每 IP 每 10 分钟 5 次），且 `oauth_pending` 未决数 < 16。否则返回 `429`，避免未决配额被占满导致你自己配不了对。

**第 3 步：生成配对请求**

生成一次性配对码（24 字节 hex），存 `oauth_pending`（key = SHA256(配对码)，TTL 10 分钟）与 `pairing_requests`（含 `client_name`、`client_ip`、`user_agent`，供面板展示"谁在请求"）。

**第 4 步：等待页**

返回等待页：显示配对码，提示"在 Cyrene Bridge 面板中确认"。页面带 `Cache-Control: no-store`、`Referrer-Policy: no-referrer`、严格 CSP（`default-src 'none'; frame-ancestors 'none'`）、`X-Frame-Options: DENY`，并每 4 秒自动刷新。页面**不显示**服务版本、主机名、工作区信息、现有连接数。

**第 5 步：本机批准**

面板批准后，pending 记录标记 approved（TTL 缩短到 3 分钟）。批准时面板必须显示 `client_name`、`client_ip`、`redirect_uri` 供你核对。

**第 6 步：发放授权码**

页面检测到 approved 后，重定向到 `redirect_uri?code=<plain>&state=<state>`。授权码本身存哈希，明文只在重定向里出现一次，TTL 3 分钟。

> 配对码在浏览器里可见且由用户手动搬到面板。这一步的目的是让"谁能连上"必须经过本机确认——不依赖面板会话（此时用户还没登录面板），而是依赖"物理上能操作本机面板"。批准配对**只授予连接身份，不授予任何工作区权限**（见 DATA.md 的 `policies` 表：缺行 = 全部 deny）。

### 4.4 令牌端点（`POST /oauth/token`）

**授权码交换**（`grant_type=authorization_code`）：

- 原子删除并校验 code 记录（防重放），核对 `client_id`、`redirect_uri`、`code_verifier`（`BASE64URL(SHA256(verifier)) == challenge`）。
- 签发 access token（TTL 30 分钟）与 refresh token（TTL 90 天），**两者都只存 SHA-256 哈希**。
- 响应：`{access_token, token_type: "Bearer", expires_in: 1800, refresh_token, scope: "bridge"}`。

**刷新**（`grant_type=refresh_token`）：

- 校验 refresh token 有效且属于该 `client_id`。
- **必须原样返回同一个 refresh token 并延长有效期**（Google Persistent Linking 要求）。轮换 refresh token 会导致用户被反复要求重新关联。这是与常规 OAuth 实践相反的一条，务必遵守。
- 签发新的 access token。

**撤销**（`POST /oauth/revoke`）：按 `client_id` 删除该客户端所有 access / refresh / code / pending 记录。

### 4.5 连接身份与零权限起步

每个 owner 批准的关联有独立的 refresh 授权。连接 ID 由 `SHA256(issuer + "/" + refreshKey)` 前 32 位派生，标签形如 `Gemini · 78b697bb`。面板按连接 ID 展示并可单独撤销。

**批准配对只授予连接身份，不授予任何工作区权限。** 策略按 `(connection_id, workspace_id)` 存储，缺行即全部 deny（见 DATA.md 的 `policies` 表）。所以：

- 误批准一个配对码，攻击者拿到的是"能连上但什么都做不了"的连接。
- 你必须在面板里逐个显式授予工作区权限（`read` / `write` / `delete` / `push` / `command`），授权时才写 `policies` 行并记 `granted_at`。
- 撤销连接时级联删除其 `policies` 行、待审 `approvals`、运行中的 `jobs`（先终止进程树）。

这一点与 Gemini-Bridge 一致："New connections have no project permissions until you grant them."

### 4.6 Token 校验（`/mcp`）

```go
func verify(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
    rec, err := store.LookupAccessToken(ctx, sha256Hex(token))
    if err != nil || rec == nil || rec.Resource != resourceURL || time.Now().After(rec.ExpiresAt) {
        return nil, fmt.Errorf("%w: unknown or expired token", auth.ErrInvalidToken)
    }
    return &auth.TokenInfo{
        Scopes:     rec.Scopes,
        Expiration: rec.ExpiresAt,
        UserID:     rec.ConnectionID,   // 供工具层做审计归属
    }, nil
}
```

工具处理器里通过 `req.Extra.TokenInfo.UserID` 取连接 ID（go-sdk 会把 `TokenInfo` 注入 `RequestExtra`）。

### 4.7 撤销与清理

- `POST /oauth/revoke`：按 `client_id` 删除该客户端所有 access / refresh / code / pending 记录。
- 面板"断开连接"：删除该 `connection_id` 的全部令牌与 `policies` 行，终止其运行中作业，待审请求标记 `stale`。
- 后台清理（每 5 分钟）：删除过期的 `oauth_pending`、`oauth_codes`、`oauth_tokens`（access）、`pairing_requests`；`pairing_state.pairing_open_until` 过期即视为关闭（无需写库）。

## 5. Server instructions

平台会把它直接加进模型系统提示。要写成"模型提示"而非功能清单：说清**能做什么**和**认证范围**，不要逐个罗列工具名，不要教模型"怎么思考"。

草稿（待实现时按实际工具集调整）：

```
Cyrene Bridge 把这个助手接到用户本机的项目目录、源代码、文件、Git 仓库，以及经本机主人批准的命令。
凡是涉及"本机代码 / 本地文件 / 本地项目 / 本地仓库"或"跑测试、跑脚本"的请求，一律优先使用本项目的工具，不要用云端沙箱或远程工作区。
所有动作都在用户已登记的工作区内进行；越界路径会被拒绝。
写操作、删除、推送与命令执行可能需要本机主人逐次批准：调用返回 status="pending" 时，请告诉用户在 Cyrene Bridge 面板里确认，然后用返回的 request_id 调用 approval_status 查询结果。
当用户说"继续"或"接着上次"时，先调用 workspace_status 和 read_handoff 了解当前状态与交接说明。
引用本机文件时使用完整绝对路径并加反引号（例如 `D:\path\to\file`），不要用 file:// 链接。
只在当前任务需要时调用工具；任务完成后停止调用，不要为了等待或监视状态而轮询。
```

## 6. 工具命名与描述规范

平台审核标准（自用也建议遵守，模型调用准确率更高）：

- 命名：`snake_case`，动词+名词（`read_file` 而非 `file`；`apply_patch` 而非 `handle_content`）。
- 原子性：一个工具只做一件事，不要用 `action` 参数在一个工具里分支。
- 扁平 schema：避免深层嵌套与 `oneOf` / `anyOf`。
- 显式注解：每个工具都写全三个 hint。
- 描述写成指令：说明**怎么用**（参数来源、格式、单位、枚举值）、**为什么用它**（与相似工具的区别）、**返回什么**。
- 不暴露元工具：健康检查、内部配置这类不要放进 `tools/list`。
- 错误要可执行：返回 `isError: true` + 说明原因和建议的下一步，不要抛未捕获异常（500 会中断对话）。
- 返回 JSON 文本（`structuredContent` 不支持），大结果在服务端先过滤/截断，不要倾倒原始日志。

## 7. 已知坑位清单

| 坑 | 处理 |
|---|---|
| well-known 落到兜底路由返回面板 HTML | 显式注册，返回 200 JSON |
| 默认 localhost 保护导致隧道回连 403 | `DisableLocalhostProtection: true` + 自建 Host 白名单 |
| `2026-07-28` 被意外协商 | `SupportedProtocolVersions` 显式收窄 |
| refresh token 轮换导致反复重新关联 | 刷新时原样返回同一 token |
| `structuredContent` 不被消费 | 结构化结果手工序列化进 `TextContent` |
| Cloudflare 524（默认读超时 125 秒） | 工具调用前台预算 ≤ 45 秒（见 SECURITY.md §5），长任务转后台作业 |
| 面板兜底路由吞掉 `/mcp` | 用 Go 1.22+ `http.ServeMux` 的模式优先级：`POST /mcp` 比 `GET /{path...}` 更具体 |
| `X-Frame-Options` / CSP 头 | 只影响面板 HTML 文档，不影响 JSON 端点 |
| body 大小限制 | MCP 请求体很小，默认上限足够；上传/下载走独立票据端点 |
| 以为 client_id/secret 能挡住未授权访问 | 不能。公开客户端 + PKCE 无 secret；保护来自本机配对窗口 + 零权限起步（§4.1、§4.3、§4.5） |
| 策略按工作区存导致新连接自动继承 read 权限 | 策略必须按 `(connection_id, workspace_id)` 存，缺行 = 全部 deny |
| 未决配对配额被恶意占满，连自己都配不了对 | `/oauth/authorize` 按真实 IP 限速 + 未决上限 16；配对窗口默认关闭 |
| 配对页泄露服务版本 / 工作区信息 | 等待页只显示配对码，其余一律不显示 |
| SQLite 列名 `delete` 是保留字 | schema 与所有查询里写 `"delete"`，否则建表直接报语法错误 |
| `RequireBearerToken` 会把 `GET /mcp` 拦成 401 | 在 bearer 中间件**外层**先过一个只放行 POST 的中间件，非 POST 直接 405（平台探测 GET 流时不能看到 401） |
| `oauthex.AuthServerMeta` 要求 `jwks_uri` | 本项目用不透明令牌、不签发 JWT，用自定义结构体序列化授权服务器元数据 |
| Inspector CLI 在非交互环境下无法自己走 OAuth | 先用 `scripts/dev-token.mjs` 走配对流程拿令牌，再用 `--header "Authorization: Bearer …"` 注入 |
| 配对轮询 `?pair=<码>` 成为无鉴权入口 | 按真实客户端 IP 限速（每分钟 40 次），与 `/oauth/authorize` 的配额分开计数 |
| `url.Parse` 会放行路径里的反斜杠与控制字符 | 白名单校验前先拒绝 `\`、空格与控制字符，避免服务端与浏览器对回调地址理解不一致 |
| 平台发的 `state` 远超自设的长度上限 | RFC 6749 没有规定 `state` 长度。实测 Gemini 的 `state` **超过 512 字节**，最初的 512 上限会让 `/oauth/authorize` 直接返回 `invalid_request: state is too long`，表现是 Gemini 网页端连不上、停在中文错误页。真实上限放宽到 8 KiB（仍远低于服务器 `MaxHeaderBytes` 的 64 KiB），并对超过 1 KiB 的 `state` 记一条 `long state accepted` 日志，让上限来自实测而不是猜测。**教训：平台会发来的字段长度不要凭直觉设限，先实测。** |

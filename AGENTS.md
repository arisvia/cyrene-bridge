# AGENTS.md

本仓库是 **Cyrene Bridge**：把 Gemini 网页端通过 Google 官方自定义 MCP 应用接到本机，让它成为能读写工作区、跑 git 和命令的 Agent。

**当前状态：M1–M5 全部实现，每个里程碑都经过两轮独立审查（安全 + 正确性）并修复。**
自测 396 项全绿、`go test -race` 全绿。**剩下一步是在 Gemini 网页端实连一次**，步骤见
[docs/NEXT.md](docs/NEXT.md) 的「留给用户的一步」。

## 必读

开工前按顺序读：

1. [docs/NEXT.md](docs/NEXT.md) — 已核实的环境事实、待决策项、M1 开工步骤与验收清单
2. [docs/PLAN.md](docs/PLAN.md) — 目标、非目标、架构、合规边界
3. [docs/PROTOCOL.md](docs/PROTOCOL.md) — Gemini 侧协议硬约束、OAuth 授权服务器设计
4. [docs/DATA.md](docs/DATA.md) — 目录布局、配置、SQLite schema
5. 其余按需：[TOOLS.md](docs/TOOLS.md)、[SECURITY.md](docs/SECURITY.md)、[HANDOFF.md](docs/HANDOFF.md)、[ROADMAP.md](docs/ROADMAP.md)

## 硬约束

违反这些会导致平台拒绝连接或用户被反复要求重新关联：

- MCP 协议版本上限 `2025-11-25`。`SupportedProtocolVersions` 显式收窄，**不要**包含 `2026-07-28`。
- 仅 Streamable HTTP 单端点 POST；`GET /mcp` 返回 405。
- `structuredContent` 不被平台消费，结构化结果手工 JSON 序列化进 `TextContent`。
- `/.well-known/oauth-authorization-server` 与 `/.well-known/openid-configuration` 必须显式注册并返回 200 JSON。**绝不能落到兜底路由**——平台取第一个有响应的 URL，包括错误响应。
- 必须提供 `registration_endpoint`（动态客户端注册）。
- `response_types_supported` 必须含 `"code"`。
- refresh token **不能轮换**：刷新时原样返回同一个 token 并延长有效期。
- redirect URI 只允许 `https://oauth-redirect{,-sandbox,-test}.googleusercontent.com/{r,a}/*`。
- go-sdk 默认的 localhost 保护会让隧道回连返回 403，必须 `DisableLocalhostProtection: true` 并自建 Host 白名单。
- 工具调用前台预算 ≤ 45 秒（Cloudflare 默认读超时 125 秒），长任务转后台作业。

## 安全默认

- `/mcp` 外层必须包 `auth.RequireBearerToken`。
- access / refresh / authorization code / 配对码在库里**只存 SHA-256 哈希**。
- **配对窗口默认关闭**：未在面板手动打开时，`/oauth/authorize` 直接返回提示页，不创建 pending 记录。
- **批准配对只授予连接身份，不授予工作区权限。** 策略按 `(connection_id, workspace_id)` 存储，**缺行 = 全部 deny**，不要给默认值。`workspace_status` 也走 `read` 权限键。
- **client_id / client_secret 不是安全边界**（公开客户端 + PKCE 无 secret）。保护来自配对窗口 + 本机批准 + 零权限起步。
- 面板 `/api/*` 与 HTML 仅接受真实来源为 loopback 的请求；其余一律 401。cloudflared 回连时 `RemoteAddr` 恒为 `127.0.0.1`，必须解析 `CF-Connecting-IP` / `X-Forwarded-For` 判断真实来源，见 [docs/SECURITY.md](docs/SECURITY.md) §2.1。
- 路径守卫必须在 `filepath.EvalSymlinks` 之后校验前缀；Windows 下用 `filepath.Rel` 判断，避免大小写与前缀误判。
- 审计日志**不记录**文件内容、命令输出全文、用户 prompt、对话历史、交接说明正文。搜索 pattern 只存摘要与长度。
- 桌面通知**不含任何请求细节**（会出现在锁屏与屏幕共享上）；只说"有调用等待决定"和去哪决定。
- 审计导出 CSV 要防公式注入：判断第一个**非空白**字符（Excel 会先 trim），前缀用单引号而非制表符。
- `/oauth/register` 与 `/oauth/authorize` 按真实客户端 IP 限速（`CF-Connecting-IP`），避免未决配额被占满。
- 配对等待页只显示配对码，不显示服务版本、主机名、工作区信息、连接数。

## 合规

不做这些：

- 把 Gemini 网页端包装成上游模型 API（只能靠自动化网页或复用 Cookie 逆向私有接口，违反条款）。
- 把任何模型 API 暴露成 MCP 工具（Connected Apps 政策禁止 agent-to-agent 与第三方 API 包装）。
- 读取 Antigravity 的私有会话存储（格式无文档）。交接只依赖仓库里的公开文件，见 [docs/HANDOFF.md](docs/HANDOFF.md)。
- 请求、存储或转发用户的 prompt 与对话历史。

## 技术栈

| 层 | 选型 |
|---|---|
| 语言 | Go 1.27（单二进制，绑 `127.0.0.1:20130`） |
| MCP | `github.com/modelcontextprotocol/go-sdk` v1.9.1 |
| 存储 | `modernc.org/sqlite`（纯 Go，无 CGO） |
| 面板 | SolidJS + Vite + Tailwind v4，`embed.FS` 内嵌 `webui/dist` |
| 通知 | `github.com/gen2brain/beeep`（实测 Windows toast 约 125ms） |
| 进程控制 | `golang.org/x/sys`（Job Object / 进程组） |
| 隧道 | 复用现有 cloudflared 命名隧道（`01668874-de24-43fe-a2a0-05505255947a`），域名 `bridge.zzkaho.cloud` |

## 环境

- **域名是 `bridge.zzkaho.cloud`**（`.com` 留给标准业务，其他业务统一用 `.cloud`）。启动时 `-origin https://bridge.zzkaho.cloud`。
- 本机 8080 / 3000 端口已被现有 cloudflared ingress 占用，**不要动** `C:\ProgramData\MSI\cloudflared\config.yml` 里 `dev-api.zzkaho.com` / `dev.zzkaho.com` 这两条。桥接器用 20130，新增规则见 [docs/NEXT.md](docs/NEXT.md) §1.3.2。
- 现有隧道以计划任务 `cloudflared-digital-market-dev`（SYSTEM，开机启动）运行。改 ingress 后需 `Restart-ScheduledTask`（管理员权限），会短暂影响两个 dev 站点。**不要擅自重启它**——由用户决定时机。
- 本机没有 `~/.cloudflared/cert.pem`，`cloudflared tunnel route dns` 用不了。DNS 走 Cloudflare API：环境变量 `CF_API_TOKEN`（已实测可读写 DNS，账号 `arisu`，zone `zzkaho.cloud` = `f18ebf72bfee48cccb3e4a5a6015ce15`）。细节与回滚命令见 [docs/NEXT.md](docs/NEXT.md) §1.3.3。
- **不要用 API 改隧道配置**：本机这条隧道用的是本地 `config.yml` 的 ingress，API 写的远端配置不生效，只会造成混淆。
- 本机 DNS 被 sing-box TUN 接管（fake IP 段 `198.18.x.x`）。**排查域名一律用 DoH**（`https://cloudflare-dns.com/dns-query`），`nslookup` / `curl` 的解析结果不可信。
- 本项目与 `C:\Code\cyrene-gateway` 无关，不要去改网关。

## 写代码时

- 以本地 `go doc` 为准，不要只信文档：
  ```bash
  go doc github.com/modelcontextprotocol/go-sdk/mcp.StreamableHTTPOptions
  go doc github.com/modelcontextprotocol/go-sdk/mcp.ServerOptions
  go doc github.com/modelcontextprotocol/go-sdk/mcp.ToolAnnotations
  go doc github.com/modelcontextprotocol/go-sdk/auth.RequireBearerToken
  go doc github.com/modelcontextprotocol/go-sdk/oauthex.AuthServerMeta
  ```
- 每完成一步更新 [docs/NEXT.md](docs/NEXT.md) 的 M1 验收清单。
- 遇到与文档不符的平台行为，记进 [docs/PROTOCOL.md](docs/PROTOCOL.md) §7 的坑位清单。
- 提交前跑 `gofmt -l .`、`go vet ./...`、`go test -race ./...`，以及 `node scripts/m1-selftest.mjs`
  （需要 `SELFTEST_PANEL_PASSWORD`，可选 `SELFTEST_WORKSPACE` / `SELFTEST_DB`）。
- **改完关键行为要跑变异测试**：把机制移除，确认有测试失败。M2/M3/M4 的审查都发现"移除机制后
  测试仍全绿"——测试与被测代码出自同一套假设时，全绿不说明机制在生效。
- 改 `/mcp`、OAuth 或策略引擎后必须重跑自测脚本，它是后续版本的回归基线。

## 交付前必须做独立审查

**自测全绿不等于链路没问题。** M1 交付时自测 81 项全绿，却漏掉了两个真实缺陷：面板没有任何鉴权，
以及 `store.Policy` 缺 JSON tag 导致授权 UI 永远显示"未授权"。两者都是因为自测与被测代码共用同一套假设。

- 每个里程碑实现完成后，用独立审查者（`security-reviewer` + `reviewer`）做只读审查，不要自己审自己。
- 审查发现的问题修完后**再审一轮**，验证修复有效且没有引入新问题。记录在 [docs/REVIEW.md](docs/REVIEW.md)。
- 自测脚本的断言要检查**形状**（字段名、值的形态），不要只检查状态码；被跳过的用例必须单独计数，
  不能让"部分覆盖"显示成全绿。
- **审查代理只读**：不得改仓库文件、不得在仓库内跑 `go test` / `go mod tidy`，scratch 放 `.cache/review/`。
  （M5 期间一次 `git checkout -- <file>` 把新增的路由注册行还原掉了，之后只能靠 `cp` 备份还原。）

## 临时产物

构建产物、临时状态库、开发令牌一律放**项目内的 `.cache/`**（已 gitignore）。
不要写到 `C:\tmp` 或其他项目目录之外的位置——那会污染用户的环境，也不好清理。

# 开场白

新会话开工时，把下面这段**整段粘贴**给 Agent（在 `C:\Code\cyrene-bridge` 目录下打开会话）。

---

## 粘贴用（从这里开始）

```
项目：Cyrene Bridge（独立仓库，与 C:\Code\cyrene-gateway 无关，不要去改网关）。

目标：把 Gemini 网页端通过 Google 官方的自定义 MCP 应用接到本机，让它成为能读写工作区、
跑 git 和命令的 Agent。Antigravity 额度用完时切到 Gemini 网页端接着干同一个仓库。
技术栈 Go 1.27 + 官方 modelcontextprotocol/go-sdk v1.9.1 + modernc.org/sqlite +
SolidJS 面板（embed.FS 内嵌）。目前只有规划文档，没有代码。

先读这三个文件，按顺序：
1. C:\Code\cyrene-bridge\AGENTS.md        —— 硬约束与安全默认，违反会踩坑
2. C:\Code\cyrene-bridge\docs\NEXT.md     —— 已核实的环境事实、域名接入步骤、M1 九步开工清单
3. C:\Code\cyrene-bridge\docs\PROTOCOL.md —— Gemini 侧协议硬约束、OAuth 授权服务器设计

其余文档（PLAN / DATA / TOOLS / SECURITY / HANDOFF / ROADMAP）按需读。

本次要做 M1：打通链路。目标只有一个——Gemini 网页端能连上 https://bridge.zzkaho.cloud/mcp，
跑通 initialize → tools/list → tools/call（一个只读工具 workspace_status）。

域名接入的进度：DNS 记录已用 Cloudflare API token 建好并验证生效（NEXT.md §1.3.2 第 1 步已完成）。
剩下的 config.yml ingress 规则 + 重启隧道需要管理员权限，由我手动做。这不阻塞你——
M1 的第 2–8 步（骨架、OAuth、自测脚本、本地 Inspector 验证）都不需要公网域名，可以先做完。

几个已经核实过、不要再重新调研的事实：
- Gemini 网页端入口已确认存在：设置 → Gemini Apps Developer Mode → 选择应用 → + 新建。
- MCP 协议版本上限 2025-11-25，SupportedProtocolVersions 要显式收窄，不要包含 2026-07-28。
- 仅 Streamable HTTP 单端点 POST，GET /mcp 返回 405；structuredContent 不被平台消费，
  结构化结果手工 JSON 序列化进 TextContent。
- go-sdk 的 auth 包只有 bearer 校验中间件，OAuth 授权服务器要自己写（DCR + PKCE +
  refresh 不轮换 + redirect URI 白名单），设计见 PROTOCOL.md §3–§4。
- 必须设 DisableLocalhostProtection: true（否则隧道回连 403），然后自建 Host 白名单。
- /.well-known/* 必须显式注册返回 200 JSON，绝不能落到面板兜底路由。
- 端口 20130（8080/3000 被现有隧道占用）。
- 域名 bridge.zzkaho.cloud（.com 留给标准业务，其他业务统一 .cloud）。
- 本机没有 ~/.cloudflared/cert.pem，cloudflared tunnel route dns 用不了；
  DNS 用环境变量 CF_API_TOKEN 走 API（已实测可读写，细节见 NEXT.md §1.3.3）。
- 不要用 API 改隧道配置：本机这条隧道用的是本地 config.yml 的 ingress，API 写的远端配置不生效。
- 本机 DNS 被 sing-box TUN 接管（fake IP 198.18.x.x），排查域名一律用 DoH，
  不要信 nslookup / curl 的解析结果。

安全模型里几条不能省的（详见 SECURITY.md 与 AGENTS.md）：
- 策略按 (connection_id, workspace_id) 存，缺行 = 全部 deny，不给默认值。
- 批准配对只授予连接身份，不授予任何工作区权限。
- 配对窗口默认关闭，面板手动开 10 分钟；关闭时 /oauth/authorize 不创建任何记录。
- 令牌、授权码、配对码在库里只存 SHA-256 哈希。
- client_id / client_secret 不是安全边界（公开客户端 + PKCE 无 secret），
  Gemini 连接时"其他设置"里的 Client ID / Secret 留空。
- 工具调用前台预算 ≤ 45 秒（Cloudflare 读超时 125 秒），长任务转后台作业。

开工前先跑一遍 go doc 确认 go-sdk v1.9.1 的实际签名，文档可能与实现有出入：
  go doc github.com/modelcontextprotocol/go-sdk/mcp.StreamableHTTPOptions
  go doc github.com/modelcontextprotocol/go-sdk/mcp.ServerOptions
  go doc github.com/modelcontextprotocol/go-sdk/mcp.ToolAnnotations
  go doc github.com/modelcontextprotocol/go-sdk/auth.RequireBearerToken
  go doc github.com/modelcontextprotocol/go-sdk/oauthex.AuthServerMeta

做完每一步就更新 docs/NEXT.md 的 M1 验收清单。遇到与文档不符的平台行为，
记进 docs/PROTOCOL.md §7 的坑位清单。开始吧。
```

---

## 附：本次会话已完成的事（2026-12-09）

供新会话了解上下文，不必粘贴。

- 确认 Gemini 网页端有自定义 MCP 应用入口（用户截图）。
- 确认 go-sdk 最新版 v1.9.1，核实了 `auth` / `oauthex` / `mcp` 包的类型与签名。
- 确认现有 cloudflared 隧道（计划任务 `cloudflared-digital-market-dev`）在跑，
  token 模式 + 本地 ingress 生效；解出隧道 ID `01668874-de24-43fe-a2a0-05505255947a`。
- 确认端口 20130 空闲。
- 确认 Antigravity 定制发现规则（`.agents/` 只扫一层，`.agents/handoff.md` 不会被自动加载）。
- 确认 `zzkaho.cloud` zone 在 Cloudflare（与 `zzkaho.com` 同账号）。
- 写完全部规划文档并提交（`803b07f`）。
- 修掉一个真实漏洞：策略表原本按 workspace 存且 read 默认 allow，导致新连接自动继承
  所有工作区的读权限。改为按 `(connection_id, workspace_id)` 存、缺行全 deny，
  并加配对窗口、限速、零权限起步（`9567e2a`）。
- 域名定为 `bridge.zzkaho.cloud`，补了接入步骤（`cf7131f`）。
- 实测 `CF_API_TOKEN` 可用（账号 `arisu`、DNS 读写、tunnel 读），并用 API 创建了
  `bridge.zzkaho.cloud` 的 CNAME 记录（ID `325fe1dce4233e218f5c7ce9e0a77732`），
  DoH 验证已生效。
- 发现本机 DNS 被 sing-box TUN 接管（fake IP），域名排查必须用 DoH。
- **仍待用户手动完成**：`config.yml` 加 ingress 规则 + 重启隧道（需管理员权限）。

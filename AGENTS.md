# AGENTS.md — Cyrene Bridge

本文件为 AI Coding Agent 在本仓库内开发与维护的工程约定与核心不变量。

## 项目概览

Cyrene Bridge 是面向 Gemini Custom MCP 的本地工作区桥接服务，默认监听 `127.0.0.1:20130`，由单个 Go 二进制进程提供 MCP Streamable HTTP、OAuth 2.1 授权与本地面板 API，配合 Chrome/Edge MV3 扩展提供 Side Panel 控制台与 Dynamic Island 审批浮层。

## 技术栈

- **服务端**：Go 1.27、`github.com/modelcontextprotocol/go-sdk`、`modernc.org/sqlite`、`github.com/gen2brain/beeep`、`golang.org/x/sys`
- **控制台扩展**：`extension/`（Chrome / Edge Manifest V3，原生 JS，无构建产物依赖）
- **公网暴露**：通过反向代理或 Cloudflare Tunnel 将本地监听端口暴露至自定义 HTTPS 域名（具体隧道与域名配置仅保存于本机环境，不写入仓库）

## 协议与 OAuth 不变量

改动 MCP 传输层或 OAuth 流程时，必须保持以下与 Gemini Custom MCP 的兼容约束：

1. **协议版本上限**：最高协商 `2025-11-25`（未验证客户端兼容性前勿升级至 `2026-07-28`）。
2. **传输方式**：仅支持 Streamable HTTP `POST /mcp`，`GET /mcp` 固定返回 `405 Method Not Allowed`。
3. **工具返回格式**：不返回 `structuredContent`，结构化 JSON 统一序列化进 `TextContent`。
4. **OAuth 元数据**：显式提供 `/.well-known/oauth-authorization-server` 与 `/.well-known/openid-configuration`（返回 200 JSON），必须包含 `registration_endpoint`（DCR）及包含 `"code"` 的 `response_types_supported`。
5. **令牌与重定向**：使用非轮换 refresh token；`redirect_uri` 严格限制在 `https://oauth-redirect{,-sandbox,-test}.googleusercontent.com/{r,a}/*`。
6. **Host 校验**：启用 `DisableLocalhostProtection: true` 并配合自定义 Host 白名单，避免经由反向代理或 Tunnel 转发时被误拒。
7. **工具超时预算**：前台工具调用总耗时控制在 45 秒以内，长耗时操作转入后台并通过状态查询工具轮询。

## 安全默认与红线

- `/mcp` 必须经过 `auth.RequireBearerToken` 校验；所有 token 与 authorization code 仅以 SHA-256 哈希落盘 SQLite。
- 配对窗口默认关闭；工作区权限默认拒绝（数据库无记录即 `deny`）。
- 面板 API 仅允许 loopback 访问，显式拒绝携带 `CF-Connecting-IP` 或 `X-Forwarded-For` 的转发请求。
- 所有工作区路径访问必须经过 `EvalSymlinks` + `filepath.Rel` 边界检查，防止符号链接或路径穿越。
- 审计日志严格脱敏，禁止记录文件内容、提示词、命令输出或 handoff 正文；CSV 导出必须防公式注入。
- `/oauth/register` 与 `/oauth/authorize` 启用 IP 速率限制。

## 合规边界

- 不将 Gemini Web 封装为上游模型 API。
- 不将任何模型推理 API 暴露为 MCP 工具。
- 不读取 Antigravity 或其他客户端的私有存储。
- 不在服务端持久化或转发用户对话历史与提示词。

## 核心参考文档

- `docs/PROTOCOL.md` — MCP 传输层与 OAuth 2.1 协议细节
- `docs/TOOLS.md` — 工具目录、参数与行为约定
- `docs/SECURITY.md` — 鉴权、路径边界、审批与审计模型
- `docs/DATA.md` — SQLite 表结构与 `<data-dir>` 目录布局
- `docs/HANDOFF.md` — `.agents/handoff.md` 交接与 `<data-dir>/RULES.md` 规则机制

## 提交前验证

```bash
gofmt -l .
go vet ./...
go test -race ./...
node --check extension/background.js extension/content.js extension/sidepanel.js
```

改动 OAuth 或 MCP 传输层后，补充执行 `node scripts/m1-selftest.mjs` 验证端到端握手与鉴权。

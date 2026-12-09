# PLAN

## 1. 目标

1. 把 Gemini 网页端的 Pro 额度用在真实的开发工作上：让它读本机仓库、改代码、跑测试、看 git，而不是只聊天。
2. Antigravity 额度用尽时，能在同一个仓库里无缝切到 Gemini 网页端继续未完成的任务。
3. 本机控制面完全自持：不需要 VPS，不需要端口转发，审批和权限都在本机完成。

## 2. 明确不做

| 不做 | 原因 |
|---|---|
| 把 Gemini 网页端包装成上游模型 API | Pro 额度不对应任何 API 额度；只能靠自动化网页或复用登录 Cookie 逆向私有接口，违反 Google 条款、封号风险、接口随时会变。 |
| 把网关的 `/v1/chat/completions` 暴露成 MCP 工具 | Google Connected Apps 政策禁止 agent-to-agent 与第三方 API 包装。 |
| 读取 Antigravity 的私有会话存储 | 格式无文档，随时变更。交接只依赖仓库里的公开文件。 |
| 浏览器扩展（第一阶段） | 页内审批卡与聊天会话绑定是体验优化，不是必需。面板 + 系统通知先顶上。 |
| 公开发布到 Connected Apps 目录 | 通用命令执行器不符合发布审核要求。自用无妨，见 §5。 |

## 3. 关键前提

Gemini 网页端扮演 **MCP 客户端**，本机服务扮演 **MCP 服务端**。这是 Google 官方支持的路径（Connected Apps 的自定义 MCP 应用），不是逆向。

已确认入口存在（2026-12-09，账号实测）：Gemini 设置 → Gemini Apps Developer Mode → 选择应用 → **+ 新建** → 填 `https://<域名>/mcp`。

## 4. 架构

```
Gemini 网页端
   │  官方 Connected Apps（远程 MCP：Streamable HTTP + OAuth 2.1 + PKCE）
   ▼
Cloudflare 边缘 → cloudflared（现有命名隧道，加一条 ingress）
   │
   ▼
cyrene-bridge（Go 单二进制，绑 127.0.0.1:20130）
   ├─ POST /mcp                    MCP 服务端（go-sdk v1.9.1，Streamable HTTP）
   ├─ GET  /.well-known/*          OAuth 发现（授权服务器 + 受保护资源）
   ├─ POST /oauth/register         动态客户端注册（RFC 7591）
   ├─ GET  /oauth/authorize        本机审批页（配对码）
   ├─ POST /oauth/token            code / refresh 换令牌
   ├─ POST /oauth/revoke           撤销
   ├─ /api/* + 内嵌面板            SolidJS：工作区、权限、审批卡、活动日志
   ├─ GET  /api/events             SSE：审批与活动实时推送
   └─ 工具层
        └─ 策略引擎（allow / ask / deny）
             └─ 审批队列（面板 + 系统通知）
                  └─ 路径守卫 → 工作区文件 / git / 进程
```

### 4.1 与 Gemini-Bridge 的差异

| 维度 | Gemini-Bridge | 本项目 |
|---|---|---|
| 后端 | Python + Starlette + `mcp` SDK | Go + 官方 `modelcontextprotocol/go-sdk` |
| 控制面 | 浏览器扩展经 Native Messaging，**无公网控制端口** | 面板与 MCP 同监听器，强制会话鉴权 |
| 审批入口 | 页内灵动岛 + 扩展侧栏 + 桌面伴侣 | 内嵌面板 + 系统通知（后续可补扩展） |
| 存储 | 多个 SQLite / JSON 文件 | 单个 SQLite |
| 桌面 GUI | pywebview 桌面伴侣 | 无（浏览器面板） |

安全边界的取舍：把审批面放在与 MCP 同一个监听器上，比 Native Messaging 弱一级。补偿手段见 [SECURITY.md](SECURITY.md) §2。

### 4.2 技术栈

| 层 | 选型 | 理由 |
|---|---|---|
| 语言 | Go 1.27 | 单二进制、交叉编译、进程控制可靠 |
| MCP | `github.com/modelcontextprotocol/go-sdk` v1.9.1 | 官方 SDK，Google 参与维护；v1.7.0+ 支持 `2025-11-25` |
| 存储 | `modernc.org/sqlite` | 纯 Go，无需 CGO |
| 面板 | SolidJS + Vite + Tailwind v4，`embed.FS` 内嵌 | 与 `cyrene-gateway` 一致 |
| 通知 | `github.com/gen2brain/beeep` | 纯 Go 桌面通知 |
| 隧道 | 复用现有 cloudflared 命名隧道 | 不新增守护进程 |

## 5. 合规边界

依据 [Connected Apps 政策](https://developers.google.com/connected-apps/connected-apps-policy)：

- 政策约束的是注册到平台的 Connected App。个人自建的 custom MCP app 属灰色地带，但**不要指望发布**。
- 发布会被拒的点：通用运行时分发器（`execute_command` 这类）、动态工具发现、agent-to-agent、索取用户 prompt 或完整对话历史。
- 自用可行的原因：走官方通道，工具只操作本机文件和命令，不逆向网页接口，不碰对话内容。

工具设计因此遵守：

- 不用 `execute_command` 这种泛化名，用 `run_command` 并配三态策略 + 逐次审批。
- 每个工具显式声明 `readOnlyHint` / `destructiveHint` / `openWorldHint`（缺省时客户端按最危险处理）。
- 不请求、不存储、不转发用户的 prompt 与对话历史。审计日志只记录工具名、参数摘要、目标路径、结果摘要。

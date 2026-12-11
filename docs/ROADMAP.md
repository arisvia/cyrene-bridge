# ROADMAP

## M0 · 规划（已完成）

本文档集。产出：架构、协议约束、工具清单、安全模型、数据模型、交接约定。

## M1 · 链路打通（最高风险，先做）

**目标**：Gemini 网页端能连上 `/mcp`，完成 `initialize` → `tools/list` → `tools/call`（一个只读工具）。

**范围**

- `go.mod`、配置、SQLite 迁移骨架。
- `/mcp`：go-sdk Streamable HTTP，`Stateless` + `JSONResponse`，`SupportedProtocolVersions` 收窄到 `2025-11-25` 及以下，`DisableLocalhostProtection` + 自建 Host 白名单。
- OAuth 授权服务器：`/.well-known/oauth-authorization-server`、`/.well-known/openid-configuration`、`/.well-known/oauth-protected-resource`、DCR（按 IP 限速）、authorize（**配对窗口** + 配对码页）、token（code + refresh 不轮换）、revoke、bearer 校验。
- **配对窗口**（默认关闭，面板手动开 10 分钟）与**零权限起步**（批准配对不写 `policies` 行）。
- 一个只读工具：`workspace_status`（可先返回硬编码数据，但**必须走 `read` 权限键**，未授权时拒绝）。
- 面板最小页：配对窗口开关、配对码确认（含 client_name / client_ip / redirect_uri）、连接列表、工作区授权。
- `scripts/` 自测：握手 + 完整 OAuth 流程 + 一次 `tools/call` + 窗口关闭/限速/零权限的负向用例（不需要 Gemini 也能跑通）。

**验收**

- `npx @modelcontextprotocol/inspector` 连本地 `/mcp`，三个方法都成功。
- 自测脚本走完 DCR → 开窗口 → authorize（模拟批准）→ token → `tools/call`，拿到 200。
- 负向用例全绿：窗口关闭时不创建 pending、未授权工作区被拒、连刷 authorize 返回 429。
- Gemini Developer Mode 里 "Available actions" 出现工具，Tool Schemas 页显示 Read-only 徽章，显式授权后 Event Log 里 `tools/call` 返回 200。
- 刷新令牌后 access token 换新，refresh token 不变。

**这一步验证掉的风险**：well-known 顺序与兜底路由、Host 保护、协议版本协商、DCR 是否被平台接受、refresh 不轮换是否生效、cloudflared 链路。

## M2 · 只读工作区工具 + 面板总览

**范围**

- 工作区登记（面板表单 + 路径校验）、默认工作区、任务登记。
- 路径守卫（符号链接解析、Windows 大小写）。
- `list_directory`、`search_files`、`read_file`、`read_project_files`、`read_image`、`read_handoff`。
- 策略引擎：按 `(connection_id, workspace_id)` 查，缺行 = 全部 deny；M2 只开放 `read` 键的授予与生效，其余键在 M3 之前一律拒绝。
- 面板：工作区列表、权限总览、活动日志（只读展示）。
- server instructions 定稿。

**验收**：显式授权 `read` 后 Gemini 能列目录、搜索、读文件；未授权的连接什么都看不到；越界路径被拒并给出可执行的错误信息。

## M3 · 写工具 + 审批引擎

**范围**

- `write_file`、`apply_patch`、批量版本、`delete_file` + 回收站。
- git 只读（`git_status` / `git_diff` / `git_log`）与 `git_exec`。
- 审批队列：审批记录、SSE 推送、系统通知、Allow once / Allow similar / Allow all / Deny、`approval_wait` 同轮返回、`approval_status` 查询、策略 `revision` 与 stale 失效。
- 面板：审批卡（diff / 命令高亮 / 高危样式）、策略三态开关、审计日志筛选。

**验收**：模型改一个文件，审批卡出现并展示 diff；批准后同一轮或经 `approval_status` 拿到结果；拒绝时模型收到明确原因。外部修改导致 `save_conflict`。

## M4 · 命令执行

**范围**

- `run_command` / `run_task` / `command_status` / `stop_command`。
- 风险分级（简单 / 复合 / 高危）、前缀白名单。
- 进程树终止（Windows Job Object、POSIX 进程组）、超时转后台、环形日志、并发上限。
- 面板：活动调用列表 + 停止按钮、作业日志尾部。

**验收**：`go test ./...` 这类拉起子进程的命令能被 `stop_command` 干净终止，无残留进程；超时自动转后台并可用 `command_status` 查。

## M5 · 交接与打磨 ✅ 已实现

**范围**

- `.agents/handoff.md` 约定落地：`read_handoff` / `write_handoff`（路径固定、小节固定、`Updated` 由工具写、
  审批卡不提供 `allow_all`）。
- 工作区里的 `AGENTS.md` 规则模板：面板一键追加（不覆盖、不重复、经路径守卫）。
- 面板"复制继续提示词"：文本先显示再复制。
- 系统通知（内容最小化 + 20 秒合并限速，`-no-notify` 关闭）。
- LoopGuard 重复调用检测（2 分钟窗口、豁免轮询、按连接隔离、只存参数摘要）。
- 审计导出（CSV、公式注入防护、5000 行上限 + 截断标记）。
- 文档与 README 定稿、CI。

**验收**：在 Antigravity 里收尾一个任务后，切到 Gemini 网页端说"继续"，模型能读交接并接着干。
服务端已就绪；切换动作本身由人决定（额度只有 Antigravity 自己知道）。

## 风险与对策

| 风险 | 概率 | 对策 |
|---|---|---|
| Gemini 网页端账号无 Developer Mode 入口 | 中 | M1 第一件事就是实测；没有则整个方案不成立，早发现早转向 |
| 平台对自建 DCR 的接受度不稳定 | 中 | 备选：控制台手填 client id/secret（截图里"其他设置"），AS 同时支持 `client_secret_post`。注意这只是预注册凭据，不构成访问控制——保护仍来自配对窗口 + 零权限起步 |
| Cloudflare 125 秒读超时打断长工具调用 | 高 | 审批窗口 ≤ 45 秒；长命令转后台作业；大结果服务端截断 |
| go-sdk 版本升级改变 Streamable 行为 | 低 | 锁 `v1.9.1`；M1 自测脚本作为回归基线 |
| 平台拒绝 `run_command` 这类通用执行器 | 低（自用） | 自用不受审核约束；若要发布，改成白名单任务 + 去掉自由命令 |
| 模型循环调用耗尽额度 | 中 | LoopGuard：同一工具 + 同一参数重复 N 次自动打断并返回提示 |
| 提示注入诱导危险操作 | 中 | 未授权即全部 deny；授权预设里写/删/推送/命令最高只到 `ask`；高危单独标红；全量审计 |
| 误批准配对码导致未授权访问 | 中 | 零权限起步：批准配对只给连接身份，工作区权限需逐个显式授予；配对窗口默认关闭 |
| 攻击者刷 `/oauth/authorize` 占满未决配额 | 中 | 按真实 IP 限速 + 未决上限 16 + 窗口关闭时不创建记录 |

## 估算

| 里程碑 | Go | 面板 | 备注 |
|---|---|---|---|
| M1 | ~900 | ~150 | 风险最高，协议细节多 |
| M2 | ~700 | ~250 | |
| M3 | ~900 | ~400 | 审批引擎是重点 |
| M4 | ~500 | ~150 | 进程控制细节 |
| M5 | ~1200 | ~200 | 实际超出估算：循环守卫、通知、导出各有独立的安全约束与测试 |
| 合计 | ~3.2k | ~1.05k | |

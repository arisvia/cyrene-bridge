# TOOLS

工具清单、注解与审批映射。命名遵循 [PROTOCOL.md](PROTOCOL.md) §6。

## 1. 注解约定

平台用注解触发运行时确认卡片。**缺省时客户端按最危险处理**（`readOnlyHint=false`、`destructiveHint=true`），所以每个工具都显式写全。

| 工具类别 | `readOnlyHint` | `destructiveHint` | `openWorldHint` |
|---|---|---|---|
| 只读查询 | `true` | `false` | `false` |
| 写入 / 修改 | `false` | `false` | `false` |
| 删除 / 不可逆 | `false` | `true` | `false` |
| 推送 / 外部副作用 | `false` | `true` | `true` |
| 命令执行 | `false` | `true` | `true` |

go-sdk 的 `ToolAnnotations` 里 `ReadOnlyHint` 是 `bool`，`DestructiveHint` 与 `OpenWorldHint` 是 `*bool`（需 `jsonschema.Ptr(true)` 之类的辅助）。

## 2. 权限键

每个工具归属一个权限键。策略按 **(连接, 工作区)** 存储，**查不到行 = 全部 `deny`**（新连接零权限，见 [SECURITY.md](SECURITY.md) §4）。

下表的"授权预设"是面板首次授予某个工作区权限时可选的初始值，不是系统默认值——在你显式授权之前，没有任何工具可用。

| 权限键 | 只读预设 | 常规审批预设 | 完全放开预设 | 覆盖工具 |
|---|---|---|---|---|
| `read` | `allow` | `allow` | `allow` | 工作区状态、目录列表、搜索、读文件、读图片、git 只读、读交接 |
| `write` | `deny` | `ask` | `allow` | 写文件、打补丁、写交接 |
| `delete` | `deny` | `ask` | `ask` | 删除文件、移到回收站 |
| `push` | `deny` | `deny` | `ask` | `git push`、远端变更 |
| `command` | `deny` | `ask` | `ask` | `run_command`、`stop_command`、`run_task` |

高危权限（`delete` / `push` / `command`）在任何预设下都不自动变成 `allow`，需要单独在"更多设置"里逐项打开。

## 3. 工具清单

### 3.1 工作区与交接（`read`）✅ M2 已实现

| 工具 | 参数 | 返回 |
|---|---|---|
| `workspace_status` | — | 已登记工作区、默认工作区、每个工作区的路径、分支、脏文件数、最近提交、可用任务、指令文件（`AGENTS.md` / `.agents/`）是否存在 |
| `list_directory` | `project`, `path`（相对，缺省根）, `depth`（≤ 3） | 条目列表：名称、类型、大小、修改时间；符号链接附带指向。`.git` 与依赖目录列为 `skipped_dirs` 而不是被遍历 |
| `search_files` | `project`, `pattern`（Go RE2 正则）, `glob`（单段）, `max_results`（≤ 200） | 命中列表：路径、行号、该行内容（截断 500 字节）。附 `files_scanned` / `files_skipped`，让模型能区分"没有匹配"与"没搜过" |
| `read_file` | `project`, `path`, `start_line`, `end_line` | 带行号的文本；二进制拒绝；单次上限 256 KiB。CRLF 归一化，行号与编辑器一致 |
| `read_project_files` | `project`, `paths[]`（≤ 20） | 批量读；每个文件独立成败，不因一个失败而丢掉其余 |
| `read_image` | `project`, `path` | `[json_metadata, ImageContent]`；**按文件字节的魔数**判定 PNG/JPEG/WebP/GIF，不信任扩展名；单次 ≤ 5 MiB；附像素尺寸 |
| `read_handoff` | `project` | `.agents/handoff.md` 内容与 `state`（供 `write_handoff` 的 `expected_state` 用）；不存在时返回 `exists: false` 与创建说明（不是错误） |

`workspace_status` 与 `read_handoff` 是交接入口，server instructions 里要求模型在"继续"时先调它们。

### 3.1b 交接写入（`write`）✅ M5 已实现

| 工具 | 参数 | 返回 |
|---|---|---|
| `write_handoff` | `project`, `content`, `source`（短标签）, `expected_state?`, `overwrite?` | 写入结果 + unified diff |

与 `write_file` 的差别都来自"这个文件由没看过对话的另一个会话读"：

- **路径固定**在 `.agents/handoff.md`，模型不能选别处写；`.agents` 不存在时由工具创建。
- **小节固定**：`## Goal / Done / Next / Blockers / Verify / Files` 缺一即拒，并列出缺哪节、附模板。
  标题只在行首、且不在围栏代码块里才算——否则一段示例就能满足校验。围栏按 CommonMark 判定：
  只有**同字符且长度不短于开围栏**的行才关闭围栏，所以 ``` 里的一行 `~~~` 不会让后面的标题算数。
- **已有 `## Updated` 按整节替换**（到下一个标题为止），且替换全部——不是"保留标题之前的内容"。
  后者会把 `## Updated` 打头的笔记写成一份只有 Updated 行的文件，而工具照报 `written`。
- **`## Updated` 由工具写**：时间戳是真的，来源标签截断到一行并剥掉 `#`、反引号等标记字符
  （标签落在一份被当作指令读的文件里，不能自己造标题）。
- **审批卡只有"允许这一次"与"拒绝"**：交接说明整体被替换，"以后都允许"会让主人看不到下一个会话
  被告知了什么。
- 已有说明且未设 `overwrite` 时拒绝——上一个会话写的内容不能被默认覆盖。

**实现位置**：`internal/mcpserver/tools_read.go`（处理器）、`internal/mcpserver/files.go`（读取与搜索）、
`internal/workspace/guard.go`（路径守卫）。每个工具都经 `resolveWorkspace` 先过策略引擎再碰路径。

**路径守卫的行为**（`internal/workspace`，测试见 `guard_test.go`）：

- 拒绝：空串、NUL 字符、UNC / 设备路径（`\\server\share`、`\\?\C:\…`）、协议 URL（`file://`、`https://`；单字母盘符不算）。
- **先做词法包含判断，再解析链接**：工作区外的路径一律报 `outside_workspace`，无论目标是否存在。
  否则"存在"与"不存在"返回不同错误，模型就能探测本机任意路径是否存在。
- **逐组件解析链接**，包含 Windows junction（mount point）。Go 把 junction 报成 `ModeIrregular` 而非
  `ModeSymlink`，所以 `filepath.EvalSymlinks` 不会解析它——只对整条路径做一次 `Lstat` 也看不到路径中间的
  junction。守卫因此手动逐段跟随，并把包含判断跑在最终目标上。
- 链接解析后落在工作区外 → `outside_workspace`。返回的是**解析后的**路径，读取因此落在检查批准的那个文件上，
  而不是调用方拼写的那个名字所指向的东西。
- 受保护：桥接器状态目录、工作区自身的 `.git`（按相对根判断，不误伤位于 `.git` 父目录下的工作区）；
  路径组件尾随的点与空格按 Win32 的规则归一化后再判定，`.git.` 与 `.git ` 都算 `.git`。
- Windows：比较前统一小写，用 `filepath.Rel` 判断包含，避免 `C:\proj` 与 `C:\project` 前缀误判。

**已知局限**：检查与读取是两次独立的打开，所以在这两步之间把目录组件换成 junction 的并发本地写入者仍能
把读取导向别处。彻底关闭需要"打开一次、经同一句柄读取"，读文件层目前不是这样实现的。这个窗口要求攻击者
**已经**对工作区有写权限，威胁面远窄于"模型请求工作区外的路径"。

### 3.2 写入（`write`）

| 工具 | 参数 | 返回 |
|---|---|---|
| `write_file` | `project`, `path`, `content`, `overwrite`（默认 false） | 写入结果 + unified diff |
| `apply_patch` | `project`, `path`, `patch`（unified diff 片段） | 应用结果 + 变更统计 |
| `write_project_files` | `project`, `files[]`（≤ 20，每项 `{path, content}`） | 批量写入 + 每文件 diff |
| `patch_project_files` | `project`, `patches[]`（≤ 20，每项 `{path, patch}`） | 批量补丁 |

- 写入前检查文件是否被外部修改（mtime + 大小 + 内容哈希）；冲突时返回 `save_conflict` 并附当前内容摘要，让模型重新读取。
- 审批卡展示 unified diff（超过 400 行时折叠）。
- 所有路径经路径守卫解析符号链接后校验，必须落在工作区内。

### 3.3 删除（`delete`）

| 工具 | 参数 | 返回 |
|---|---|---|
| `delete_file` | `project`, `path`, `reason` | 移到工作区回收站（`<state>/trash/<project>/<timestamp>-<name>`），不直接 `unlink` |
| `list_trash` | `project` | 回收站条目 |
| `restore_file` | `project`, `trash_id` | 还原到原路径 |

不提供 `git clean`、`git reset --hard` 这类批量销毁工具；确需时由用户在面板手动执行。

### 3.4 Git

| 工具 | 权限键 | 参数 | 返回 |
|---|---|---|---|
| `git_status` | `read` | `project` | 分支、upstream、staged / unstaged / untracked 列表 |
| `git_diff` | `read` | `project`, `path?`, `staged?`, `max_bytes` | unified diff（截断） |
| `git_log` | `read` | `project`, `limit`（≤ 100） | 提交列表：hash、作者、日期、标题 |
| `git_exec` | `write` / `push` | `project`, `args[]`（argv，非 shell） | 执行结果。`push` / `reset` / `clean` / `checkout --` / `rebase` 映射到 `push` 权限键 |

`git_exec` 用 argv 数组而非命令字符串，避免注入。写类子命令走 `write` 审批，推送类走 `push` 审批。`push` 在任何授权预设下都不自动变成 `allow`。

### 3.5 命令执行（`command`）

| 工具 | 参数 | 返回 |
|---|---|---|
| `run_command` | `project`, `command`（字符串）, `cwd`（相对，缺省根）, `timeout_seconds`（默认 30，上限 40，只影响前台窗口）, `background`（默认 false） | 前台：`exit_code`、`stdout_tail`、`stderr_tail`、`elapsed_seconds`；超时或 `background=true`：`job_id` |
| `run_task` | `project`, `task`（工作区登记的预设任务名） | 同上，命令来自登记的 argv，无自由输入 |
| `command_status` | `job_id`, `tail_bytes`（默认 8000） | 运行状态、退出码、最新输出尾部 |
| `stop_command` | `job_id` | 终止进程树并保留最后日志 |

- `job_id` 与状态只对创建它的连接可见。
- 作业最长存活 30 分钟；撤销授权或连接会终止其运行中的作业。
- 详细的安全设计见 [SECURITY.md](SECURITY.md) §5。

### 3.5b 循环守卫（M5）

同一连接连续第三次发出**完全相同**的调用（工具名 + 参数，参数按 JSON 规范化后比较，键序无关）
会被拒绝，**处理器不执行**——不会产生第三张审批卡、第三个文件或第三个进程。

- 重复必须落在 2 分钟窗口内才算循环：主人一下午三次要求同一件事是工作，不是循环。
- `approval_status` 与 `command_status` 豁免：它们本来就是被要求用相同参数反复调用的，轮询由
  被轮询对象自己封顶（审批 5 分钟、作业 30 分钟）。
- 计数按连接隔离；守卫只存参数摘要，不存参数原文。
- 拒绝结果是错误结果，并写审计 `outcome = loop_detected`。

### 3.6 审批查询

| 工具 | 权限键 | 参数 | 返回 |
|---|---|---|---|
| `approval_status` | 无（不需审批） | `request_id` | `pending` / `approved` / `denied` / `expired` / `stale`，批准后附工具结果 |

`approval_status` 不受策略限制，否则模型无法取回已批准的结果。它只对同一连接、同一会话的请求生效。

## 4. 审批挂起协议

1. 工具需要审批时，创建审批记录，返回：
   ```json
   {
     "status": "pending",
     "request_id": "apr_3f2a...",
     "action": "apply_patch",
     "targets": ["src/app.ts"],
     "impact": "修改 1 个文件（+12 / -3 行）",
     "expires_at": "2026-12-09T12:05:00Z",
     "next_step": "用户在 Cyrene Bridge 面板确认后，调用 approval_status 并传入 request_id"
   }
   ```
2. 若配置了 `approval_wait`（默认 15 秒，上限 45 秒）且在窗口内批完，**同一轮**直接返回工具结果，不走 pending。
3. 超时或被拒绝时返回明确状态和原因，模型据此决定下一步。

窗口上限 45 秒的原因：Cloudflare 默认读超时 125 秒，留出余量给网络与序列化。

## 5. 返回格式

平台不支持 `structuredContent`，所以：

- 处理器返回 `*mcp.CallToolResult`，`Content` 里放一个 `*mcp.TextContent`，内容是 `json.Marshal` 的结果。
- 用 go-sdk 的泛型 `mcp.AddTool` 时，`Out` 类型不要用结构体（会生成 `outputSchema` 并塞 `structuredContent`，平台不消费）。统一用 `mcp.AddTool(server, tool, func(ctx, req, in In) (*mcp.CallToolResult, any, error)` 并自己构造 Content。
- 大结果在服务端截断：diff 超过 64 KiB、搜索超过 200 条、日志尾部按 `tail_bytes` 限长。截断时在 JSON 里加 `"truncated": true` 与 `"total": N`。

## 6. 不暴露的东西

- 健康检查、配置、登记工作区、改权限：全部走面板 `/api/*`，不进 `tools/list`（平台要求省略元工具）。
- 任何读取或转发用户 prompt / 对话历史的能力。
- 任何调用其他 AI Agent 或模型 API 的能力。

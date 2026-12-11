# HANDOFF

Antigravity 额度用尽时切到 Gemini 网页端接着干。切换本身是手动的（额度只有 Antigravity 自己知道），本项目负责让交接**不丢上下文**。

设计原则：只依赖仓库里公开的文件，不读 Antigravity 的私有会话存储（格式无文档，随时会变）。

## 1. Antigravity 的发现规则（已核实）

来源：[Customization discovery](https://antigravity.google/docs/customization-discovery)

Antigravity 从两个作用域读定制内容：

- **工作区**：项目里的 `.agents/` 目录，加上 `AGENTS.md` 与 `GEMINI.md`。会检查工作区文件夹及其到仓库根的每一级父目录。
- **个人**：`~/.gemini/config/`，加上 `~/.gemini/AGENTS.md`、`~/.gemini/GEMINI.md`。

`.agents/` 内被自动识别的布局（**只扫一层**）：

| 类型 | 路径 |
|---|---|
| 规则 | `rules/*.md`、`AGENTS.md`、`GEMINI.md` |
| 技能 | `skills/<name>/SKILL.md` |
| 自定义 Agent | `agents/<name>.md` 或 `agents/<name>/agent.md` |
| MCP 服务器 | `mcp_config.json` |
| 钩子 | `hooks.json` |

另外也识别名为 `.agent/`、`_agents/`、`_agent/` 的目录。新项目用 `.agents/`。

规则文件（`rules/*.md`）**必须**以 YAML frontmatter 开头并设置有效的 `trigger`；`AGENTS.md` / `GEMINI.md` 不需要 frontmatter。

### 对本项目的直接影响

`.agents/handoff.md` **不会被 Antigravity 自动加载**——它既不是 `rules/*.md`，也不是 `AGENTS.md` / `GEMINI.md`。所以：

- 交接内容由**桥接器工具显式读写**（`read_handoff` / `write_handoff`），不依赖自动注入。
- "何时该更新交接"写进项目根的 `AGENTS.md`（每级都会读、无需 frontmatter），这样 Antigravity 每次都知道这条约定。
- 规则文件若要按条件触发，放 `.agents/rules/handoff.md` 并带 frontmatter。

Antigravity 在每轮对话前重新读取规则和技能，所以新增或修改的规则**下一条消息就生效**，不需要重启。

## 2. 交接文件

路径：`<工作区根>/.agents/handoff.md`（纳入版本控制，团队可见）。

格式（固定小节，便于模型解析）：

```markdown
# Handoff

<!-- 由 write_handoff 工具维护；也可由 Antigravity 按 AGENTS.md 规则手写 -->

## Goal
一句话说明当前任务的目标。

## Done
- 已完成的事项（带关键文件路径）

## Next
- 下一步要做的事，按顺序

## Blockers
- 卡住的地方、已尝试过的方案、失败原因

## Verify
- 验证命令（可直接复制执行）

## Files
- 与任务直接相关的文件路径（绝对路径或相对仓库根）

## Updated
2026-12-09T14:30:00+08:00 by antigravity
```

约束：

- 全文建议 ≤ 150 行。写多了模型读起来浪费上下文。
- `Files` 只列真正相关的，不要列目录树。
- `Verify` 必须是可执行的命令，不要写"跑一下测试"。
- `Updated` 记录来源（`antigravity` / `gemini` / `bridge`）和时间，方便判断新鲜度。

## 3. 桥接器提供的交接工具

| 工具 | 权限键 | 行为 |
|---|---|---|
| `workspace_status` | `read` | 分支、脏文件、最近提交、交接文件是否存在、可用任务名 |
| `read_handoff` | `read` | 返回交接文件内容与 `state`；不存在时说明如何创建（不是错误） |
| `write_handoff` | `write` | 整体覆写交接文件（走 `write` 审批）。因为这是仓库内文件，diff 会显示在审批卡上 |

`write_handoff` 归在 `write` 权限键下，和普通文件写入一样需要审批——交接内容会进版本库，不该静默写入。

### 已实现的行为（与上面 §2 的格式对应）

- **路径固定**在 `.agents/handoff.md`；`.agents` 不存在时由工具创建。模型不能选别处写，否则下一个
  会话不知道去哪读。
- **小节固定**：`## Goal / Done / Next / Blockers / Verify / Files` 缺一即拒，列出缺哪节并附模板。
  标题只在行首、且**不在围栏代码块里**才算——否则一段示例就能满足校验。
- **`## Updated` 由工具写**：时间戳是真的（模型不能声称一个它没有的新鲜度），来源标签截断到一行
  并剥掉 `#`、反引号等标记字符。标签落在一份被下一个会话当作指令读的文件里，不能自己造标题。
- **审批卡只有"允许这一次"与"拒绝"**：交接说明整体被替换，"以后都允许"会让主人看不到下一个会话
  被告知了什么。
- **已有说明且未设 `overwrite` 时拒绝**：上一个会话写的内容不能被默认覆盖。
- `read_handoff` 返回的 `state` 传给 `write_handoff` 的 `expected_state`，说明在两次调用之间被改过
  就会被拒绝，附当前内容供模型合并。

## 4. 项目根的 AGENTS.md 规则

把下面这段加到**目标项目**的 `AGENTS.md`（不是本仓库）。Antigravity 和 Gemini 网页端都会读到它。

```markdown
## 跨工具交接（Antigravity ↔ Gemini 网页端）

本项目可能在两个助手之间切换：Antigravity（额度用尽时）与 Gemini 网页端（经 Cyrene Bridge 的 MCP 工具访问本机）。

- 交接文件是 `.agents/handoff.md`，格式见该文件现有小节。
- **收尾时更新**：完成一个任务阶段、遇到额度/时间限制、或用户表示要切换时，调用 `write_handoff`（或直接编辑该文件）更新 Goal / Done / Next / Blockers / Verify / Files / Updated。
- **开工时先读**：用户说"继续"、"接着上次"、"恢复"时，先调用 `workspace_status` 和 `read_handoff`，再决定下一步；不要凭记忆或猜测。
- 交接内容写给"没有上下文的另一个助手"：写清目标、已做、下一步、卡点、验证命令、相关文件。不要写对话过程。
- 保持简短（≤ 150 行）。交接文件不是日志。
```

## 5. 切换流程

### 5.1 从 Antigravity 切到 Gemini

1. 在 Antigravity 里收尾或感觉额度吃紧时，让它更新 `.agents/handoff.md`（规则会提示它）。
2. 确认工作区状态干净或至少明确知道脏在哪：`git status`。
3. 打开 Gemini 网页端 → 设置 → Gemini Apps Developer Mode → 选中的应用。
4. 新建会话，粘贴面板"复制继续提示词"生成的文本（以 `@应用名` 开头，因为 Gemini 不会自动把自定义 MCP 应用挂到新会话）。
5. 模型先调 `workspace_status` + `read_handoff`，然后接着干。

### 5.2 从 Gemini 切回 Antigravity

1. 让 Gemini 更新交接文件（server instructions 里有同样的约定）。
2. 在 Antigravity 里说"读 `.agents/handoff.md` 接着干"。

### 5.3 面板的"复制继续提示词"（已实现）

面板「交接」区选工作区后点「生成继续提示词」，文本先显示在文本框里再复制——主人读到自己正要
粘贴的东西，而不是相信一个按钮。生成形如：

```text
@Cyrene Bridge
请接着做 <项目名> 上次没做完的任务。

先调用 workspace_status 和 read_handoff 了解当前状态与交接说明，
再决定下一步。写操作、删除与命令执行会在本机面板里逐次审批。
```

### 5.4 面板的"安装交接规则"（已实现）

`POST /api/handoff/rules` 把 §4 的那段规则**追加**到 `<工作区>/AGENTS.md`：

- **绝不覆盖**已有内容——文件属于项目。
- 文件里已有标记（`<!-- cyrene-bridge:handoff-rules -->`）则不重复添加，并如实报告"没有添加"。
- 路径经路径守卫解析：指向工作区外的 `AGENTS.md` 链接会被拒绝（否则这个端点就成了往任意可写文件
  追加内容的入口）。
- 超过 1 MiB 的文件不动，让主人手工加。
- 走面板会话 + CSRF + 同源 Origin，与改权限同级。

## 6. 为什么不自动化切换

- Antigravity 的额度状态没有公开接口可查。
- 读取它的会话存储等于依赖私有格式。
- 手动切换的成本很低（复制一段提示词），而自动化误判的代价是打断正在进行的工作。

额度感知的自动化留给以后：真要做，也是让 Antigravity 在规则触发时把交接写好（这一步已经覆盖），切换动作仍由人决定。

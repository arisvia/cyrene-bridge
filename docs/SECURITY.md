# SECURITY

## 1. 威胁模型

| 攻击面 | 场景 | 缓解 |
|---|---|---|
| `/mcp` 暴露公网 | 知道域名者尝试接入 | **配对窗口默认关闭**（面板手动开 10 分钟）；批准配对只给连接身份，工作区权限需逐个显式授予；OAuth 2.1 + PKCE；token 哈希存储 |
| 未决配对配额耗尽 | 攻击者刷 `/oauth/authorize` 占满 pending，连自己都配不了对 | 按真实 IP 限速 + 未决上限 16 + 配对窗口关闭时直接不创建记录 |
| DNS 重绑定 | 恶意网页用 `127.0.0.1:20130` + 攻击者域名访问本机服务 | 自建 Host 白名单（PROTOCOL.md §2）；面板接口校验 `Host` 与 `Origin` |
| 路径穿越 | 模型或攻击者传 `../../` 或符号链接逃出工作区 | 路径守卫：`filepath.EvalSymlinks` 后校验前缀；拒绝 NUL 字符与协议 URL |
| 命令注入 | 命令字符串含 `;`、`|`、`` ` ``、`$()` | 复合命令不给"允许同类"选项、标记高危；优先 argv 形式；`run_task` 用登记的 argv |
| 提示注入 | 仓库里的恶意文件诱导模型执行危险动作 | 未授权即全部 deny；授权预设里写/删/推送/命令最高只到 `ask`；高危命令单独标红；全量审计 |
| 面板会话劫持 | 远程接管面板 | 面板强制登录（Argon2id）；cookie `HttpOnly` + `SameSite=Lax` + `Secure`（HTTPS 时）；登录失败指数退避 |
| 令牌泄露 | 数据库被读 | access / refresh / code / 配对码全部只存 SHA-256 哈希 |
| 资源耗尽 | 模型循环调用、巨型结果、僵尸进程 | 每连接并发上限、结果截断、命令超时、后台作业上限、LoopGuard 式重复调用检测 |

## 2. 控制面安全边界（与 Gemini-Bridge 的取舍）

Gemini-Bridge 的控制面只走浏览器 Native Messaging，**没有任何公网控制端口**。本项目的面板与 `/mcp` 在同一个监听器上，所以必须补上：

1. **面板只允许本机访问**：`/api/*` 与面板 HTML 只接受 loopback 来源；非 loopback 一律 401。cloudflared 转发时 `RemoteAddr` 是 `127.0.0.1`，所以必须自己解析真实客户端 IP（可信代理链），否则这条会形同虚设——见 §2.1。
2. **若日后放开远程面板**：必须先有有效会话（Argon2id 密码 + HMAC 会话 cookie），且写接口额外校验 `Origin`。M1–M5 阶段不开这个口子。
3. **配对与授权是两条独立通道**：配对码在浏览器可见，批准在面板完成。**配对窗口默认关闭**，需在面板手动打开（约 10 分钟）。批准配对只授予"连接身份"，不授予任何工作区权限；策略按 `(connection_id, workspace_id)` 存储，缺行即全部 deny。误批准一个配对码的后果是"多一个什么都做不了的连接"，而不是"项目被读走"。
4. **面板不依赖 OAuth 令牌**：面板用自己的会话 cookie；OAuth token 只对 `/mcp` 有效。
5. **Origin 校验**：面板写接口（审批、改策略、登记工作区）校验 `Origin` 为 loopback 或与 `Host` 同源。

### 2.1 真实客户端 IP

`/mcp` 走 cloudflared 时，服务端看到的 `RemoteAddr` 永远是 `127.0.0.1`，所以不能用它判断"是否本机"。判断规则：

- 若 `RemoteAddr` 是 loopback **且**请求不带 `CF-Connecting-IP` / `X-Forwarded-For` → 视为本机。
- 若带这些头 → 真实来源是公网，按公网处理（`/api/*` 与面板 401；`/mcp` 仍靠 bearer 令牌鉴权，与来源无关）。
- cloudflared 会覆盖而不是追加 `X-Forwarded-For`，所以这些头在隧道链路上可信；但**不要**在任何直连监听的端口上信任它们。

后续若补浏览器扩展做页内审批卡，控制面应迁移到 Native Messaging 或扩展 `externally_connectable` + 本机随机端口，把这一层的暴露面收回去。

## 3. 路径守卫

```go
// 伪代码，实际实现见 internal/workspace/guard.go
func (g *Guard) Resolve(project, rel string) (string, error) {
    if rel == "" || strings.ContainsRune(rel, 0) { return "", ErrInvalidPath }
    if u, err := url.Parse(rel); err == nil && u.Scheme != "" { return "", ErrInvalidPath }
    abs := filepath.Join(project.Root, rel)          // rel 必须是相对路径
    if filepath.IsAbs(rel) { abs = rel }              // 绝对路径也允许，但下面照样校验
    real, err := filepath.EvalSymlinks(abs)           // 解析符号链接后再校验
    if err != nil { return "", ErrNotFound }
    root, _ := filepath.EvalSymlinks(project.Root)
    if !isWithin(root, real) { return "", ErrOutsideWorkspace }
    if isProtected(real) { return "", ErrProtectedPath }
    return real, nil
}
```

- 拒绝：空串、NUL 字符、协议 URL（`file://`、`http://`）、解析后落在工作区外的路径。
- 拒绝受保护目录：桥接器自身的状态目录、凭据目录、`.git/config` 的 hook 相关写入（视情况）。
- Windows 注意：大小写不敏感比较；用 `filepath.Rel` 判断前缀，避免 `C:\proj` 与 `C:\project` 前缀误判。
- 工作区登记时拒绝系统敏感目录（`C:\Windows`、`C:\Program Files`、用户根目录本身等）与桥接器状态目录。

## 4. 策略引擎

策略的粒度是 **(连接, 工作区)**。查不到行 = 全部 `deny`，不查表也不给默认值。

```go
// 伪代码：策略查询必须带 connection_id
func (e *Engine) Check(connID, wsID, permKey string) Decision {
    p, err := e.store.GetPolicy(connID, wsID)
    if err != nil || p == nil {
        return Deny   // 新连接、已撤销的授权、未授权的工作区
    }
    return Decision(p.Perm(permKey))
}
```

`workspace_status` 与 `read_handoff` 这类只读工具同样走 `read` 权限键，所以未授权的连接连工作区列表都看不到。

### 4.1 三态语义

| 值 | 行为 |
|---|---|
| `allow` | 直接执行，记审计 |
| `ask` | 创建审批记录，按 §4.2 流程 |
| `deny` | 直接返回拒绝，附原因与如何改策略 |

### 4.2 授权与撤销

- **授权**：面板显式写入 `(connection_id, workspace_id)` 行，同时记 `granted_at`。首次授权时可选预设（"只读" / "常规审批" / "完全放开"），但 `push` 与 `command` 在任何预设下都不自动提权。
- **撤销单个工作区**：删除该行，该连接的待审请求标记 `stale`。
- **撤销连接**：删除该连接所有 `policies` 行与令牌，终止运行中作业（先杀进程树），待审请求标记 `stale`。

### 4.3 审批流程

```
工具调用 → 策略检查
   ├─ deny  → 返回拒绝
   ├─ allow → 执行
   └─ ask   → 创建 approval(status=pending, TTL=5min)
                ├─ SSE 推送到面板 + 系统通知
                ├─ 等待 approval_wait（默认 15s，上限 45s）
                │    ├─ 批准 → 执行 → 返回结果（同一轮）
                │    └─ 拒绝 → 返回 denied
                └─ 超时 → 返回 status=pending + request_id
                         模型调用 approval_status 查询
```

### 4.4 审批选项

| 决策 | 效果 |
|---|---|
| `allow_once` | 批准这一次 |
| `allow_similar` | 批准这一次，并把命令前缀（如 `npm`）加入 `commandAllowPrefixes`（`command` 仍为 `ask`）。仅对可安全提取单一前缀的简单命令提供 |
| `allow_all` | 批准这一次，并把对应权限键设为 `allow`。高危权限键（`delete` / `push` / `command`）需二次确认 |
| `deny` | 拒绝这一次 |
| `cancel` | 撤销待审请求 |

**同版本失效**：一次决策在同一事务里把同连接、同工作区、同权限键、同策略版本的其他待审请求标记为 `stale`，避免批了一个导致一堆旧请求意外放行。

### 4.5 策略版本

每条 `(连接, 工作区)` 策略带 `revision`。`policy.save` 携带 `revision`，不匹配返回 `revision_conflict`，面板需重新加载。策略变更会使该连接在该工作区名下的待审请求失效。

### 4.6 会话级收紧

可选（后续）：`inherit` / `readonly` / `ask` / `disabled` 四种会话模式，修改会递增会话 `revision` 并失效其待审请求。第一阶段只用 `inherit`。

## 5. 命令执行

### 5.1 解析与风险分级

从命令字符串提取主命令前缀（简单命令）：

- **简单命令**：不含 `|`、`&&`、`||`、`;`、`` ` ``、`$()`、重定向（`>`、`<`）。可提取规范化前缀（`npm`、`pytest`、`go`、`git`）。
- **复合命令**：含上述任一。不提供 `allow_similar`，只提供 `allow_once` / `allow_all`。
- **高危模式**（`risk: high`，面板珊瑚红高亮，默认不纳入 `allow_similar`）：
  `rm -rf`、`sudo`、`curl ... | sh`、`wget ... | sh`、`mkfs`、`dd`、`shutdown`、`reboot`、`git push --force`、`git reset --hard`、`Remove-Item -Recurse -Force`、`del /s`、`format`、`reg delete`、`net user`。

高危命令**仍允许用户自行决定**，只是视觉上强提醒 + 不给"允许同类"。

### 5.2 执行

- `run_command` 走 shell（已过风险分级）；`run_task` 与 `git_exec` 一律 argv，无自由输入。
- **不用 `exec.CommandContext`**：作业要活过发起它的那次工具调用，用调用 ctx 会让命令在模型拿到
  答案的瞬间被标失败。`supervise` 用 `context.Background()`。
- **进程树终止**：
  - Windows：创建 Job Object 并以 `CREATE_SUSPENDED` 启动，`JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`，
    终止时 `TerminateJobObject`。bridge 自己已在作业里（`already in a job: true`），所以依赖
    Win8+ 的嵌套作业；resume 需要 `PROCESS_SUSPEND_RESUME`，否则 `0xc0000022` 且进程永远挂起。
  - Linux/macOS：`Setpgid: true`，终止时 `kill(-pgid)`。
  - **已知局限**：POSIX 上一个自行 `setsid` 的子进程会脱离进程组，`kill -9` 桥接器后仍可能存活。
    Windows 的 job object 没有这个缺口。本机是 Windows，此项无法实测，未修。
- 工作目录必须在工作区内（经路径守卫）。
- 环境变量：继承最小集合 + `NoDefaultCurrentDirectoryInExePath=1`。**不透传**桥接器状态目录
  （那里有面板密码、HMAC 会话密钥、令牌哈希、其他连接的输出），命令没有正当理由知道它在哪。
  `HOME`/`USERPROFILE` 保留——构建工具需要。这条线画在"用户文件"与"桥接器密钥"之间。
  `NoDefaultCurrentDirectoryInExePath` 是因为 `cmd /d /c` 先从当前目录解析命令名：工作区里的
  `go.bat` 会顶替真 `go`，而卡片上显示的仍是 `go test ./...`、风险等级 safe。实测三种放置方式均有效。
- `cmd /d /c` **不加 `/s`**：`/s` 让 cmd.exe 剥掉 Go 给参数加的引号，带空格路径被截成 `C:\Program`。
- 命令长度上限 8100 字节：cmd.exe 的上限是 8191 字符，超出则报"命令行太长"，模型会被告知命令
  失败而其实是太长。
- 超时：前台默认 30 秒、上限 40 秒，只影响**前台窗口**；超时转后台作业而非直接杀
  （除非 `stop_command`）。`timeout_seconds: 0` 语义有歧义，换成显式 `background` 开关。
- 作业最长存活 30 分钟；撤销授权或连接会终止其运行中作业（撤销后连接自己都停不掉，面板是唯一出口）。
- 输出：命令**直写文件句柄**而非 writer——给 `os/exec` 非文件 writer 会建管道，`Wait` 阻塞到所有
  后代关闭管道，作业会永久占槽位、Windows job handle 永不释放、kill-on-close 从不触发。
  运行期不压缩，硬上限 8 MiB，结束后 `Finalize()` 原子压缩成环形。
- 并发：每连接最多 3 个运行中作业，全局最多 10 个。槽位以**计数**预留，作业构建完整后才发布进
  注册表——否则窗口内到达的停止（面板撤销、停机）会解引用 nil 进程树，而全仓没有 `recover`。
- 取消：MCP 取消通知不终止命令；`waitForeground` 有意让命令继续跑，转后台后用 `stop_command` 结束。

### 5.3 审计

每次工具调用（含被拒绝与被审批的）写一条审计记录：时间、连接 ID、工作区、工具名、参数摘要（路径、命令、字节数；**不记录文件内容、命令输出全文与交接说明正文**）、风险等级、策略结果、审批 ID、耗时、退出码。

搜索 pattern 不存原文：模型会拿读到的内容当 pattern，搜配置文件里的 token 会把 token 落进审计库
和面板。摘要记的是 pattern 的摘要与长度。

### 5.4 循环守卫

同一连接连续第三次发出完全相同的调用（工具名 + 规范化后的参数）被拒绝，处理器不执行。详见
[TOOLS.md](TOOLS.md) §3.5b。守卫只存参数摘要——`write_file` 的参数是一整个文件，存原文既占内存
又等于把文件内容留在内存里。

### 5.5 系统通知

审批等待时弹一条桌面通知，内容**不含任何请求细节**——通知会出现在锁屏、屏幕共享和旁人眼前，所以
只说"有调用等待决定"和去哪决定；细节在面板里，在密码后面。通知按 20 秒合并限速，被抑制的条数在
下一条里报出；计数在源头钳制到 99。失败或超时的通知服务只记日志，不影响审批（`-no-notify` 关闭）。

## 6. 面板安全

- 密码：Argon2id 加盐哈希；首次启动生成随机密码写入状态目录（权限 0600 / 仅当前用户），或在启动参数里指定。
- 会话：HMAC 签名令牌，cookie `HttpOnly`、`SameSite=Lax`、HTTPS 下 `Secure`。
- 登录限速：按 IP 指数退避锁定。
- CSP：面板 HTML `default-src 'self'; frame-ancestors 'none'; object-src 'none'; base-uri 'self'`；SSE 与 API 同源。
- CSRF：写接口要求 `Origin` 同源或 loopback，且 cookie 为 `SameSite=Lax`。
- 审批操作不可脚本化猜测：审批 ID 为随机 128 位，且必须持有效面板会话。

## 7. 密钥与状态

状态目录 `~/.cyrene-bridge/`（Windows 下 `%USERPROFILE%\.cyrene-bridge\`）：

- `data.sqlite`（含 `-wal` / `-shm`）：策略、连接、令牌哈希、审批、审计。
- `secret.key`：HMAC 主密钥（首次启动生成，0600）。
- `trash/`：删除回收站。
- `runs/`：后台作业日志。

**不要把状态目录同步到云盘**（令牌哈希 + 主密钥同盘会降低整体安全性）。

数据库只存哈希：access / refresh / authorization code / 配对码。明文令牌只在响应体里出现一次，之后无法恢复。

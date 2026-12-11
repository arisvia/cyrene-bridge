# REVIEW

每个里程碑实现完成后的独立代码审查记录。每轮两个审查者（安全 / 正确性），只读审查、逐条给证据，
由实现者修复后交下一轮复审。

**审查者只读**：不改仓库文件、不在仓库内跑 `go test` / `go mod tidy`，scratch 放 `.cache/review/`。

**结论**：M1–M5 全部经过两轮审查。第一轮的 Critical / High 均已修复且经复审确认有效。
Gemini 网页端实连仍待用户操作。

| 里程碑 | 安全审查 | 正确性审查 | 修复提交 |
|---|---|---|---|
| M1 | 6 High / 6 Medium | 2 P0 / 5 P1 / 2 P2 | `dfdd944`、`1e38b67` |
| M2 | 16 条 | 18 条 | `b3ca8aa`、`53d9104`、`bc4c5f7` |
| M3 | 19 条 | 20 条（4 High，均已实测复现） | `cb49283`、`85998f6`、`e814066`、`a6fe28a` |
| M4 | 17 条（2 Critical / 4 High） | 1 崩溃 + 测试盲区 | `e63cebb`、`6c1a587` |
| M5 | 见 §M5 | 见 §M5 | 本里程碑 |

---

# M1 审查

M1 实现完成后的独立代码审查记录。两轮，每轮两个审查者（安全 / 正确性），只读审查、逐条给证据，
由实现者修复后交下一轮复审。

**结论**：第二轮复审确认第一轮的 Critical / High 全部修复有效，未引入新的高危问题。

## 为什么需要它

M1 交付时的验证是自测脚本（81 项）+ `go test` + Inspector 握手，全绿。但这些测试与被测代码出自同一套假设，
两份审查都指出它们漏掉了真实缺陷：

- `store.Policy` 缺 JSON tag → 面板授权 UI 永远显示"未授权"，而自测从不检查 `/api/status` 的字段名，81 项全绿。
- 面板只检查"请求来自本机"、没有任何鉴权 → 自测脚本自己就是从 loopback 调用 `/api/*`，把这个前提当成了正确行为。

所以自测全绿不等于链路没问题。修复后自测补了对应的形状断言（现为 92 项，0 跳过）。

## 第一轮发现

### Critical

| # | 问题 | 修复 | 验证 |
|---|---|---|---|
| C-1 | 面板无任何鉴权：本机任意进程一条 `curl` 即可授予工作区读权限、撤销连接、登记工作区 | 新增 `internal/panel/auth.go`：Argon2id 密码、HMAC 会话 cookie、CSRF 令牌；写操作要求 `X-CSRF-Token` 头 + 精确同源 `Origin`；登录失败指数退避 | 自测第 0 节：无会话 401、缺 CSRF 403、跨站 Origin 403；`curl` 复现由 200 变为 401 |
| H-1 | Host 白名单只保护 `/mcp`，面板 API 与 OAuth 端点裸露 → DNS rebinding 可读写控制面 | 提升为全局中间件 `hostAllowlist(cfg, …)`，作用于所有路径 | 自测第 13 节：伪造 Host 访问 `/api/status`、`/api/pairing/open`、`/oauth/token` 均为 421 |

### High

| # | 问题 | 修复 | 验证 |
|---|---|---|---|
| H-2 | `workspace_status` 调 git 继承完整环境，并执行仓库 `.git/config` 指定的 `core.fsmonitor` → clone 一个恶意仓库再查状态即任意代码执行 | `internal/mcpserver/git.go`：最小环境（不透传桥接器密钥）、`GIT_CONFIG_GLOBAL`/`NOSYSTEM` 指向空设备、`-c core.fsmonitor=false -c core.hooksPath=… -c core.sshCommand= -c include.path=` | 复审确认三项均生效；`safe.directory=*` 的取舍见下 |
| H-3 | `/oauth/revoke` 无客户端认证、无限速，且撤销不清理 `policies` | 要求 `client_id` 且 token 必须属于该 client；加限速；`RevokeClient` 级联删除策略并把待审置 stale | 复审确认 |
| H-4 | `connection_id` 由客户端可控的 PKCE `code_verifier` 派生 → 复用 verifier 的第二次配对静默继承旧授权，破坏"零权限起步" | 改由服务端随机 refresh token 派生（与 PROTOCOL.md §4.5 一致） | 复审确认；`TestConnectionIDIsStableAndOpaque` 仍通过 |
| H-5 | 批准后并发轮询同一配对码可签发多个授权码（读-判-写非事务，两处 DELETE 吞错） | 新增 `store.ConsumeApprovedPending`：`DELETE … RETURNING` 单语句原子认领 + 同事务插入 code | 复审确认单写者连接下原子 |
| H-6 | 关闭配对窗口不清理未决记录 → 窗口开启期间被占满的 16 个配额在关窗后仍占用，主人自己配不了对 | `ClosePairingWindow` 在同一事务内作废所有未批准请求 | 复审确认 |

### Medium

| # | 问题 | 修复 |
|---|---|---|
| M-1 | 限速 key 直接用未校验的 IP 字符串（可伪造绕过限速），map 无容量上限 | `util.ClientIP` 校验 `net.ParseIP`，非法值归入单一桶；`allow()` 加 `maxRateLimitKeys` 与淘汰 |
| M-2 | 面板 Origin 允许任意 loopback 端口、空 Origin 放行 → 本机其他端口上的网页可跨站操作面板 | 只接受精确的 `http://{127.0.0.1,localhost,[::1]}:<port>`；空 Origin 与 `null` 拒绝 |
| M-3 | 工作区登记对系统目录只做**相等**比较，`C:\Windows\System32` 可登记；未拒绝 UNC/设备路径 | 改为包含判断；拒绝 `\\server\share`、`\\.\device`、`\\?\` 前缀；盘符根仅相等判断 |
| M-4 | `/mcp` 无请求体上限（SDK 默认不限），`/oauth/token`、`/oauth/revoke` 同样 | `MaxRequestBodyBytes: 1<<20`；两个表单端点 `MaxBytesReader(16<<10)` |
| M-5 | `/oauth/token` 无限速；错误文案可枚举已注册 client | 加限速；`invalid_client` 文案统一 |
| M-6 | SSE 无连接数上限、无生命周期上限 | `maxSubscribers = 8`，超限 429；单连接最长 30 分钟 |

### 正确性

| # | 问题 | 修复 |
|---|---|---|
| P0-1 | `store.Policy` 缺 JSON tag → 面板授权 UI 永远显示"未授权"，与库里的真实策略不符 | 加 snake_case tag；自测新增两条字段形状断言 |
| P0-2 | `ValidRedirectURI` 只做前缀匹配，放行 `/r/`、`/r/../x`、`/r//x`、`/r/%2e%2e/x` | 逐段校验，拒绝空段、`.`、`..` 与 `RawPath` 不一致；测试补 7 个用例 |
| P1-3 | `handlePairingReject` 把数据库错误伪装成 404 | 区分 `sql.ErrNoRows`（404）与其他错误（500） |
| P1-5 | 优雅停机不关闭 SSE → 每次带面板的 Ctrl-C 卡 10 秒并以非零码退出 | `Broadcaster.Close()`；`run()` 先关 SSE，超时后 `srv.Close()` 并返回 nil |
| P1-7 | `ServePage` 在 `-dashboard` 读取失败时静默回退内嵌页 | 记录错误并返回 500 |
| P2-2 | `policy.Engine.Check` 是死代码（构造了却不用），判定逻辑在两处漂移 | `handleWorkspaceStatus` 改为经由策略引擎 |
| — | 自测脚本的假阳性断言（恒真）与"跳过却仍报全绿" | 改为形状断言；`skip()` 单独计数并默认 exit 2 |
| — | 清理漏了过期的 pending 审批与已结束的 jobs | `Cleanup` 补两条语句，并让每条语句显式带自己的截止时间 |

## 第二轮复审

两个审查者逐条验证第一轮的修复，并寻找新引入的问题。

**确认有效**：面板会话（令牌无法伪造或延长、cookie 属性、CSRF 绑定、Origin 精确匹配）、
全局 Host 白名单、连接身份派生、`ConsumeApprovedPending` 的原子性、`ClosePairingWindow`、
`RevokeClient` 的级联清理、`ClientIP` 校验、限速上限、各端点的 body 上限、`Policy` 的 JSON tag。

**复审发现并已修复**：

| # | 问题 | 修复 |
|---|---|---|
| R-1 | **git alias 可导致任意命令执行**：`hardenedGitArgs` 覆盖了 `core.fsmonitor`/`hooksPath`/`sshCommand`/`pager`，但没覆盖 `alias.*`；以 `!` 开头的 alias 通过 shell 执行，而 git 在任何其他设置之前先展开 alias | 对本包调用的三个子命令加 `-c alias.<cmd>=`；新增 `git_test.go`，用真实恶意仓库验证 `fsmonitor` 与 alias 都不执行 |
| R-2 | `-c include.path=` 让 git 直接 fatal（"relative config includes must come from files"），**工具实际不可用**；且它对多值配置项只覆盖一个值，本来就不是边界 | 删除该参数，注释说明为什么不用它 |
| R-3 | 登录退避的窗口一过期就清零失败计数 → 对弱 `-password` 等于无速率限制（每 5 分钟可无限重试） | 失败计数改为累计，只有成功登录才清零；退避上限 15 分钟；新增 `auth_test.go` 验证计数不因时间流逝而重置 |
| R-4 | `Broadcaster.Close()` 没有终止语义：停机窗口内到达的 `GET /api/events` 仍能拿到一个永不被关闭的 channel，把 `Shutdown` 拖到超时 | 加 `closed` 标志，`Close` 后 `Subscribe` 返回 nil；新增 `events_test.go`（含并发交错与 `-race`） |
| R-5 | `ValidRedirectURI` 用 `u.Path[3:]` 硬编码偏移，与前缀判断耦合；`RawPath` 判定过严，会拒绝 `%2D`（`-`）这类语义等价的合法回调 | 从实际匹配到的前缀切片；只拒绝改变分隔符语义的 `%2F`/`%5C`；测试补 8 个用例 |
| R-6 | `ApprovePairing` 可重复批准同一配对码，第二次会重置 3 分钟取码窗口 | 加 `approved = 0` 条件，二次批准返回 404 |
| R-7 | 自测脚本的 Windows 路径泄漏断言 `\\\\` 实际匹配两个字面反斜杠，对真实路径恒为"未泄漏"（漏报） | 修正正则，并新增一条"检测器对已知坏输入必须触发"的自检 |
| R-8 | `-host` 允许非 loopback：一旦绑定到 LAN，代理头可被伪造，配对请求能伪装成本机来源 | `Validate()` 拒绝非 loopback 的 `-host` |
| R-9 | 死代码：`joinWorkspace`、`InsertCode`、`mcpserver.HostAllowlist`（已被全局中间件取代） | 删除；面板的裸 SQL 收进 `store.PendingKeyForRequest` |

## 未修复项（已记录，留给后续里程碑）

| # | 问题 | 计划 |
|---|---|---|
| P1-1 | `ListConnections` 的 `first_seen` / `last_seen` 由 `expires_at` 反推，refresh 延长后语义失真 | M2 加 `created_at` 列 |
| P2-3 / P2-4 | access + refresh 分两次插入，非原子；失败时可能留下孤儿 access token | M2 合并为单事务 |
| P2-5 | `client_secret_post` 与 Basic Auth 的分派不严格，元数据未声明 `client_secret_basic`；该分支零测试 | M2 补测试并按注册方法分派 |
| P2-9 | `handleStatus` 对每个连接重复查询策略（N+1） | M2 用单条 JOIN |
| P3-1 | 未使用的导出符号（`CountConnections`、`config.ApprovalWait`） | 随 M2/M3 清理 |
| — | `git.go` 的 `safe.directory=*` 放宽了 git 所有权检查 | 保留：`workspace_status` 需要在非仓库属主下工作。执行向量已由 `-c` 列表逐个关闭并有测试覆盖；M4 引入 `git_exec` 时必须重新核对新增子命令的 alias 与 `-c` 覆盖 |
| — | 限速桶在 8192 个 key 全未过期时会淘汰最接近过期的桶，可被大量源 IP 稀释 | 全局限速（`register-global`）用固定 key 不受影响；M2 给全局 key 加保护 |

## 复现审查

```bash
# 代码层面的检查
gofmt -l . && go vet ./... && go test -race ./...

# 链路层面的回归基线（面板密码必填）
SELFTEST_PANEL_PASSWORD='<面板密码>' \
SELFTEST_WORKSPACE='C:/Code/cyrene-bridge' \
SELFTEST_DB='<状态目录>/data.sqlite' \
node scripts/m1-selftest.mjs http://127.0.0.1:20130

# 公网链路
node scripts/m1-selftest.mjs https://bridge.zzkaho.cloud
```

自测脚本缺 `SELFTEST_WORKSPACE` 或 `SELFTEST_DB` 时以 exit 2 结束并说明跳过了什么，
不会把"部分覆盖"报成全绿；确实要跑部分覆盖时设 `SELFTEST_ALLOW_SKIPS=1`。


---

# M2–M4 审查

三个里程碑的审查记录已归档到提交信息里（`git show <hash>`），此处只留每轮最要紧的一条与它的验证方式。
完整清单见对应提交的正文。

## M2（只读工作区工具 + 路径守卫）

- **安全 16 条**：最要紧的是路径守卫必须**先做词法包含判断再解析链接**——否则工作区外的"存在"与
  "不存在"返回不同错误，模型就能探测本机任意路径是否存在。
- **正确性 18 条**：变异测试发现 **15 个变异体存活**（夹具两个 `.go` 都匹配 `*.go`；符号链接测试用
  目录链接而 `WalkDir` 本就不跟随）。记为遗留项。

## M3（写工具 + 回收站 + git + 审批引擎）

- **安全 19 条**：`git_exec` 用**白名单而非黑名单**——git 有近百个子命令，`bisect run` / `difftool` /
  `mergetool` / `gui` / `daemon` 会执行程序，任何仓库 alias 都经 shell 展开。
- **正确性 20 条，4 条 High 均已实测复现**：
  - `git diff --no-index -- ../outside.txt README.md` 在只读权限下输出 `-SECRET-OUTSIDE`
  - `gpg.program` + `commit.gpgsign` 让 `git commit` 执行仓库配置的程序（写出 `pwned2.txt`）
  - `allow_all` 先失效其他请求再记录决定 → 自己被标 stale，返回 409 且授权已扩宽但变更从未执行
  - 两条执行路径都检查 `res.IsError` → `FailExecution`

## M4（命令执行）

- **安全 17 条，2 条 Critical 均已实测确认**：
  - `allow_similar` 记录首词 + "安全"列表含所有解释器与文件读取器 = 永久免审 RCE。实测记录前缀后
    `python -c`、`node -e`、`go run`、`make`、`type C:\Users\me\.ssh\id_rsa`、`cat /etc/shadow`、
    `git push`、`find -exec` **全部零卡片执行**。改为参数级白名单 + `MatchesPrefix` 重新 `Analyse`
    后整体比较前缀；修复后 9 个危险命令全部出卡片，仅 `go test ./...` 免审。
  - `CYRENE_BRIDGE_STATE_DIR` 交给每个命令（目录含明文面板密码、HMAC 会话密钥、token 哈希、
    其他连接输出）。已删除。
  - **High**：作业"结束"绑定 stdout/stderr 管道而非进程退出 → 作业永久占槽位、Windows job handle
    永不释放、kill-on-close 从不触发。实测经管道 `Wait` 无限阻塞、经文件句柄 30ms 返回。
- **正确性 1 条 Critical**：**停止撞上启动会崩掉整个进程**。`startJob` 把半成品作业发布进注册表
  之后才赋值 `stdout`/`stderr`/`tree`，中间还隔着一次 SQLite 写；窗口内到达的停止（面板撤销授权、
  停机）解引用 nil 进程树，而全仓没有 `recover`。**这是上一轮安全修复引入的**：为修 F-6 加的
  "撤销时终止运行中作业"用裸 goroutine 调 `requestStop`，把原本不可达的窗口变成了面板可达。
  修法是构建完整后再发布，槽位期间以计数预留。
- **测试盲区**：
  - 审计测试恒真：它 `echo` 标记再查审计摘要——命令文本里就有标记，断言永远被跳过。
    **记录输出到审计库也能通过。**
  - 面板没有任何测试构造过面板：M4 所有路由零覆盖，包括 `allow_similar`（持久化的"免卡片"权限
    widening）。
  - 四个守卫移除后测试仍全绿：全局作业上限、`stop_command` 查 `read` 而非 `command`、
    `tail_bytes` 钳制、`shellArgv` 的 NUL 守卫。
- **一处推翻了审查结论**：审查说 `NoDefaultCurrentDirectoryInExePath` 挡不住 cwd 劫持。**实测三种
  放置方式都有效**——但它确实抓到一个真问题：`cmd /d /c` 从当前目录优先解析，工作区里的 `go.bat`
  会顶替真 `go`，而卡片上显示 `go test ./...`、风险等级 safe。

## 未修复项（记入待办）

| # | 问题 | 状态 |
|---|---|---|
| M4 F-11 | 命令文本落 audit / jobs / approvals 三处，未脱敏 | 未修 |
| M4 F-13 | 撤销授权后仍可读自己作业的日志尾部 | 未修 |
| M4 F-15 | 无授权连接可无限写审计行，无速率限制 | 未修 |
| M4 F-4 | POSIX `setsid` 逃逸：本机是 Windows，无法实测 | 未修，已写入 SECURITY.md §5.2 |
| M3 | `restore_file` 与 `delete_file` 都不提供 `allow_all`（设计决定，非缺陷） | 保留 |

---

# M5 审查

M5 的实现（交接说明、循环守卫、系统通知、审计导出、面板交接）在交付前由两个独立审查者审查，
发现与修复见本节。**实现过程中由测试与变异测试抓到的真实缺陷**也记在这里，因为它们与审查发现
是同一类问题：测试与被测代码出自同一套假设。

## 实现中抓到的缺陷

| # | 问题 | 怎么发现的 | 修复 |
|---|---|---|---|
| 1 | `resolveHandoffForCreate` 建了 `.agents` 目录后仍调 `g.Resolve`，而守卫要求路径**存在** → 第一次交接必然 `not_found` | 单元测试 | 改用 `resolveForCreate`（解析父目录后重新拼接末段） |
| 2 | `indexHeading` 把围栏代码块里的 `## Files` 当成标题 → 一段示例就能满足小节校验 | 变异测试 + 单元测试 | 跳过 ``` 与 ~~~ 围栏内的行 |
| 3 | 来源标签只删换行不截断：`gemini\n\n## Updated\n2999` 变成 `gemini## Updated2999`，仍含标题文本 | 单元测试 | 在第一个换行处**截断**，并剥掉 `#`、反引号、`|`、`*`、`_` |
| 4 | 循环守卫不计时间 → 主人一下午三次要求同一件事，第三次被拦 | 三个作业上限测试被拦 | 加 2 分钟窗口；只有窗口内的重复才算循环 |
| 5 | `csvCell` 只查首字节 → `  =1+1` 绕过（Excel 会先 trim） | 单元测试 | 查第一个**非空白**字符 |
| 6 | `csvCell` 用制表符做前缀 → 制表符本身是空白，会被先 trim 的读取器剥掉 | 单元测试的"两种读法"断言 | 改用单引号（不是空白，两种读法下都安全） |
| 7 | `oneLine` 把换行**压平**而非截断 → 注入文本仍在提示词里，只因长度截断才碰巧没被发现 | 单元测试 | 在第一个换行处截断 |
| 8 | 被抑制通知计数实际无界（`maxCount` 只在已不取参数的 `waitingBody` 里用） | 单元测试 | 在计数**源头**钳制 |
| 9 | 面板导出上限与 store 上限相等（都是 5000），两层无法区分；且 store 的上限测试只插 10 行断言"返回 10 行"——**有没有上限它都会通过** | 变异测试 | 两层上限分离（5000 / 10000），store 测试插满上限 + 25 行；导出达到上限时响应头 `X-Cyrene-Bridge-Truncated: true` |

## 变异测试

每条关键机制都做了"移除后必须有测试失败"的验证。

**实现时自测的 27 个变异体全部被抓到**——但独立审查自己跑了 52 个变异体，发现其中 **13 个存活**，
说明自测的变异体没有覆盖到全部机制。`docs/REVIEW.md` 当时写的"27 个全部被抓到"与审查的实测不符；
下面是修正后的状态。

### 审查发现的 13 个存活变异体

| # | 变异体 | 为什么存活 | 修复 |
|---|---|---|---|
| M3 | `indexHeading` 只认 ``` 、忘掉 `~~~` | 没有任何测试覆盖 `~~~` 围栏 | C-2 的 CommonMark 围栏跟踪 + `TestAFenceIsOnlyClosedByItsOwnMarker` |
| M7 | 交接审计 `executed` 改成 `pending` | 测试从不检查 `outcome` | 断言 `e.Outcome == "executed"` |
| M9 / M9b | `handoffSourceMax` 24→48 / 51 | 断言阈值 80 与常量 24 之间有 48 字节无人区 | 阈值改用**字面值** 24（用常量算阈值，改常量时阈值跟着变） |
| M11 | 标签在 `" by "` 后追加无界尾巴 | 断言体被 `" by "` 过滤条件挡住，永不执行 | 改为直接量 `## Updated` 下一行 |
| M12c | 参数存进 `[512]byte` 数组 | 反射遍历漏了 `reflect.Array`；`loopEntry` 本来就有一个数组字段 | 遍历补 `case reflect.Array` + `TestTheWalkReachesAnArrayField` |
| M13 | 移除空闲剪枝 | 测试靠"填满表"触发剪枝，量的是表大小 | 导出 `Prune()`，测试直接调 |
| M14 / M15 | 淘汰最新而非最旧 / 清空全表 | 断言的"最新连接"在结构上不可能被淘汰（它在淘汰之后才写入） | 改为断言 LRU 语义：最旧条目被淘汰、更新的都还在 |
| M17 / M23 | 通知 body 塞进 23 / 130 字节的请求细节 | 断言只有两个子串加一个 title+body 的长度上限，body 上限内塞得下 | 断言 body 与**字面常量**逐字节相等（与 `waitingBody()` 比较会随实现一起变） |
| M29 | 交换 `connection_id` 与 `workspace_id` 列 | 测试把行拼成字符串找子串，两列都是"在行里就行" | 改为按列名取值逐列比对 |
| M33 / M34 | 移除 appName / workspaceID 长度上限 | 断言阈值 2000，实际输出 453，两个上限都翻四倍才越界 | 阈值由常量推出（`overhead + maxAppNameBytes + maxFilterValue`） |
| M39 | **执行路径**丢弃 `overwrite` 检查 | `TestReplacingANoteNeedsOverwrite` 只覆盖 handler 的 allow 直通路径 | `TestTheExecutionPathAlsoHonoursOverwrite` |
| M46 | 重复时不刷新 `lastSeen` | 现有用例用 1 秒或 `loopWindow+1s` 间隔，测不到"间隔小于窗口但累计超过窗口" | `TestRepeatsInsideTheWindowStillCount` 增加 `loopWindow/2` 间隔一档 |

### 两个变异体无效而非存活

- "守卫在 handler 之后才判"：变异体本身编译失败（`mcp.Result` 不能丢弃），不是测试盲区。
- "移除 `LimitReader`"：`readRulesFile` 读后仍会检查长度，行为不变，只是峰值内存从 1 MiB 变成
  2 MiB——**等价变异体**，单测无法观测。记入文档而非硬造测试。
- 审查的 M46（窗口锚点）在我的实现上等价：`loopWindow/2` 恰好不超窗口，第三次仍被拒。

## 审查发现（两轮独立审查）

### 正确性审查（52 个变异体 + 12 个探针，全部实测）

| # | 级别 | 问题 | 修复 |
|---|---|---|---|
| C-1 | Critical | **`renderHandoff` 静默丢弃整份笔记**：`indexHeading` 返回首次出现的偏移，`content[:idx]` 丢掉标题之后的一切。`## Updated` 打头的笔记通过六节校验（Updated 不在六节里），然后被写成 47 字节、2 行，工具报 `status: written` | 改为按**整节**替换（到下一个标题为止），且替换全部 Updated 小节；`TestEveryAcceptedNoteKeepsItsSections` 覆盖首/中/末/围栏内/小写/两个六种布局 |
| C-2 | Critical | **`indexHeading` 的围栏跟踪可被翻转**：单个布尔，``` 与 `~~~` 共用，不区分字符与长度。四种组合让"唯一的 `## Files` 在代码块里"通过校验 | `fenceState` 按 CommonMark 记录开围栏字符与长度，只在同字符且长度 ≥ 时关闭 |
| C-3 | Critical | **`loopGuard.forget` 从未被调用**：全仓唯一调用点在测试里 | `JobControl` 加 `ForgetConnection`，`handleRevokeConnection` 调用；`TestRevokingAConnectionForgetsItsLoopState` |
| H-1 | High | `TestTheGuardStoresNoArguments` 的反射遍历漏掉 `reflect.Array` | 补 `case reflect.Array` + 独立测试 |
| H-2 | High | `TestIdleEntriesArePruned` 对"完全移除剪枝"恒真 | 导出 `Prune()` 直接调 |
| H-3 | High | `TestTheGuardTableIsBounded` 的"最新连接未被淘汰"恒真 | 改为断言 LRU 语义 |
| H-4 | High | `TestTheNotificationCarriesNoDetail` 对"body 塞进请求细节"不失败 | 断言 body 与字面常量逐字节相等；recorder 拆出 titles/bodies |
| H-5 | High | 面板测试对 store 层上限零覆盖（单向可测） | 记录为设计取舍；store 自己的测试覆盖其钳制 |
| H-6 | High | 导出把 `duration_ms` / `exit_code` 绕过 `csvCell`，负数会以 `-` 开头 | 两列也过 `csvCell` + `TestTheNumericColumnsAreGuardedToo` |
| H-7 | High | 截断头 off-by-one：恰好 5000 行的**完整**导出被标记为截断 | 多取一行，`len > maxExportRows` 才标记；边界用例 |
| M-1…M-10 | Medium | 测试阈值与实现脱钩、三处按字节截断切断 UTF-8、被拒绝的写入不写审计、拒绝后留空 `.agents` 目录、`beeep.AppName` 全局写竞争、列下标硬编码等 | 全部修复，见下方"修复清单" |

### 安全审查（全部为代码推断——审查环境无 shell，无法实测）

| # | 级别 | 问题 | 修复 |
|---|---|---|---|
| H-1 | High | **悬空符号链接可让 `/api/handoff/rules` 在工作区外创建文件**：守卫把断链报成 `ErrNotFound`，回退分支拼的是链接本身，`os.WriteFile` 跟随它 | `resolveRulesPath` 的回退分支用 `Lstat` 拒绝任何符号链接；`readRulesFile` 改用 `Lstat`；写入改临时文件 + `rename`（替换链接而非跟随）——三道防线，单独移除任一道都不够 |
| M-1 | Medium | `renderHandoff` 丢内容（与正确性 C-1 同一问题，两路审查独立发现） | 同 C-1 |
| M-2 | Medium | `writeRulesFile` 用 `os.WriteFile` 直写：先截断再写，中途失败会摧毁项目已有的 `AGENTS.md` | 临时文件 + `rename` 原子替换 |
| M-3 | Medium | 循环守卫把客户端可控、无长度上限的工具名写进审计表，且每次被拒调用都写一行 | 工具名按 `maxAuditSummary` 钳制；`loop_detected` 审计行按 `(连接, 工具)` 每分钟合并 |
| M-4 | Medium | 围栏检测不符合 CommonMark（与 C-2 同一问题） | 同 C-2 |
| M-5 | Medium | `oneLine` 挡不住 Unicode 行分隔符与 `@` 伪造 mention；app 名是 DCR 时客户端自选的 | 剥 `U+0085/U+2028/U+2029`、零宽与 bidi 控制符、`@`；`TestThePromptHasExactlyOneMention` |
| M-6 | Medium | `sanitiseHandoffSource` 同样漏 Unicode 行分隔符，且字节截断可产出非法 UTF-8（下次 `read_handoff` 会把文件当二进制拒绝） | 同上 + `util.TruncateUTF8`；`TestTheLabelIsCutOnACharacterBoundary` |
| M-7 | Medium | 导出把 `args_summary` 里的完整命令文本变成可下载文件（M4 F-11 的延伸） | **未修**，与 F-11 合并为同一待办 |
| L-1…L-18 | Low | 计划阶段就创建 `.agents`、守卫 params 类型断言失败时 fail-open、`loop_detected` 事件面板未订阅、导出截断 off-by-one、`since` 解析失败静默忽略、`connection_id` 无长度上限、`envBool` 对无法解析的值 fail-open、标记检测非原子、读文件 TOCTOU、`beeep.AppName` 并发写、审计不记录面板写文件、导出是 GET 无 CSRF 等 | 除 L-10（非原子，M2 的 rename 已使其原子化）、L-16（`clientNameFromMetadata` 手写 JSON，属 M1 既有代码）、L-18（GET 导出，攻击者读不到响应）外全部修复 |

### 修复清单中的实现缺陷

审查之外，测试还抓到两个实现缺陷：

- **执行路径的拒绝理由丢失**：`runWriteHandoff` 的 `exists` 拒绝被 `errActionFailed` 包装成通用文本，
  模型只看到"批准了但没能执行"。`executeApproved` 返回的动作自身结果被 `approval_status` 丢弃。
  修法是 `err != nil && done != nil` 时把 `done` 一并返回。
- **`resolveHandoffForCreate` 在计划阶段就建 `.agents` 目录**：拒绝一张卡会留下空目录，
  而 `workspace_status` 把该目录的存在报告为指令文件，模型会去找一份不存在的交接说明。
  修法是建完即删（仅当是本次调用创建且仍为空），由 `applyHandoffWrite` 在批准后重建。

### 未修复项

| # | 问题 | 状态 |
|---|---|---|
| 安全 M-7 | 导出把命令文本变成可下载文件 | 未修，与 M4 F-11 合并为同一待办 |
| 安全 L-16 | `clientNameFromMetadata` 手写 JSON 字段提取（不处理转义） | 未修，M1 既有代码；M5 是第一个消费者 |
| 安全 L-18 | 导出是 GET，无 CSRF 校验 | 未修：攻击者读不到响应（无 CORS 头、`X-Frame-Options: DENY`、Host 白名单挡住 rebinding），只能强制下载 |
| 正确性 H-5 | 面板测试对 store 层上限零覆盖 | 设计取舍：两层上限分离，store 自己的测试覆盖其钳制 |
| 正确性 L-2 | `TestALinkedRulesFileIsRefused` 在无符号链接权限的环境会静默跳过 | 未修：本机不跳过；CI 跑 ubuntu-latest，`os.Symlink` 可用 |

## 复现审查

```bash
# 代码层面的检查
gofmt -l . && go vet ./... && go test -race ./...

# 链路层面的回归基线（面板密码必填）
SELFTEST_PANEL_PASSWORD='<面板密码>' \
SELFTEST_WORKSPACE='C:/Code/cyrene-bridge/.cache/m5/proj' \
SELFTEST_DB='<状态目录>/data.sqlite' \
node scripts/m1-selftest.mjs http://127.0.0.1:20145
```

自测脚本缺 `SELFTEST_WORKSPACE` 或 `SELFTEST_DB` 时以 exit 2 结束并说明跳过了什么，
不会把"部分覆盖"报成全绿；确实要跑部分覆盖时设 `SELFTEST_ALLOW_SKIPS=1`。

自测计数：81 → 84 → 90 → 92 → 93（M1）→ 174（M2）→ 189 → 196 → 316（M3）→ 348 → 350（M4）
→ **396（M5）**。

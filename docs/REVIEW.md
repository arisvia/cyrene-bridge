# REVIEW

M1 实现完成后的独立代码审查记录。两轮，每轮两个审查者（安全 / 正确性），只读审查、逐条给证据，
由实现者修复后交下一轮复审。

**结论**：第二轮复审确认第一轮的 Critical / High 全部修复有效，未引入新的高危问题。Gemini 网页端实连仍待用户操作。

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

- **C-1 / H-1 … H-6 / M-1 … M-6 / P0-1 / P0-2**：全部确认修复有效。
- **新引入问题**：无高危。已就地修掉的小项见下。
- **仍存在的问题**：见「未修复项」。

## 未修复项（已记录，留给后续里程碑）

| # | 问题 | 计划 |
|---|---|---|
| P1-1 | `ListConnections` 的 `first_seen` / `last_seen` 由 `expires_at` 反推，refresh 延长后语义失真 | M2 加 `created_at` 列 |
| P2-3 / P2-4 | access + refresh 分两次插入，非原子；失败时可能留下孤儿 access token | M2 合并为单事务 |
| P2-5 | `client_secret_post` 与 Basic Auth 的分派不严格，元数据未声明 `client_secret_basic`；该分支零测试 | M2 补测试并按注册方法分派 |
| P2-6 | `ApprovePairing` 可重复批准同一配对码（TTL 被再次重置） | M2 加 `approved = 0` 条件 |
| P2-9 | `handleStatus` 对每个连接重复查询策略（N+1） | M2 用单条 JOIN |
| P3-1 | 若干未使用的导出符号（`CountConnections`、`joinWorkspace`、`config.ApprovalWait`） | 随 M2/M3 清理 |
| — | `git.go` 的 `safe.directory=*` 放宽了 git 所有权检查 | 保留：`workspace_status` 需要在非仓库属主下工作；M4 引入 `git_exec` 前用真实仓库复核三项 `-c` 是否够用 |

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

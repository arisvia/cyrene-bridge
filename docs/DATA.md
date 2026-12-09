# DATA

## 1. 目录布局

```
C:\Code\cyrene-bridge\
├── cmd/bridge/main.go            入口：配置、数据库、HTTP server、优雅停机
├── internal/
│   ├── config/                   flag + 环境变量
│   ├── store/                    SQLite 迁移与查询
│   ├── mcpserver/                go-sdk server、工具注册、instructions
│   ├── tools/                    各工具处理器（workspace / files / edit / git / command / approvals）
│   ├── policy/                   策略引擎、审批队列、审批选项
│   ├── workspace/                工作区登记、路径守卫、任务
│   ├── runner/                   命令执行、进程树、超时、后台作业、环形日志
│   ├── oauth/                    授权服务器（DCR / authorize / token / revoke）、令牌校验
│   ├── panel/                    面板 API、会话鉴权、SSE 广播
│   ├── notify/                   系统通知
│   └── util/                     通用（随机数、哈希、JSON 响应）
├── webui/                        SolidJS + Vite + Tailwind v4（embed.FS 内嵌 dist）
├── docs/
├── scripts/                      自测脚本（握手、OAuth 流程、工具调用）
├── go.mod
└── README.md
```

## 2. 配置

| Flag | 环境变量 | 默认 | 说明 |
|---|---|---|---|
| `-host` | `CYRENE_BRIDGE_HOST` | `127.0.0.1` | 绑定地址。**默认只绑 loopback**，由 cloudflared 回连 |
| `-port` | `CYRENE_BRIDGE_PORT` | `20130` | 端口（8080/3000 已被现有隧道占用） |
| `-origin` | `CYRENE_BRIDGE_ORIGIN` | 空 | 公网 HTTPS origin，本项目用 `https://bridge.zzkaho.cloud`。OAuth issuer 与 Host 白名单都依赖它 |
| `-data-dir` | `CYRENE_BRIDGE_DATA_DIR` | `~/.cyrene-bridge` | 状态目录 |
| `-password` | `CYRENE_BRIDGE_PASSWORD` | 空 | 面板密码；空则首次启动生成并落盘 |
| `-approval-wait` | `CYRENE_BRIDGE_APPROVAL_WAIT` | `15` | 审批同轮等待秒数（0–45） |
| `-dcr-token` | `CYRENE_BRIDGE_DCR_TOKEN` | 空 | 可选。设置后 `/oauth/register` 要求 RFC 7591 `initial_access_token` 匹配。Gemini 是否支持带令牌的 DCR 未核实，开启前先实测（见 PROTOCOL.md §4.1） |
| `-pairing-window` | `CYRENE_BRIDGE_PAIRING_WINDOW` | `600` | 面板打开"允许新连接配对"后的有效秒数。窗口默认关闭 |
| `-dashboard` | `CYRENE_BRIDGE_DASHBOARD` | 空 | 开发用面板目录；空则用内嵌 |
| `-v`, `-version` | — | `false` | 打印版本 |

`-origin` 必填（除非仅本机调试）：OAuth 的 `issuer`、`resource`、redirect 白名单、Host 白名单都以它为准，且必须与 Gemini 实际访问的地址完全一致（cloudflared 转发不改路径，只改 Host）。

配对窗口默认关闭（`pairing_state.pairing_open_until = 0`）：未在面板手动打开时，`/oauth/authorize` 直接返回提示页，不创建任何记录。这是"知道域名"这一条件失效的关键。

## 3. SQLite schema

单库，WAL 模式，`busy_timeout(5000)`，`foreign_keys(1)`，`MaxOpenConns(1)`。

```sql
-- 迁移版本
CREATE TABLE IF NOT EXISTS _meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);

-- 面板设置（单行 JSON）
CREATE TABLE IF NOT EXISTS settings (
    id   INTEGER PRIMARY KEY CHECK (id = 1),
    data TEXT NOT NULL
);

-- 工作区
CREATE TABLE IF NOT EXISTS workspaces (
    id         TEXT PRIMARY KEY,          -- 短名，如 "my-project"
    path       TEXT NOT NULL UNIQUE,      -- 规范化后的绝对路径
    is_default INTEGER NOT NULL DEFAULT 0,
    tasks_json TEXT NOT NULL DEFAULT '{}',-- 预设任务 {name: {argv, timeout}}
    created_at INTEGER NOT NULL
);

-- 策略（每个 连接 × 工作区 一条；缺行 = 全部 deny）
-- 主键必须含 connection_id：新连接在你显式授权前对任何工作区都没有权限。
CREATE TABLE IF NOT EXISTS policies (
    connection_id TEXT NOT NULL,
    workspace_id  TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    revision      INTEGER NOT NULL DEFAULT 1,
    read          TEXT NOT NULL DEFAULT 'deny',
    write         TEXT NOT NULL DEFAULT 'deny',
    delete        TEXT NOT NULL DEFAULT 'deny',
    push          TEXT NOT NULL DEFAULT 'deny',
    command       TEXT NOT NULL DEFAULT 'deny',
    command_allow_prefixes TEXT NOT NULL DEFAULT '[]',  -- JSON 数组
    granted_at    INTEGER NOT NULL,                     -- 首次显式授权的时间
    updated_at    INTEGER NOT NULL,
    PRIMARY KEY (connection_id, workspace_id)
);

-- 配对窗口：默认关闭。打开后 pairing_open_until 之前才接受新的 /oauth/authorize。
CREATE TABLE IF NOT EXISTS pairing_state (
    id                 INTEGER PRIMARY KEY CHECK (id = 1),
    pairing_open_until INTEGER NOT NULL DEFAULT 0,
    opened_at          INTEGER,
    opened_by_ip       TEXT
);
-- 预置单行
INSERT OR IGNORE INTO pairing_state (id, pairing_open_until) VALUES (1, 0);

-- 待配对请求（挂在窗口开关下，便于面板展示与撤销）
CREATE TABLE IF NOT EXISTS pairing_requests (
    id           TEXT PRIMARY KEY,        -- pr_<32hex>
    pending_key  TEXT NOT NULL,           -- 对应 oauth_pending.key
    client_id    TEXT NOT NULL,
    client_name  TEXT,                    -- DCR 里的 client_name，仅供面板展示
    redirect_uri TEXT NOT NULL,
    client_ip    TEXT,                    -- 真实客户端 IP（CF-Connecting-IP）
    user_agent   TEXT,
    created_at   INTEGER NOT NULL,
    expires_at   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_pairing_expires ON pairing_requests(expires_at);

-- OAuth 客户端（DCR）
CREATE TABLE IF NOT EXISTS oauth_clients (
    client_id     TEXT PRIMARY KEY,
    client_secret_hash TEXT,              -- 可为空（公开客户端 + PKCE）
    redirect_uris TEXT NOT NULL,          -- JSON 数组
    metadata_json TEXT NOT NULL,
    created_at    INTEGER NOT NULL,
    expires_at    INTEGER NOT NULL
);

-- 配对 / 授权请求（pending）。pending_key = SHA256(配对码)
CREATE TABLE IF NOT EXISTS oauth_pending (
    key         TEXT PRIMARY KEY,         -- SHA256(配对码)
    client_id   TEXT NOT NULL,
    params_json TEXT NOT NULL,            -- redirect_uri / code_challenge / state / scope / resource
    approved    INTEGER NOT NULL DEFAULT 0,
    expires_at  INTEGER NOT NULL
);

-- 授权码（一次性）
CREATE TABLE IF NOT EXISTS oauth_codes (
    key        TEXT PRIMARY KEY,          -- SHA256(明文 code)
    client_id  TEXT NOT NULL,
    params_json TEXT NOT NULL,
    expires_at INTEGER NOT NULL
);

-- 令牌（只存哈希）
CREATE TABLE IF NOT EXISTS oauth_tokens (
    kind        TEXT NOT NULL,            -- 'access' | 'refresh'
    key         TEXT NOT NULL,            -- SHA256(明文 token)
    client_id   TEXT NOT NULL,
    connection_id TEXT NOT NULL,
    scopes      TEXT NOT NULL,
    resource    TEXT NOT NULL,
    expires_at  INTEGER NOT NULL,
    PRIMARY KEY (kind, key)
);
CREATE INDEX IF NOT EXISTS idx_tokens_conn ON oauth_tokens(connection_id);

-- 审批
CREATE TABLE IF NOT EXISTS approvals (
    id           TEXT PRIMARY KEY,        -- apr_<32hex>
    connection_id TEXT NOT NULL,
    workspace_id TEXT NOT NULL,
    session_key  TEXT,                    -- 可选会话标识
    action       TEXT NOT NULL,           -- 工具名
    permission_key TEXT NOT NULL,         -- read / write / delete / push / command
    risk         TEXT NOT NULL DEFAULT 'normal',
    targets_json TEXT NOT NULL,
    payload_json TEXT NOT NULL,           -- 工具参数（供批准后执行）
    diff         TEXT,
    impact       TEXT,
    command      TEXT,
    cwd          TEXT,
    allow_options_json TEXT NOT NULL DEFAULT '[]',
    policy_revision INTEGER NOT NULL,
    status       TEXT NOT NULL DEFAULT 'pending',  -- pending/approved/denied/expired/stale/cancelled
    decision     TEXT,
    result_json  TEXT,
    created_at   INTEGER NOT NULL,
    expires_at   INTEGER NOT NULL,
    decided_at   INTEGER
);
CREATE INDEX IF NOT EXISTS idx_approvals_status ON approvals(status, expires_at);

-- 后台作业
CREATE TABLE IF NOT EXISTS jobs (
    id            TEXT PRIMARY KEY,       -- job_<32hex>
    connection_id TEXT NOT NULL,
    workspace_id  TEXT NOT NULL,
    command       TEXT NOT NULL,
    argv_json     TEXT,
    cwd           TEXT NOT NULL,
    status        TEXT NOT NULL,          -- running/exited/failed/interrupted
    exit_code     INTEGER,
    log_path      TEXT NOT NULL,
    started_at    INTEGER NOT NULL,
    ended_at      INTEGER
);

-- 审计
CREATE TABLE IF NOT EXISTS audit (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    at            INTEGER NOT NULL,
    connection_id TEXT,
    workspace_id  TEXT,
    tool          TEXT NOT NULL,
    permission_key TEXT,
    risk          TEXT,
    args_summary  TEXT NOT NULL,
    outcome       TEXT NOT NULL,          -- executed / denied / pending / error
    approval_id   TEXT,
    duration_ms   INTEGER,
    exit_code     INTEGER
);
CREATE INDEX IF NOT EXISTS idx_audit_at ON audit(at DESC);

-- 回收站
CREATE TABLE IF NOT EXISTS trash (
    id           TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL,
    orig_path    TEXT NOT NULL,
    trash_path   TEXT NOT NULL,
    deleted_at   INTEGER NOT NULL
);
```

### 令牌与记录的清理

后台协程每 5 分钟删除过期行：`oauth_pending`、`oauth_codes`、`oauth_tokens`（access）、`approvals`（已决或过期）、`jobs`（已结束且超过 7 天）。

## 4. 审计日志的边界

**记录**：时间、连接、工作区、工具名、权限键、风险等级、参数摘要（路径、命令、字节数、行数）、结果、审批 ID、耗时、退出码。

**不记录**：文件内容、命令输出全文、用户 prompt、对话历史。参数摘要里的路径与命令是必要的（否则无法事后追查），但文件内容与输出不进库。

日志保留 30 天，面板可按连接 / 工作区 / 工具筛选。

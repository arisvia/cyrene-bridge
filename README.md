# Cyrene Bridge

把 Gemini 网页端通过 Google 官方的自定义 MCP 应用接到本机，让它成为一个能读写工作区、跑 Git 和命令的本地 Agent。

- **纯 Go 1.27 单二进制后端**：内嵌 SQLite（`modernc.org/sqlite`）、OAuth 2.1 授权服务器（DCR + PKCE + 配对窗口）与 Streamable HTTP MCP 服务端。
- **Chrome / Edge MV3 浏览器扩展控制台（`extension/`）**：提供 iOS 液态玻璃风格侧边栏控制台、支持拖拽透镜的悬浮底栏导航、Gemini 网页端灵动岛（实时审批、工作区一键切换、轮次与 Token 速率监测）以及 Gemini-chan 桌宠状态反馈。
- **零权限起步与分级审批**：支持按工作区粒度控制 `read` / `write` / `delete` / `push` / `command` 权限，并提供可选的 SOTA 自治模式（自动放行常规写入与安全构建/测试命令，高危/删除/推送仍需确认）。

## 快速开始

### 1. 构建并启动本地后端

```powershell
go build -o cyrene-bridge.exe ./cmd/bridge
.\cyrene-bridge.exe -origin https://bridge.example.com
```

首次启动会在状态目录自动生成 `panel.password`（日志中会打印路径），默认监听 `http://127.0.0.1:20130`。

### 2. 加载浏览器扩展

1. 打开 Chrome 或 Edge 的扩展管理页（`chrome://extensions` / `edge://extensions`）。
2. 开启 **开发者模式**，点击 **加载已解压的扩展程序**，选择本仓库的 `extension/` 目录。
3. 点击扩展图标打开侧边栏，输入 `panel.password` 登录，登记本地工作区（完整绝对路径）并开启配对窗口即可在 Gemini 网页端连接。

### 3. 运行测试

```powershell
go test -race -count=1 ./...
node --check extension/background.js extension/content.js extension/sidepanel.js
# 端到端自测（需先启动后端）
SELFTEST_PANEL_PASSWORD='<密码>' node scripts/m1-selftest.mjs
```

## 里程碑与文档

M1–M5 全部实现并通过多轮安全与正确性审查，详见 `docs/`：

| 文件 | 内容 |
|---|---|
| [CHANGELOG.md](CHANGELOG.md) | 版本变更记录 |
| [docs/PLAN.md](docs/PLAN.md) | 目标、非目标、架构与合规边界 |
| [docs/PROTOCOL.md](docs/PROTOCOL.md) | Gemini 侧协议约束与 OAuth 授权服务器设计 |
| [docs/TOOLS.md](docs/TOOLS.md) | MCP 工具清单、注解与审批映射 |
| [docs/SECURITY.md](docs/SECURITY.md) | 威胁模型、策略引擎、审批流程与命令风险分级 |
| [docs/DATA.md](docs/DATA.md) | SQLite Schema、配置项与目录布局 |
| [docs/HANDOFF.md](docs/HANDOFF.md) | 跨会话交接约定（`.agents/handoff.md`） |
| [docs/REVIEW.md](docs/REVIEW.md) | 历次安全与正确性审查记录 |

## License

[MIT](LICENSE) © 2026 arisvia

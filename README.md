# Cyrene Bridge

把 Gemini 网页端通过 Google 官方的自定义 MCP 应用接到本机，让它成为一个能读写工作区、跑 git 和命令的 Agent。
Antigravity 额度用完时，在同一个仓库里切到 Gemini 网页端接着干。

- 独立项目，不依赖 `cyrene-gateway`。
- Go 1.27 单二进制（内嵌 SQLite 与 SolidJS 面板）。
- 参考 [Gemini-Bridge](https://github.com/Sword-New-New/Gemini-Bridge) 的产品形态与安全模型，参考其技术选型；实现全部重写。

## 当前状态

**M1–M5 全部实现，每个里程碑都经过两轮独立审查（安全 + 正确性）并修复。**

| 里程碑 | 内容 | 审查 |
|---|---|---|
| M1 | MCP 端点、OAuth 授权服务器（DCR + PKCE + 配对窗口 + 零权限起步）、最小面板 | 2 轮 |
| M2 | 只读工作区工具 + 路径守卫 | 2 轮（安全 16 条 + 正确性 18 条） |
| M3 | 写工具 + 回收站 + git + 审批引擎 | 2 轮（安全 19 条 + 正确性 20 条） |
| M4 | 命令执行（进程树终止、作业、环形日志） | 2 轮（安全 17 条 + 正确性 1 崩溃 + 测试盲区） |
| M5 | 交接说明、循环守卫、系统通知、审计导出、面板交接 | 见 [docs/REVIEW.md](docs/REVIEW.md) |

自测 396 项全绿（0 跳过）、`go test -race` 全绿。
**剩下一步需要你在 Gemini 网页端实连一次**，步骤见 [docs/NEXT.md](docs/NEXT.md) 的「留给用户的一步」。

```powershell
go build -o cyrene-bridge.exe ./cmd/bridge
.\cyrene-bridge.exe -origin https://bridge.zzkaho.cloud
# 面板：http://127.0.0.1:20130/   （首次启动会在状态目录生成 panel.password）
# 自测：SELFTEST_PANEL_PASSWORD='<密码>' node scripts/m1-selftest.mjs
#       SELFTEST_PANEL_PASSWORD='<密码>' node scripts/m1-selftest.mjs https://bridge.zzkaho.cloud
```

## 文档

| 文件 | 内容 |
|---|---|
| [docs/OPENING.md](docs/OPENING.md) | **新会话开场白**（直接粘贴）+ 本次会话已完成的事 |
| [docs/NEXT.md](docs/NEXT.md) | **新会话第一站**：已核实的环境事实、开工步骤、决策点 |
| [docs/PLAN.md](docs/PLAN.md) | 目标、非目标、架构、合规边界 |
| [docs/PROTOCOL.md](docs/PROTOCOL.md) | Gemini 侧协议硬约束、OAuth 授权服务器设计 |
| [docs/TOOLS.md](docs/TOOLS.md) | 工具清单、注解、审批映射 |
| [docs/SECURITY.md](docs/SECURITY.md) | 威胁模型、策略引擎、审批流程、命令执行 |
| [docs/DATA.md](docs/DATA.md) | SQLite schema、配置、目录布局 |
| [docs/HANDOFF.md](docs/HANDOFF.md) | Antigravity ↔ Gemini 交接约定 |
| [docs/ROADMAP.md](docs/ROADMAP.md) | 里程碑、验收标准、风险 |

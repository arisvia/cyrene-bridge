# Cyrene Bridge

把 Gemini 网页端通过 Google 官方的自定义 MCP 应用接到本机，让它成为一个能读写工作区、跑 git 和命令的 Agent。
Antigravity 额度用完时，在同一个仓库里切到 Gemini 网页端接着干。

- 独立项目，不依赖 `cyrene-gateway`。
- Go 1.27 单二进制（内嵌 SQLite 与 SolidJS 面板）。
- 参考 [Gemini-Bridge](https://github.com/Sword-New-New/Gemini-Bridge) 的产品形态与安全模型，参考其技术选型；实现全部重写。

## 当前状态

**M1（链路打通）已实现并验证**：MCP 端点、OAuth 授权服务器（DCR + PKCE + 配对窗口 + 零权限起步）、
最小面板与自测脚本都已落地。本地与公网（`https://bridge.zzkaho.cloud`）自测全绿，Inspector 握手通过。
**剩下一步需要你在 Gemini 网页端实连一次**，步骤见 [docs/NEXT.md](docs/NEXT.md) 的「留给用户的一步」。

```powershell
go build -o cyrene-bridge.exe ./cmd/bridge
.\cyrene-bridge.exe -origin https://bridge.zzkaho.cloud
# 面板：http://127.0.0.1:20130/
# 自测：node scripts/m1-selftest.mjs            # 本地
#       node scripts/m1-selftest.mjs https://bridge.zzkaho.cloud   # 公网链路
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

# Changelog

All notable changes to **Cyrene Bridge** will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.5.0] - 2026-12-12

### Added
- **Browser Extension Console (`extension/`)**: Chrome/Edge Manifest V3 extension with an iOS Liquid Glass Side Panel, floating draggable lens bottom navigation bar, quick-settings toolbar, floating settings popover, and auto/dark/light themes.
- **Gemini Web Dynamic Island & Companion**: Floating Dynamic Island on `gemini.google.com` with live approval cards, one-click workspace switching, running command status, conversation turn/token/speed metrics, and Gemini-chan companion reactions.
- **SOTA Autonomous Mode**: Optional toggle to auto-approve safe workspace writes and standard build/test commands while keeping destructive, high-risk, delete, and git push operations gated by confirmation.
- **Live Tool Activity SSE**: Lightweight `tool_activity` events streamed to the extension for real-time read/search/write/run feedback.
- **Core MCP & Security Engine (M1–M5)**:
  - Streamable HTTP MCP endpoint + OAuth 2.1 authorization server (DCR, PKCE, pairing window, zero-permission default).
  - Read/write/patch/delete/restore workspace tools with path guard, symlink escape protection, and recoverable trash.
  - Process-tree command runner with risk classifier, ring-buffered logs, and instant stop control.
  - Loop guard, desktop notifications, CSV audit export, and `.agents/handoff.md` session handoff tools.

### Fixed
- Hardened `apply_patch` unified diff parser against shifted hunk line numbers, blank context lines, and missing trailing newlines.
- Unified side panel to a strict `100vh` app shell with independent scroll containers and fixed multi-line toast wrapping.
- Added absolute-path pre-fill and validation when registering workspaces, plus background refresh deduplication and hidden-tab metric throttling.

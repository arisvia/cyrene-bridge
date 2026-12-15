// Cyrene Bridge Dynamic Island + Independent Bottom-Right Gemini-chan Companion (Shadow DOM isolated)
// Strictly read-only passive overlay on gemini.google.com: never reads chat text or modifies Gemini DOM.

(() => {
  if (window.__cyreneBridgeIslandMounted) return;
  window.__cyreneBridgeIslandMounted = true;

  const HOST_ID = "cyrene-bridge-island-host";
  const POS_STORAGE_KEY = "cyrene_mascot_offset_v1";

  const host = document.createElement("div");
  host.id = HOST_ID;
  host.style.cssText =
    "position:fixed;inset:0;z-index:2147483640;pointer-events:none;";
  document.documentElement.appendChild(host);

  const shadow = host.attachShadow({ mode: "open" });

  let currentState = null;
  let expanded = false;
  let manualCollapseForId = null;
  let blinkMeta = {};
  let blinkTimer = null;
  let lastMood = "";
  let lastPulseSeq = 0;
  let lastBodyKey = "";
  let busyId = "";
  let approvalsExpandedAll = false;
  let mascotHovered = false;
  let refreshFlashTimer = null;
  let geminiThinking = false;
  let dragOffset = loadMascotOffset();

  function loadMascotOffset() {
    try {
      const raw = localStorage.getItem(POS_STORAGE_KEY);
      if (!raw) return { dx: 0, dy: 0 };
      const parsed = JSON.parse(raw);
      if (typeof parsed?.dx === "number" && typeof parsed?.dy === "number") {
        return { dx: parsed.dx, dy: parsed.dy };
      }
    } catch {}
    return { dx: 0, dy: 0 };
  }

  function saveMascotOffset() {
    try {
      localStorage.setItem(POS_STORAGE_KEY, JSON.stringify(dragOffset));
    } catch {}
  }

  // Load Gemini-chan blink coordinates
  fetch(chrome.runtime.getURL("assets/gemini-chan/blink-meta.json"))
    .then((r) => r.json())
    .then((m) => {
      blinkMeta = m || {};
      if (currentState) updateMascot(currentState);
    })
    .catch(() => {});

  const style = document.createElement("style");
  style.textContent = `
    :host {
      all: initial;
      font-family: "Inter", "Segoe UI", "PingFang SC", "Microsoft YaHei", system-ui, sans-serif;
      color: #f1f5f9;
      --spring: cubic-bezier(0.32, 1.38, 0.44, 1);
      --smooth: cubic-bezier(0.22, 1, 0.36, 1);
    }
    * { box-sizing: border-box; }

    /* Custom sleek scrollbars inside Shadow DOM */
    ::-webkit-scrollbar { width: 6px; height: 6px; }
    ::-webkit-scrollbar-track { background: transparent; }
    ::-webkit-scrollbar-thumb {
      background: rgba(129, 140, 248, 0.32);
      border-radius: 999px;
    }
    ::-webkit-scrollbar-thumb:hover {
      background: rgba(165, 180, 252, 0.56);
    }

    /* ================= Layer 1: Top-Center Dynamic Island ================= */
    .island-layer {
      position: fixed;
      top: 10px;
      left: 50%;
      transform: translateX(-50%);
      pointer-events: none;
      transition: opacity 0.25s ease, transform 0.35s var(--spring);
    }
    .island-layer.hidden {
      opacity: 0;
      transform: translateX(-50%) translateY(-14px) scale(0.95);
      display: none !important;
    }

    .island {
      pointer-events: auto;
      position: relative;
      width: 332px;
      max-width: calc(100vw - 32px);
      background: linear-gradient(145deg, rgba(12, 18, 36, 0.72), rgba(20, 29, 56, 0.78));
      backdrop-filter: blur(30px) saturate(210%);
      -webkit-backdrop-filter: blur(30px) saturate(210%);
      border: 1px solid rgba(255, 255, 255, 0.16);
      box-shadow:
        0 16px 42px rgba(2, 6, 23, 0.52),
        0 2px 10px rgba(2, 6, 23, 0.28),
        inset 0 1px 0 rgba(255, 255, 255, 0.26),
        inset 0 -1px 0 rgba(129, 140, 248, 0.14);
      color: #f1f5f9;
      border-radius: 28px;
      overflow: hidden;
      transform-origin: top center;
      transition:
        width 0.44s var(--spring),
        border-radius 0.4s var(--spring),
        border-color 0.28s ease,
        box-shadow 0.32s ease,
        transform 0.26s var(--spring);
    }
    .island::before {
      content: "";
      position: absolute;
      inset: 0;
      border-radius: inherit;
      pointer-events: none;
      background: linear-gradient(130deg, rgba(255, 255, 255, 0.15) 0%, rgba(255, 255, 255, 0.03) 34%, transparent 62%);
      z-index: 0;
    }
    .island > * { position: relative; z-index: 1; }
    .island:hover:not(.expanded) {
      transform: translateY(-1px) scale(1.015);
      border-color: rgba(255, 255, 255, 0.28);
      box-shadow:
        0 18px 46px rgba(2, 6, 23, 0.58),
        inset 0 1px 0 rgba(255, 255, 255, 0.34),
        inset 0 -1px 0 rgba(165, 180, 252, 0.22);
    }
    .island.expanded {
      width: min(480px, calc(100vw - 32px));
      border-radius: 22px;
      box-shadow:
        0 24px 62px rgba(2, 6, 23, 0.64),
        inset 0 1px 0 rgba(255, 255, 255, 0.28),
        inset 0 -1px 0 rgba(129, 140, 248, 0.18);
    }
    .island.has-approval {
      border-color: rgba(248, 113, 113, 0.6);
      box-shadow:
        0 16px 46px rgba(239, 68, 68, 0.26),
        0 0 0 1px rgba(248, 113, 113, 0.32) inset;
    }
    .island.has-mode {
      width: 372px;
    }
    .island.has-active {
      width: 368px;
      border-color: rgba(96, 165, 250, 0.55);
      box-shadow:
        0 14px 40px rgba(59, 130, 246, 0.22),
        0 0 0 1px rgba(96, 165, 250, 0.25) inset;
    }
    .island.has-mode.has-active {
      width: 404px;
    }
    .island.has-active.expanded,
    .island.has-mode.expanded,
    .island.has-mode.has-active.expanded {
      width: min(480px, calc(100vw - 32px));
    }
    .island.pop {
      animation: islandPop 0.42s var(--spring);
    }

    @keyframes islandPop {
      0% { transform: scale(1); }
      38% { transform: scale(1.045, 0.965); }
      72% { transform: scale(0.99, 1.015); }
      100% { transform: scale(1); }
    }

    .pill {
      display: flex;
      align-items: center;
      gap: 9px;
      padding: 7px 10px 7px 11px;
      cursor: pointer;
      user-select: none;
      min-height: 46px;
      transition: background 0.25s ease, padding 0.3s var(--smooth);
    }
    .island.expanded .pill {
      padding: 10px 14px;
      border-bottom: 1px solid rgba(148, 163, 184, 0.14);
      background: rgba(15, 23, 42, 0.45);
    }

    .brand-icon {
      width: 24px;
      height: 24px;
      border-radius: 7px;
      flex-shrink: 0;
      box-shadow: 0 2px 8px rgba(99, 102, 241, 0.35);
      transition: transform 0.3s var(--spring);
    }
    .island:hover .brand-icon {
      transform: rotate(-6deg) scale(1.06);
    }

    .dot {
      width: 8px;
      height: 8px;
      border-radius: 50%;
      flex-shrink: 0;
      background: #64748b;
      transition: background 0.25s ease, box-shadow 0.25s ease;
    }
    .dot.ok { background: #34d399; box-shadow: 0 0 8px rgba(52, 211, 153, 0.75); }
    .dot.warn { background: #f87171; box-shadow: 0 0 10px rgba(248, 113, 113, 0.9); animation: pulse 1.2s infinite; }
    .dot.run { background: #38bdf8; box-shadow: 0 0 10px rgba(56, 189, 248, 0.85); animation: pulse 1.1s infinite; }
    .dot.auth { background: #fbbf24; box-shadow: 0 0 8px rgba(251, 191, 36, 0.7); }

    @keyframes pulse {
      0%, 100% { opacity: 1; transform: scale(1); }
      50% { opacity: 0.45; transform: scale(0.8); }
    }

    .eq-bars {
      display: none;
      align-items: flex-end;
      gap: 2px;
      height: 14px;
      flex-shrink: 0;
    }
    .eq-bars.active { display: inline-flex; }
    .eq-bars span {
      width: 2.5px;
      border-radius: 99px;
      background: linear-gradient(180deg, #38bdf8, #818cf8);
      animation: eqBounce 0.75s ease-in-out infinite;
    }
    .eq-bars span:nth-child(1) { height: 6px; animation-delay: 0s; }
    .eq-bars span:nth-child(2) { height: 13px; animation-delay: 0.16s; }
    .eq-bars span:nth-child(3) { height: 9px; animation-delay: 0.32s; }

    @keyframes eqBounce {
      0%, 100% { transform: scaleY(0.38); }
      50% { transform: scaleY(1); }
    }

    .pill-info {
      display: flex;
      flex-direction: column;
      min-width: 0;
      flex: 1;
    }
    .pill-title-row {
      display: flex;
      align-items: center;
      gap: 6px;
      min-width: 0;
    }
    .pill-title {
      font-size: 12.5px;
      font-weight: 600;
      color: #f8fafc;
      white-space: nowrap;
      overflow: hidden;
      text-overflow: ellipsis;
      line-height: 1.25;
    }
    .sota-pill {
      display: none;
      align-items: center;
      padding: 1px 6px;
      border-radius: 999px;
      font-size: 9.5px;
      font-weight: 700;
      letter-spacing: 0.02em;
      font-variant-numeric: tabular-nums;
      color: #e0e7ff;
      background: linear-gradient(135deg, rgba(99, 102, 241, 0.55), rgba(14, 165, 233, 0.5));
      border: 1px solid rgba(165, 180, 252, 0.45);
      flex-shrink: 0;
      white-space: nowrap;
    }
    .sota-pill.active { display: inline-flex; }
    .sota-pill.unattended {
      color: #fef3c7;
      background: linear-gradient(135deg, rgba(245, 158, 11, 0.58), rgba(217, 119, 6, 0.52));
      border-color: rgba(251, 191, 36, 0.62);
    }

    .pill-sub {
      font-size: 11px;
      color: #94a3b8;
      white-space: nowrap;
      overflow: hidden;
      text-overflow: ellipsis;
      line-height: 1.25;
      font-variant-numeric: tabular-nums;
    }

    .pill-actions {
      display: flex;
      align-items: center;
      gap: 6px;
      flex-shrink: 0;
    }

    /* Tactile Buttons with Ripple + Spring Feedback */
    .icon-btn, .btn {
      position: relative;
      overflow: hidden;
      user-select: none;
      cursor: pointer;
      transition:
        transform 0.18s var(--spring),
        background 0.18s ease,
        border-color 0.18s ease,
        box-shadow 0.2s ease,
        filter 0.18s ease;
    }
    .icon-btn:hover, .btn:hover:not(:disabled) {
      transform: translateY(-1px);
    }
    .icon-btn:active, .btn:active:not(:disabled) {
      transform: scale(0.92);
    }

    .ripple {
      position: absolute;
      border-radius: 50%;
      background: rgba(255, 255, 255, 0.34);
      transform: scale(0);
      animation: rippleAnim 0.46s ease-out forwards;
      pointer-events: none;
    }
    @keyframes rippleAnim {
      to { transform: scale(2.8); opacity: 0; }
    }

    .icon-btn {
      background: rgba(148, 163, 184, 0.14);
      border: 1px solid rgba(148, 163, 184, 0.2);
      color: #e2e8f0;
      border-radius: 999px;
      padding: 4px 10px;
      font-size: 11px;
      font-weight: 500;
      white-space: nowrap;
    }
    .icon-btn:hover {
      background: rgba(129, 140, 248, 0.28);
      border-color: rgba(165, 180, 252, 0.48);
      box-shadow: 0 4px 12px rgba(99, 102, 241, 0.25);
    }

    /* Gracefully fade & collapse top-bar "控制台" when expanded to avoid duplicating drawer button */
    #btn-panel-mini {
      max-width: 72px;
      opacity: 1;
      transition:
        max-width 0.28s var(--smooth),
        opacity 0.2s ease,
        padding 0.28s var(--smooth),
        margin 0.28s var(--smooth),
        border-width 0.24s ease,
        transform 0.18s var(--spring),
        background 0.18s ease,
        border-color 0.18s ease,
        box-shadow 0.2s ease;
    }
    .island.expanded #btn-panel-mini {
      max-width: 0;
      opacity: 0;
      padding-left: 0;
      padding-right: 0;
      border-width: 0;
      margin-left: -6px;
      pointer-events: none;
    }

    /* Smooth Grid Accordion Drawer */
    .drawer {
      display: grid;
      grid-template-rows: 0fr;
      opacity: 0;
      transform: translateY(-6px);
      transition:
        grid-template-rows 0.38s var(--spring),
        opacity 0.24s ease,
        transform 0.34s var(--spring);
    }
    .island.expanded .drawer {
      grid-template-rows: 1fr;
      opacity: 1;
      transform: translateY(0);
    }
    .drawer-inner {
      overflow: hidden;
      min-height: 0;
    }

    .body {
      padding: 12px 14px 14px;
      max-height: 68vh;
      overflow-y: auto;
      display: flex;
      flex-direction: column;
      gap: 11px;
    }

    .apr-card {
      background: rgba(15, 23, 42, 0.74);
      border: 1px solid rgba(248, 113, 113, 0.38);
      border-radius: 14px;
      padding: 12px;
      display: flex;
      flex-direction: column;
      gap: 8px;
      animation: cardEnter 0.32s var(--spring);
    }
    @keyframes cardEnter {
      from { opacity: 0; transform: translateY(6px) scale(0.98); }
      to { opacity: 1; transform: translateY(0) scale(1); }
    }
    .apr-batch-bar {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 8px;
      flex-wrap: wrap;
      padding: 8px 10px;
      border-radius: 12px;
      background: rgba(99, 102, 241, 0.14);
      border: 1px solid rgba(129, 140, 248, 0.3);
    }
    .apr-batch-title {
      font-size: 11.5px;
      font-weight: 600;
      color: #e2e8f0;
      display: inline-flex;
      align-items: center;
      gap: 6px;
    }
    .apr-stack-wrap {
      position: relative;
      padding-bottom: 10px;
    }
    .apr-stack-wrap::before,
    .apr-stack-wrap::after {
      content: "";
      position: absolute;
      left: 10px;
      right: 10px;
      bottom: 4px;
      height: 16px;
      border-radius: 12px;
      background: rgba(15, 23, 42, 0.56);
      border: 1px solid rgba(248, 113, 113, 0.24);
      pointer-events: none;
      z-index: 0;
    }
    .apr-stack-wrap::after {
      left: 20px;
      right: 20px;
      bottom: 0;
      opacity: 0.6;
    }
    .apr-stack-wrap > .apr-card {
      position: relative;
      z-index: 1;
    }
    .apr-stack-list {
      display: flex;
      flex-direction: column;
      gap: 5px;
      max-height: 170px;
      overflow-y: auto;
    }
    .apr-stack-item {
      display: flex;
      align-items: center;
      gap: 6px;
      padding: 5px 8px;
      border-radius: 8px;
      background: rgba(2, 6, 23, 0.55);
      border: 1px solid rgba(148, 163, 184, 0.14);
      font-size: 11px;
      min-width: 0;
    }
    .apr-stack-cmd {
      font-family: "JetBrains Mono", "Cascadia Code", Consolas, monospace;
      color: #cbd5e1;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
      flex: 1;
      min-width: 0;
    }
    .apr-head {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 8px;
      flex-wrap: wrap;
    }
    .apr-action {
      font-size: 13px;
      font-weight: 700;
      color: #f8fafc;
      display: flex;
      align-items: center;
      gap: 6px;
    }
    .badge {
      font-size: 10.5px;
      font-weight: 600;
      padding: 2px 7px;
      border-radius: 999px;
      background: rgba(99, 102, 241, 0.22);
      color: #c7d2fe;
      border: 1px solid rgba(129, 140, 248, 0.3);
    }
    .badge.risk-high, .badge.risk-destructive {
      background: rgba(239, 68, 68, 0.2);
      color: #fca5a5;
      border-color: rgba(248, 113, 113, 0.4);
    }
    .badge.risk-unknown, .badge.risk-medium {
      background: rgba(245, 158, 11, 0.2);
      color: #fcd34d;
      border-color: rgba(251, 191, 36, 0.4);
    }
    .badge.risk-low {
      background: rgba(16, 185, 129, 0.18);
      color: #6ee7b7;
      border-color: rgba(52, 211, 153, 0.35);
    }

    .code-box {
      font-family: "JetBrains Mono", "Cascadia Code", Consolas, monospace;
      font-size: 11.5px;
      background: rgba(2, 6, 23, 0.78);
      border: 1px solid rgba(148, 163, 184, 0.18);
      border-radius: 10px;
      padding: 8px 10px;
      color: #e2e8f0;
      white-space: pre-wrap;
      word-break: break-all;
      max-height: 150px;
      overflow-y: auto;
    }
    .diff-add { color: #4ade80; }
    .diff-del { color: #f87171; }
    .diff-hunk { color: #38bdf8; }

    .apr-impact {
      font-size: 11.5px;
      color: #cbd5e1;
      line-height: 1.45;
    }

    .btn-row {
      display: flex;
      flex-wrap: wrap;
      gap: 6px;
      margin-top: 2px;
    }
    .btn {
      border: none;
      border-radius: 10px;
      padding: 7px 12px;
      font-size: 12px;
      font-weight: 600;
    }
    .btn:disabled { opacity: 0.55; cursor: not-allowed; }
    .btn-primary {
      background: linear-gradient(135deg, #6366f1, #3b82f6);
      color: #ffffff;
      box-shadow: 0 4px 14px rgba(99, 102, 241, 0.32);
    }
    .btn-primary:hover:not(:disabled) {
      filter: brightness(1.12);
      box-shadow: 0 6px 18px rgba(99, 102, 241, 0.45);
    }
    .btn-secondary {
      background: rgba(148, 163, 184, 0.15);
      color: #e2e8f0;
      border: 1px solid rgba(148, 163, 184, 0.24);
    }
    .btn-secondary:hover:not(:disabled) {
      background: rgba(148, 163, 184, 0.26);
      border-color: rgba(165, 180, 252, 0.38);
    }
    .btn-danger {
      background: rgba(239, 68, 68, 0.2);
      color: #fca5a5;
      border: 1px solid rgba(248, 113, 113, 0.36);
    }
    .btn-danger:hover:not(:disabled) {
      background: rgba(239, 68, 68, 0.34);
    }

    .login-form {
      display: flex;
      gap: 8px;
      align-items: center;
    }
    .input {
      flex: 1;
      background: rgba(2, 6, 23, 0.65);
      border: 1px solid rgba(148, 163, 184, 0.25);
      border-radius: 10px;
      padding: 7px 10px;
      color: #f8fafc;
      font-size: 12px;
      outline: none;
      transition: border-color 0.2s ease, box-shadow 0.2s ease;
    }
    .input:focus {
      border-color: #818cf8;
      box-shadow: 0 0 0 3px rgba(129, 140, 248, 0.18);
    }

    .quick-grid {
      display: flex;
      flex-wrap: wrap;
      gap: 8px;
      align-items: center;
      justify-content: space-between;
    }
    .job-row {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 8px;
      background: rgba(15, 23, 42, 0.62);
      border: 1px solid rgba(96, 165, 250, 0.28);
      border-radius: 10px;
      padding: 7px 10px;
      font-size: 11.5px;
    }
    .idle-hint {
      font-size: 11.5px;
      color: #94a3b8;
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 8px;
      padding: 4px 2px;
    }
    .ico {
      width: 13px;
      height: 13px;
      flex-shrink: 0;
      display: block;
    }
    .inline-row {
      display: inline-flex;
      align-items: center;
      gap: 5px;
      min-width: 0;
    }
    .ws-dot {
      width: 6px;
      height: 6px;
      border-radius: 50%;
      background: #818cf8;
      box-shadow: 0 0 6px rgba(129, 140, 248, 0.75);
      flex-shrink: 0;
    }
    .ws-bar {
      display: flex;
      align-items: center;
      flex-wrap: wrap;
      gap: 5px;
      padding: 2px 0;
    }
    .ws-label {
      font-size: 10.5px;
      color: #64748b;
      margin-right: 2px;
    }
    .ws-chip {
      background: rgba(15, 23, 42, 0.72);
      border: 1px solid rgba(148, 163, 184, 0.22);
      color: #cbd5e1;
      border-radius: 999px;
      padding: 2px 9px;
      display: inline-flex;
      align-items: center;
      gap: 5px;
      font-size: 11px;
      cursor: pointer;
      transition: all 0.16s ease;
    }
    .ws-chip:hover {
      border-color: rgba(129, 140, 248, 0.55);
      color: #fff;
    }
    .ws-chip.active {
      background: rgba(99, 102, 241, 0.24);
      border-color: rgba(129, 140, 248, 0.65);
      color: #e0e7ff;
      font-weight: 600;
    }
    .err-msg {
      font-size: 11.5px;
      color: #fca5a5;
    }
    .metrics-bar {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 8px;
      padding: 6px 10px;
      border-radius: 12px;
      background: rgba(15, 23, 42, 0.42);
      border: 1px solid rgba(255, 255, 255, 0.1);
      box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.08);
      font-size: 11px;
      color: #cbd5e1;
    }
    .metrics-bar .m-val {
      font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
      color: #a5b4fc;
      font-weight: 600;
    }
    .btn:active, .icon-btn:active, .ws-chip:active {
      transform: scale(0.95);
    }

    /* ================= Layer 2: Independent Bottom-Right Floating Gemini-chan ================= */
    .mascot-float {
      position: fixed;
      right: 24px;
      bottom: 20px;
      pointer-events: none;
      display: flex;
      flex-direction: column;
      align-items: flex-end;
      transition: opacity 0.3s ease;
      will-change: transform;
    }
    .mascot-float.hidden {
      display: none !important;
    }
    .mascot-float.dragging .mascot-hit {
      cursor: grabbing;
      animation: none;
    }

    .mascot-hit {
      position: relative;
      width: 128px;
      height: 128px;
      pointer-events: auto;
      cursor: grab;
      user-select: none;
      touch-action: none;
      display: flex;
      align-items: center;
      justify-content: center;
      transition: transform 0.28s var(--spring);
      animation: mascotFloat 3.6s ease-in-out infinite;
    }
    .mascot-hit:hover {
      transform: translateY(-5px) scale(1.06);
    }
    .mascot-hit:active {
      transform: scale(0.94, 1.05) translateY(2px);
    }

    .mascot-aura {
      position: absolute;
      inset: 16px;
      border-radius: 50%;
      background: radial-gradient(circle, rgba(129, 140, 248, 0.36), transparent 72%);
      filter: blur(14px);
      opacity: 0.72;
      pointer-events: none;
      transition: background 0.35s ease, opacity 0.35s ease, transform 0.35s ease;
    }
    .mascot-float.tone-busy .mascot-aura {
      background: radial-gradient(circle, rgba(56, 189, 248, 0.52), transparent 72%);
      opacity: 0.96;
      transform: scale(1.16);
    }
    .mascot-float.tone-write .mascot-aura {
      background: radial-gradient(circle, rgba(167, 139, 250, 0.56), transparent 72%);
      opacity: 0.96;
      transform: scale(1.16);
    }
    .mascot-float.tone-warn .mascot-aura {
      background: radial-gradient(circle, rgba(248, 113, 113, 0.58), transparent 72%);
      opacity: 1;
      transform: scale(1.22);
    }
    .mascot-float.tone-pat .mascot-aura {
      background: radial-gradient(circle, rgba(244, 114, 182, 0.62), transparent 72%);
      opacity: 1;
      transform: scale(1.24);
    }
    .mascot-float.tone-sleep .mascot-aura {
      background: radial-gradient(circle, rgba(100, 116, 139, 0.28), transparent 72%);
      opacity: 0.45;
    }

    .mascot-body {
      position: relative;
      width: 124px;
      height: 124px;
      transform-origin: center bottom;
      filter: drop-shadow(0 10px 22px rgba(2, 6, 23, 0.45));
      transition: filter 0.25s ease;
    }
    .mascot-body.hop {
      animation: mascotHop 0.48s var(--spring);
    }
    .mascot-body.busy-sway {
      animation: mascotBusy 1.35s ease-in-out infinite;
    }
    .mascot-body.alert-hop {
      animation: mascotAlert 1.1s ease-in-out infinite;
    }
    .mascot-body.pat-squish {
      animation: mascotPat 0.52s var(--spring);
    }

    .mascot-img {
      width: 100%;
      height: 100%;
      object-fit: contain;
      display: block;
      pointer-events: none;
    }
    .mascot-blink {
      position: absolute;
      pointer-events: none;
      display: none;
    }
    .mascot-blink.show { display: block; }

    /* Floating Speech Bubble above & aligned right so it never clips viewport */
    .speech-bubble {
      position: absolute;
      bottom: calc(100% + 8px);
      right: 6px;
      display: inline-flex;
      align-items: center;
      gap: 7px;
      max-width: 260px;
      padding: 7px 13px;
      border-radius: 16px 16px 4px 16px;
      background: linear-gradient(145deg, rgba(15, 23, 42, 0.94), rgba(30, 41, 78, 0.94));
      backdrop-filter: blur(18px) saturate(165%);
      -webkit-backdrop-filter: blur(18px) saturate(165%);
      border: 1px solid rgba(165, 180, 252, 0.36);
      box-shadow: 0 12px 28px rgba(2, 6, 23, 0.48);
      color: #f8fafc;
      font-size: 12px;
      font-weight: 500;
      line-height: 1.4;
      white-space: nowrap;
      overflow: hidden;
      text-overflow: ellipsis;
      pointer-events: none;
      opacity: 0;
      transform: translateY(8px) scale(0.86);
      transform-origin: right bottom;
      transition: opacity 0.22s var(--smooth), transform 0.34s var(--spring), border-color 0.25s ease;
    }
    .speech-bubble.visible {
      opacity: 1;
      transform: translateY(0) scale(1);
    }
    .mascot-float.tone-warn .speech-bubble {
      border-color: rgba(248, 113, 113, 0.58);
    }
    .mascot-float.tone-pat .speech-bubble {
      border-color: rgba(244, 114, 182, 0.62);
    }
    .speech-dot {
      width: 6.5px;
      height: 6.5px;
      border-radius: 50%;
      flex-shrink: 0;
      background: #818cf8;
      box-shadow: 0 0 8px rgba(129, 140, 248, 0.85);
    }
    .mascot-float.tone-busy .speech-dot { background: #38bdf8; box-shadow: 0 0 8px #38bdf8; animation: pulse 1s infinite; }
    .mascot-float.tone-write .speech-dot { background: #a78bfa; box-shadow: 0 0 8px #a78bfa; animation: pulse 1s infinite; }
    .mascot-float.tone-warn .speech-dot { background: #f87171; box-shadow: 0 0 8px #f87171; animation: pulse 0.9s infinite; }
    .mascot-float.tone-pat .speech-dot { background: #f472b6; box-shadow: 0 0 8px #f472b6; }

    /* Heart & sparkle particles */
    .particle-layer {
      position: absolute;
      inset: 0;
      pointer-events: none;
      overflow: visible;
    }
    .particle {
      position: absolute;
      left: 50%;
      top: 34%;
      font-size: 15px;
      font-weight: 700;
      pointer-events: none;
      animation: particleRise 0.95s var(--smooth) forwards;
    }

    @keyframes mascotFloat {
      0%, 100% { transform: translateY(0px); }
      50% { transform: translateY(-6px); }
    }
    @keyframes mascotHop {
      0% { transform: scale(1, 1) translateY(0); }
      28% { transform: scale(1.08, 0.9) translateY(3px); }
      60% { transform: scale(0.95, 1.07) translateY(-12px); }
      100% { transform: scale(1, 1) translateY(0); }
    }
    @keyframes mascotBusy {
      0%, 100% { transform: rotate(-2.5deg) translateY(0); }
      50% { transform: rotate(2.5deg) translateY(-4px); }
    }
    @keyframes mascotAlert {
      0%, 100% { transform: translateY(0) scale(1); }
      35% { transform: translateY(-9px) scale(1.04); }
      70% { transform: translateY(0) scale(0.98); }
    }
    @keyframes mascotPat {
      0% { transform: scale(1, 1); }
      30% { transform: scale(1.16, 0.84) translateY(5px); }
      65% { transform: scale(0.94, 1.08) translateY(-6px); }
      100% { transform: scale(1, 1); }
    }
    @keyframes particleRise {
      0% { opacity: 0; transform: translate(0, 0) scale(0.5); }
      20% { opacity: 1; }
      100% { opacity: 0; transform: translate(var(--tx), var(--ty)) scale(1.3) rotate(var(--rot)); }
    }

    /* ================= iOS 26 Light Liquid Glass Theme ================= */
    .island-layer.light-theme .island {
      background: linear-gradient(145deg, rgba(255, 255, 255, 0.76), rgba(241, 245, 249, 0.72));
      border-color: rgba(255, 255, 255, 0.88);
      color: #0f172a;
      box-shadow:
        0 14px 38px rgba(15, 23, 42, 0.14),
        0 0 0 1px rgba(15, 23, 42, 0.06),
        inset 0 1px 0 rgba(255, 255, 255, 0.96),
        inset 0 -1px 0 rgba(99, 102, 241, 0.1);
    }
    .island-layer.light-theme .island::before {
      background: linear-gradient(130deg, rgba(255, 255, 255, 0.72) 0%, rgba(255, 255, 255, 0.16) 36%, transparent 65%);
    }
    .island-layer.light-theme .island:hover:not(.expanded) {
      border-color: rgba(99, 102, 241, 0.35);
      box-shadow:
        0 18px 44px rgba(15, 23, 42, 0.18),
        0 0 0 1px rgba(99, 102, 241, 0.14),
        inset 0 1px 0 rgba(255, 255, 255, 1);
    }
    .island-layer.light-theme .island.expanded .pill {
      background: rgba(255, 255, 255, 0.45);
      border-bottom-color: rgba(15, 23, 42, 0.08);
    }
    .island-layer.light-theme .pill-title { color: #0f172a; }
    .island-layer.light-theme .pill-sub { color: #475569; }
    .island-layer.light-theme .sota-pill {
      background: rgba(99, 102, 241, 0.16);
      border-color: rgba(79, 70, 229, 0.36);
      color: #3730a3;
    }
    .island-layer.light-theme .sota-pill.unattended {
      background: rgba(245, 158, 11, 0.16);
      border-color: rgba(217, 119, 6, 0.38);
      color: #b45309;
    }
    .mode-bar {
      display: flex;
      align-items: center;
      gap: 5px;
      padding: 4px;
      border-radius: 12px;
      background: rgba(255, 255, 255, 0.05);
      border: 1px solid rgba(255, 255, 255, 0.08);
    }
    .mode-chip {
      flex: 1;
      border: 1px solid transparent;
      background: transparent;
      color: rgba(226, 232, 240, 0.72);
      font-size: 11px;
      font-weight: 600;
      padding: 5px 6px;
      border-radius: 9px;
      cursor: pointer;
      transition: background 0.18s ease, color 0.18s ease, border-color 0.18s ease;
    }
    .mode-chip:hover { color: #fff; background: rgba(255, 255, 255, 0.08); }
    .mode-chip.active {
      background: rgba(99, 102, 241, 0.28);
      border-color: rgba(129, 140, 248, 0.45);
      color: #fff;
    }
    .mode-chip.active.unattended {
      background: rgba(245, 158, 11, 0.26);
      border-color: rgba(251, 191, 36, 0.48);
      color: #fef3c7;
    }
    .island-layer.light-theme .mode-bar {
      background: rgba(15, 23, 42, 0.04);
      border-color: rgba(15, 23, 42, 0.09);
    }
    .island-layer.light-theme .mode-chip { color: #475569; }
    .island-layer.light-theme .mode-chip:hover { color: #0f172a; background: rgba(15, 23, 42, 0.06); }
    .island-layer.light-theme .mode-chip.active {
      background: rgba(79, 70, 229, 0.14);
      border-color: rgba(79, 70, 229, 0.36);
      color: #3730a3;
    }
    .island-layer.light-theme .mode-chip.active.unattended {
      background: rgba(245, 158, 11, 0.18);
      border-color: rgba(217, 119, 6, 0.4);
      color: #b45309;
    }
    .apr-stack-actions {
      display: inline-flex;
      gap: 4px;
      margin-left: auto;
      flex-shrink: 0;
    }
    .stack-mini-btn {
      width: 22px;
      height: 22px;
      border-radius: 6px;
      border: 1px solid rgba(255, 255, 255, 0.14);
      background: rgba(255, 255, 255, 0.08);
      color: #e2e8f0;
      font-size: 12px;
      font-weight: 700;
      line-height: 1;
      cursor: pointer;
      display: inline-flex;
      align-items: center;
      justify-content: center;
    }
    .stack-mini-btn.ok:hover { background: rgba(16, 185, 129, 0.28); border-color: rgba(16, 185, 129, 0.5); color: #a7f3d0; }
    .stack-mini-btn.no:hover { background: rgba(239, 68, 68, 0.28); border-color: rgba(239, 68, 68, 0.5); color: #fecaca; }
    .island-layer.light-theme .stack-mini-btn {
      border-color: rgba(15, 23, 42, 0.12);
      background: rgba(255, 255, 255, 0.85);
      color: #334155;
    }
    .island-layer.light-theme .stack-mini-btn.ok:hover {
      background: rgba(16, 185, 129, 0.18);
      border-color: rgba(5, 150, 105, 0.45);
      color: #047857;
    }
    .island-layer.light-theme .stack-mini-btn.no:hover {
      background: rgba(239, 68, 68, 0.16);
      border-color: rgba(220, 38, 38, 0.42);
      color: #b91c1c;
    }
    .island-layer.light-theme .icon-btn {
      background: rgba(15, 23, 42, 0.05);
      border-color: rgba(15, 23, 42, 0.1);
      color: #334155;
    }
    .island-layer.light-theme .icon-btn:hover {
      background: rgba(99, 102, 241, 0.12);
      border-color: rgba(99, 102, 241, 0.3);
      color: #3730a3;
    }
    .island-layer.light-theme .apr-card {
      background: rgba(255, 255, 255, 0.72);
      border-color: rgba(15, 23, 42, 0.09);
      box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.9);
    }
    .island-layer.light-theme .apr-batch-bar {
      background: rgba(79, 70, 229, 0.08);
      border-color: rgba(79, 70, 229, 0.2);
    }
    .island-layer.light-theme .apr-batch-title { color: #1e293b; }
    .island-layer.light-theme .apr-stack-wrap::before,
    .island-layer.light-theme .apr-stack-wrap::after {
      background: rgba(255, 255, 255, 0.62);
      border-color: rgba(15, 23, 42, 0.08);
    }
    .island-layer.light-theme .apr-stack-item {
      background: rgba(241, 245, 249, 0.85);
      border-color: rgba(15, 23, 42, 0.09);
    }
    .island-layer.light-theme .apr-stack-cmd { color: #1e293b; }
    .island-layer.light-theme .apr-action { color: #0f172a; }
    .island-layer.light-theme .apr-impact { color: #475569; }
    .island-layer.light-theme .badge {
      background: rgba(15, 23, 42, 0.06);
      border-color: rgba(15, 23, 42, 0.1);
      color: #334155;
    }
    .island-layer.light-theme .code-box {
      background: rgba(241, 245, 249, 0.85);
      border-color: rgba(15, 23, 42, 0.1);
      color: #1e293b;
    }
    .island-layer.light-theme .diff-add { color: #15803d; }
    .island-layer.light-theme .diff-del { color: #b91c1c; }
    .island-layer.light-theme .diff-hunk { color: #4338ca; }
    .island-layer.light-theme .job-row {
      background: rgba(255, 255, 255, 0.72);
      border-color: rgba(15, 23, 42, 0.09);
      color: #1e293b;
    }
    .island-layer.light-theme .btn-secondary {
      background: rgba(255, 255, 255, 0.78);
      border-color: rgba(15, 23, 42, 0.12);
      color: #1e293b;
    }
    .island-layer.light-theme .btn-secondary:hover {
      background: rgba(255, 255, 255, 0.96);
      border-color: rgba(99, 102, 241, 0.35);
    }
    .island-layer.light-theme .input {
      background: rgba(255, 255, 255, 0.85);
      border-color: rgba(15, 23, 42, 0.14);
      color: #0f172a;
    }
    .island-layer.light-theme .idle-hint { color: #475569; }
    .island-layer.light-theme .ws-label { color: #64748b; }
    .island-layer.light-theme .ws-chip {
      background: rgba(255, 255, 255, 0.75);
      border-color: rgba(15, 23, 42, 0.12);
      color: #334155;
    }
    .island-layer.light-theme .ws-chip.active {
      background: rgba(79, 70, 229, 0.12);
      border-color: rgba(79, 70, 229, 0.42);
      color: #3730a3;
    }
    .island-layer.light-theme .metrics-bar {
      background: rgba(255, 255, 255, 0.62);
      border-color: rgba(15, 23, 42, 0.09);
      box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.9);
      color: #475569;
    }
    .island-layer.light-theme .metrics-bar .m-val { color: #4f46e5; }
    .island-layer.light-theme .err-msg { color: #dc2626; }
    .mascot-float.light-theme .speech-bubble {
      background: linear-gradient(145deg, rgba(255, 255, 255, 0.86), rgba(241, 245, 249, 0.82));
      border-color: rgba(255, 255, 255, 0.95);
      color: #0f172a;
      box-shadow: 0 10px 28px rgba(15, 23, 42, 0.14), 0 0 0 1px rgba(15, 23, 42, 0.06);
    }
  `;
  shadow.appendChild(style);

  // Build persistent Shadow DOM skeleton once (enables true CSS spring animations!)
  const root = document.createElement("div");
  root.innerHTML = `
    <div class="island-layer hidden" id="island-layer">
      <div class="island" id="island">
        <div class="pill" id="pill-toggle">
          <img class="brand-icon" id="brand-icon" alt="" draggable="false" />
          <span class="dot" id="status-dot"></span>
          <div class="eq-bars" id="eq-bars">
            <span></span><span></span><span></span>
          </div>
          <div class="pill-info">
            <div class="pill-title-row">
              <div class="pill-title" id="pill-title">Cyrene Bridge</div>
              <span class="sota-pill" id="sota-pill" title="SOTA 自治模式已开启">SOTA</span>
            </div>
            <div class="pill-sub" id="pill-sub">连接中…</div>
          </div>
          <div class="pill-actions">
            <button class="icon-btn" id="btn-panel-mini" type="button" title="打开侧边控制台">控制台</button>
            <button class="icon-btn" id="btn-fold" type="button" title="展开">展开</button>
          </div>
        </div>
        <div class="drawer" id="drawer">
          <div class="drawer-inner">
            <div class="body" id="island-body"></div>
          </div>
        </div>
      </div>
    </div>

    <div class="mascot-float hidden" id="mascot-float">
      <div class="speech-bubble" id="speech-bubble">
        <span class="speech-dot"></span>
        <span class="speech-text" id="speech-text"></span>
      </div>
      <div class="mascot-hit" id="mascot-hit" title="单击摸摸 Gemini-chan · 拖拽移动 · 双击回位">
        <div class="mascot-aura"></div>
        <div class="mascot-body" id="mascot-body">
          <img class="mascot-img" id="mascot-img" alt="Gemini-chan" draggable="false" />
          <img class="mascot-blink" id="mascot-blink" alt="" draggable="false" />
        </div>
        <div class="particle-layer" id="particle-layer"></div>
      </div>
    </div>
  `;
  shadow.appendChild(root);

  // Persistent element references
  const islandLayer = shadow.getElementById("island-layer");
  const islandEl = shadow.getElementById("island");
  const pillToggle = shadow.getElementById("pill-toggle");
  const brandIcon = shadow.getElementById("brand-icon");
  const statusDot = shadow.getElementById("status-dot");
  const eqBars = shadow.getElementById("eq-bars");
  const pillTitle = shadow.getElementById("pill-title");
  const sotaPill = shadow.getElementById("sota-pill");
  const pillSub = shadow.getElementById("pill-sub");
  const btnPanelMini = shadow.getElementById("btn-panel-mini");
  const btnFold = shadow.getElementById("btn-fold");
  const islandBody = shadow.getElementById("island-body");

  const mascotFloat = shadow.getElementById("mascot-float");
  const mascotHit = shadow.getElementById("mascot-hit");
  const mascotBody = shadow.getElementById("mascot-body");
  const mascotImg = shadow.getElementById("mascot-img");
  const mascotBlink = shadow.getElementById("mascot-blink");
  const speechBubble = shadow.getElementById("speech-bubble");
  const speechText = shadow.getElementById("speech-text");
  const particleLayer = shadow.getElementById("particle-layer");

  brandIcon.src = chrome.runtime.getURL("assets/icons/icon48.png");

  function applyMascotPosition() {
    const maxLeft = -(window.innerWidth - 156);
    const maxUp = -(window.innerHeight - 156);
    dragOffset.dx = Math.max(maxLeft, Math.min(16, dragOffset.dx));
    dragOffset.dy = Math.max(maxUp, Math.min(12, dragOffset.dy));
    mascotFloat.style.transform = `translate3d(${dragOffset.dx}px, ${dragOffset.dy}px, 0)`;
  }
  applyMascotPosition();
  window.addEventListener("resize", applyMascotPosition);

  // ------------------------------------------------------------------ Read-only Gemini Web generating detector
  // Strictly observes button visibility only; never reads chat text or modifies Gemini DOM.

  const STOP_BUTTON_SELECTORS = [
    'button[aria-label*="Stop" i]',
    'button[aria-label*="停止"]',
    '[data-test-id*="stop" i]',
    'button[mattooltip*="Stop" i]',
    'button[mattooltip*="停止"]',
  ].join(",");

  function detectGeminiGenerating() {
    if (document.hidden) return false;
    try {
      const candidates = document.querySelectorAll(STOP_BUTTON_SELECTORS);
      for (const el of candidates) {
        if (!el || host.contains(el)) continue;
        const rect = el.getBoundingClientRect();
        if (rect.width > 0 && rect.height > 0) {
          const styleObj = window.getComputedStyle(el);
          if (styleObj.visibility !== "hidden" && styleObj.display !== "none" && parseFloat(styleObj.opacity) > 0.05) {
            return true;
          }
        }
      }
    } catch {}
    return false;
  }

  // ------------------------------------------------------------------ Adaptive Theme & Local Metrics

  function detectPageIsLight() {
    try {
      for (const el of [document.body, document.documentElement]) {
        if (!el) continue;
        const bg = window.getComputedStyle(el).backgroundColor;
        const m = bg && bg.match(/rgba?\(\s*(\d+),\s*(\d+),\s*(\d+)(?:,\s*([\d.]+))?\)/);
        if (m) {
          const a = m[4] === undefined ? 1 : parseFloat(m[4]);
          if (a > 0.1) {
            const lum = 0.299 * Number(m[1]) + 0.587 * Number(m[2]) + 0.114 * Number(m[3]);
            return lum > 155;
          }
        }
      }
    } catch {}
    return window.matchMedia && window.matchMedia("(prefers-color-scheme: light)").matches;
  }

  let lastIslandThemePref = null;
  let lastIslandIsLight = null;
  let themeCheckTick = 0;

  function applyIslandTheme(st, forceCheck = true) {
    const pref = st?.settings?.theme || "auto";
    const prefChanged = pref !== lastIslandThemePref;
    if (!forceCheck && !prefChanged) {
      if (pref !== "auto") return;
      if (++themeCheckTick % 8 !== 0) return;
    }
    lastIslandThemePref = pref;
    const isLight = pref === "light" ? true : pref === "dark" ? false : detectPageIsLight();
    if (isLight !== lastIslandIsLight) {
      lastIslandIsLight = isLight;
      islandLayer.classList.toggle("light-theme", isLight);
      mascotFloat.classList.toggle("light-theme", isLight);
    }
  }

  // Strictly local in-memory Gemini Web metrics (never persisted or sent to backend).
  const geminiMetrics = {
    path: location.pathname,
    turns: 0,
    contextTokens: 0,
    lastScanMs: 0,
    genStartMs: 0,
    genStartTok: 0,
    liveGenSec: 0,
    liveTokPerSec: 0,
    lastGenSec: 0,
    lastGenTokPerSec: 0,
  };

  function estimateTokens(text) {
    if (!text) return 0;
    const cjk = (text.match(/[\u4e00-\u9fff\u3040-\u30ff\uac00-\ud7af]/g) || []).length;
    const rest = Math.max(0, text.length - cjk);
    return Math.round(cjk / 1.5 + rest / 4);
  }

  function formatTok(n) {
    if (!n || n < 1) return "0";
    if (n < 1000) return String(n);
    return `${(n / 1000).toFixed(1)}k`;
  }

  function formatUnattendedLeft(untilUnix) {
    const u = Number(untilUnix || 0);
    if (!u) return "";
    const sec = Math.floor(u - Date.now() / 1000);
    if (sec <= 0) return "已到期";
    if (sec < 60) return `${sec}s`;
    const h = Math.floor(sec / 3600);
    const m = Math.floor((sec % 3600) / 60);
    return h > 0 ? `${h}h${String(m).padStart(2, "0")}m` : `${m}m`;
  }

  function formatElapsed(sec) {
    const s = Math.max(0, Number(sec || 0));
    if (s < 60) return `${s.toFixed(1)}s`;
    const m = Math.floor(s / 60);
    return `${m}m ${String(Math.floor(s % 60)).padStart(2, "0")}s`;
  }

  function updateGeminiMetrics(isGenerating) {
    if (document.hidden) return false;
    const now = Date.now();
    if (location.pathname !== geminiMetrics.path) {
      geminiMetrics.path = location.pathname;
      geminiMetrics.turns = 0;
      geminiMetrics.contextTokens = 0;
      geminiMetrics.genStartMs = 0;
      geminiMetrics.genStartTok = 0;
      geminiMetrics.liveGenSec = 0;
      geminiMetrics.liveTokPerSec = 0;
      geminiMetrics.lastGenSec = 0;
      geminiMetrics.lastGenTokPerSec = 0;
    }

    let changed = false;
    try {
      const userEls = document.querySelectorAll('user-query, [data-test-id="user-query"]');
      let modelEls = document.querySelectorAll('model-response, [data-test-id="model-response"]');
      if (!modelEls.length) modelEls = document.querySelectorAll("message-content");

      const turns = Math.max(userEls.length, modelEls.length);
      const lastModelEl = modelEls.length ? modelEls[modelEls.length - 1] : null;
      const lastModelTok = lastModelEl ? estimateTokens(lastModelEl.textContent || "") : 0;

      if (turns !== geminiMetrics.turns || now - geminiMetrics.lastScanMs > 2500) {
        geminiMetrics.lastScanMs = now;
        let totalTok = 0;
        for (const el of userEls) totalTok += estimateTokens(el.textContent || "");
        for (const el of modelEls) totalTok += estimateTokens(el.textContent || "");
        if (turns !== geminiMetrics.turns || Math.abs(totalTok - geminiMetrics.contextTokens) >= 20) {
          geminiMetrics.turns = turns;
          geminiMetrics.contextTokens = totalTok;
          changed = true;
        }
      }

      if (isGenerating) {
        if (!geminiMetrics.genStartMs) {
          geminiMetrics.genStartMs = now;
          geminiMetrics.genStartTok = lastModelTok;
          geminiMetrics.liveGenSec = 0;
          geminiMetrics.liveTokPerSec = 0;
        } else {
          const sec = (now - geminiMetrics.genStartMs) / 1000;
          const deltaTok = Math.max(0, lastModelTok - geminiMetrics.genStartTok);
          geminiMetrics.liveGenSec = sec;
          geminiMetrics.liveTokPerSec = sec >= 0.4 && deltaTok > 0 ? Math.round(deltaTok / sec) : 0;
        }
        changed = true;
      } else if (geminiMetrics.genStartMs) {
        if (geminiMetrics.liveGenSec >= 0.3) {
          geminiMetrics.lastGenSec = geminiMetrics.liveGenSec;
          geminiMetrics.lastGenTokPerSec = geminiMetrics.liveTokPerSec;
        }
        geminiMetrics.genStartMs = 0;
        geminiMetrics.genStartTok = 0;
        geminiMetrics.liveGenSec = 0;
        geminiMetrics.liveTokPerSec = 0;
        changed = true;
      }
    } catch {}
    return changed;
  }

  let idleMetricTick = 0;
  let lastUnattendedTick = -1;
  let lastUnattendedExpireRefreshMs = 0;
  setInterval(() => {
    if (!currentState || document.hidden) return;
    applyIslandTheme(currentState, false);
    const enabled = currentState.settings?.thinkingDetectEnabled !== false;
    const metricsOn = currentState.settings?.metricsEnabled !== false;
    const next = enabled || metricsOn ? detectGeminiGenerating() : false;
    const thinkingChanged = next !== geminiThinking;
    if (thinkingChanged) {
      geminiThinking = next;
      updateMascot(currentState);
    }
    let metricsChanged = false;
    if (metricsOn) {
      const shouldScan = geminiThinking || expanded || thinkingChanged || (++idleMetricTick % 6 === 0);
      if (shouldScan) {
        metricsChanged = updateGeminiMetrics(geminiThinking);
      }
    }
    let unattendedTickChanged = false;
    const execMode = currentState.status?.execution_mode || "";
    const uUntil = Number(currentState.status?.unattended_until || 0);
    if (execMode === "unattended" && uUntil > 0) {
      const sec = Math.floor(uUntil - Date.now() / 1000);
      const curTick = sec <= 0 ? 0 : sec < 60 ? sec : 60 + Math.floor(sec / 60);
      if (curTick !== lastUnattendedTick) {
        lastUnattendedTick = curTick;
        unattendedTickChanged = true;
      }
      const nowMs = Date.now();
      if (sec <= 0 && nowMs - lastUnattendedExpireRefreshMs >= 5000) {
        lastUnattendedExpireRefreshMs = nowMs;
        rpc({ type: "REFRESH" }).catch(() => {});
      }
    } else if (lastUnattendedTick !== -1) {
      lastUnattendedTick = -1;
    }
    if (thinkingChanged || unattendedTickChanged || (metricsOn && metricsChanged && (geminiThinking || expanded))) {
      render();
    }
  }, 500);

  // ------------------------------------------------------------------ helpers

  function rpc(msg) {
    return new Promise((resolve, reject) => {
      chrome.runtime.sendMessage(msg, (res) => {
        if (chrome.runtime.lastError) {
          reject(new Error(chrome.runtime.lastError.message));
          return;
        }
        if (!res?.ok) {
          reject(new Error(res?.error || "请求失败"));
          return;
        }
        resolve(res.data);
      });
    });
  }

  function esc(str) {
    return String(str ?? "")
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;");
  }

  function formatDiffHTML(diffText) {
    const lines = String(diffText || "").split("\n").slice(0, 60);
    return lines
      .map((line) => {
        const safe = esc(line);
        if (line.startsWith("+") && !line.startsWith("+++"))
          return `<span class="diff-add">${safe}</span>`;
        if (line.startsWith("-") && !line.startsWith("---"))
          return `<span class="diff-del">${safe}</span>`;
        if (line.startsWith("@@"))
          return `<span class="diff-hunk">${safe}</span>`;
        return safe;
      })
      .join("\n");
  }

  function decisionLabel(opt) {
    switch (opt) {
      case "allow_once":
        return "允许本次";
      case "allow_similar":
        return "允许同类命令";
      case "allow_all":
        return "总是允许";
      case "deny":
        return "拒绝";
      case "cancel":
        return "取消";
      default:
        return opt;
    }
  }

  function spawnRipple(btn, e) {
    if (!btn) return;
    const rect = btn.getBoundingClientRect();
    const size = Math.max(rect.width, rect.height);
    const span = document.createElement("span");
    span.className = "ripple";
    span.style.width = `${size}px`;
    span.style.height = `${size}px`;
    const x = (e?.clientX ?? rect.left + rect.width / 2) - rect.left - size / 2;
    const y = (e?.clientY ?? rect.top + rect.height / 2) - rect.top - size / 2;
    span.style.left = `${x}px`;
    span.style.top = `${y}px`;
    btn.appendChild(span);
    setTimeout(() => span.remove(), 480);
  }

  function triggerIslandPop() {
    islandEl.classList.remove("pop");
    void islandEl.offsetWidth;
    islandEl.classList.add("pop");
  }

  const SVG_ICO = {
    zap: `<svg class="ico" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><polygon points="13 2 3 14 12 14 11 22 21 10 12 10 13 2"></polygon></svg>`,
    play: `<svg class="ico" viewBox="0 0 24 24" fill="currentColor" stroke="none"><polygon points="6 4 20 12 6 20 6 4"></polygon></svg>`,
    check: `<svg class="ico" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><polyline points="20 6 9 17 4 12"></polyline></svg>`,
    refresh: `<svg class="ico" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M21 12a9 9 0 1 1-2.64-6.36"></path><polyline points="21 3 21 9 15 9"></polyline></svg>`,
    panel: `<svg class="ico" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect x="3" y="3" width="18" height="18" rx="2"></rect><line x1="15" y1="3" x2="15" y2="21"></line></svg>`,
    heart: `<svg style="width:13px;height:13px;display:block;" viewBox="0 0 24 24" fill="currentColor"><path d="M12 21.35l-1.45-1.32C5.4 15.36 2 12.28 2 8.5 2 5.42 4.42 3 7.5 3c1.74 0 3.41.81 4.5 2.09C13.09 3.81 14.76 3 16.5 3 19.58 3 22 5.42 22 8.5c0 3.78-3.4 6.86-8.55 11.54L12 21.35z"/></svg>`,
    sparkle: `<svg style="width:13px;height:13px;display:block;" viewBox="0 0 24 24" fill="currentColor"><path d="M12 2l2.1 6.2L20 10.5l-5.9 2.3L12 19l-2.1-6.2L4 10.5l5.9-2.3L12 2z"/></svg>`,
    star: `<svg style="width:12px;height:12px;display:block;" viewBox="0 0 24 24" fill="currentColor"><polygon points="12 2 15.09 8.26 22 9.27 17 14.14 18.18 21.02 12 17.77 5.82 21.02 7 14.14 2 9.27 8.91 8.26 12 2"/></svg>`,
  };

  function spawnPatParticles() {
    const shapes = [SVG_ICO.heart, SVG_ICO.sparkle, SVG_ICO.star, SVG_ICO.heart, SVG_ICO.sparkle];
    const colors = ["#f472b6", "#c084fc", "#38bdf8", "#fb7185", "#fde047"];
    for (let i = 0; i < 7; i++) {
      const p = document.createElement("span");
      p.className = "particle";
      p.innerHTML = shapes[i % shapes.length];
      p.style.color = colors[i % colors.length];
      const tx = (Math.random() - 0.5) * 96;
      const ty = -(36 + Math.random() * 52);
      const rot = `${(Math.random() - 0.5) * 44}deg`;
      p.style.setProperty("--tx", `${tx.toFixed(1)}px`);
      p.style.setProperty("--ty", `${ty.toFixed(1)}px`);
      p.style.setProperty("--rot", rot);
      p.style.animationDelay = `${i * 35}ms`;
      particleLayer.appendChild(p);
      setTimeout(() => p.remove(), 1020);
    }
  }

  function scheduleBlink(mood) {
    if (blinkTimer) clearTimeout(blinkTimer);
    const meta = blinkMeta[mood];
    if (!meta) {
      mascotBlink.classList.remove("show");
      return;
    }
    mascotBlink.src = chrome.runtime.getURL(`assets/gemini-chan/blink/${mood}.webp`);
    mascotBlink.style.left = `${((meta.x / meta.w) * 100).toFixed(3)}%`;
    mascotBlink.style.top = `${((meta.y / meta.h) * 100).toFixed(3)}%`;
    mascotBlink.style.width = `${((meta.bw / meta.w) * 100).toFixed(3)}%`;
    mascotBlink.style.height = `${((meta.bh / meta.h) * 100).toFixed(3)}%`;

    const loop = () => {
      blinkTimer = setTimeout(() => {
        mascotBlink.classList.add("show");
        setTimeout(() => {
          mascotBlink.classList.remove("show");
          loop();
        }, 150);
      }, 2600 + Math.random() * 3200);
    };
    loop();
  }

  function moodTone(mood) {
    if (mood === "context_warn" || mood === "context_danger" || mood === "error") return "tone-warn";
    if (mood === "pat" || mood === "cache_happy" || mood === "cache_proud") return "tone-pat";
    if (mood === "writing" || mood === "drawing") return "tone-write";
    if (mood === "reading" || mood === "searching" || mood === "running" || mood === "working" || mood === "thinking") return "tone-busy";
    if (mood === "sleeping") return "tone-sleep";
    return "tone-idle";
  }

  function updateMascot(st) {
    const petEnabled = st.settings?.petEnabled !== false;
    mascotFloat.classList.toggle("hidden", !petEnabled);
    if (!petEnabled) return;

    let mood = st.petMood || "idle";
    let bubbleMsg = st.petBubble || "";

    // Pure-chat "思考中" detection: only kicks in when Gemini is generating and
    // Gemini-chan isn't busy with a higher-priority MCP tool, approval, or pat.
    const thinkingEnabled = st.settings?.thinkingDetectEnabled !== false;
    const hasPending = (st.approvals || []).length > 0;
    const hasRunning = (st.jobs || []).some((j) => j.status === "running");
    if (
      thinkingEnabled &&
      geminiThinking &&
      !hasPending &&
      !hasRunning &&
      mood === "idle"
    ) {
      mood = "thinking";
      bubbleMsg = "思考中…";
    }

    const tone = moodTone(mood);
    const dragging = mascotFloat.classList.contains("dragging");
    const isLight = mascotFloat.classList.contains("light-theme");
    mascotFloat.className = `mascot-float ${tone}${dragging ? " dragging" : ""}${isLight ? " light-theme" : ""}`;

    if (mood !== lastMood) {
      lastMood = mood;
      mascotImg.src = chrome.runtime.getURL(`assets/gemini-chan/${mood}.webp`);
      scheduleBlink(mood);
      mascotBody.classList.remove("hop", "pat-squish");
      void mascotBody.offsetWidth;
      mascotBody.classList.add(mood === "pat" ? "pat-squish" : "hop");
    }

    const isBusy =
      mood === "reading" ||
      mood === "searching" ||
      mood === "writing" ||
      mood === "running" ||
      mood === "working" ||
      mood === "thinking";
    const isAlert = mood === "context_warn" || mood === "context_danger";

    mascotBody.classList.toggle("busy-sway", isBusy);
    mascotBody.classList.toggle("alert-hop", isAlert);

    const finalBubble =
      bubbleMsg || (mascotHovered ? st.petMessage || "Cyrene Bridge 运行中" : "");
    if (finalBubble) {
      speechText.textContent = finalBubble;
      speechBubble.classList.add("visible");
    } else {
      speechBubble.classList.remove("visible");
    }
  }

  // ------------------------------------------------------------------ Draggable + Pat Mascot Interactions

  let dragStart = null;
  let movedDuringDrag = false;

  mascotHit.addEventListener("pointerdown", (e) => {
    if (e.button !== 0) return;
    mascotHit.setPointerCapture(e.pointerId);
    dragStart = {
      pointerId: e.pointerId,
      x: e.clientX,
      y: e.clientY,
      dx: dragOffset.dx,
      dy: dragOffset.dy,
    };
    movedDuringDrag = false;
  });

  mascotHit.addEventListener("pointermove", (e) => {
    if (!dragStart || e.pointerId !== dragStart.pointerId) return;
    const mx = e.clientX - dragStart.x;
    const my = e.clientY - dragStart.y;
    if (!movedDuringDrag && Math.hypot(mx, my) > 5) {
      movedDuringDrag = true;
      mascotFloat.classList.add("dragging");
    }
    if (movedDuringDrag) {
      dragOffset.dx = dragStart.dx + mx;
      dragOffset.dy = dragStart.dy + my;
      applyMascotPosition();
    }
  });

  const endDrag = (e) => {
    if (!dragStart || e.pointerId !== dragStart.pointerId) return;
    if (mascotHit.hasPointerCapture(e.pointerId)) {
      mascotHit.releasePointerCapture(e.pointerId);
    }
    mascotFloat.classList.remove("dragging");
    if (movedDuringDrag) {
      saveMascotOffset();
    }
    dragStart = null;
  };
  mascotHit.addEventListener("pointerup", endDrag);
  mascotHit.addEventListener("pointercancel", endDrag);

  mascotHit.addEventListener("mouseenter", () => {
    mascotHovered = true;
    if (currentState) updateMascot(currentState);
  });
  mascotHit.addEventListener("mouseleave", () => {
    mascotHovered = false;
    if (currentState) updateMascot(currentState);
  });

  mascotHit.addEventListener("click", (e) => {
    e.stopPropagation();
    if (movedDuringDrag) {
      movedDuringDrag = false;
      return;
    }
    mascotBody.classList.remove("pat-squish", "hop");
    void mascotBody.offsetWidth;
    mascotBody.classList.add("pat-squish");
    spawnPatParticles();
    rpc({ type: "PAT_PET" }).catch(() => {});
  });

  mascotHit.addEventListener("dblclick", (e) => {
    e.stopPropagation();
    dragOffset = { dx: 0, dy: 0 };
    saveMascotOffset();
    applyMascotPosition();
    mascotBody.classList.remove("hop");
    void mascotBody.offsetWidth;
    mascotBody.classList.add("hop");
  });

  // ------------------------------------------------------------------ Island event bindings

  function toggleExpand() {
    expanded = !expanded;
    const firstApproval = currentState?.approvals?.[0] || null;
    if (!expanded && firstApproval) {
      manualCollapseForId = firstApproval.id;
    }
    triggerIslandPop();
    render();
  }

  pillToggle.addEventListener("click", () => toggleExpand());

  btnFold.addEventListener("click", (e) => {
    e.stopPropagation();
    spawnRipple(btnFold, e);
    toggleExpand();
  });

  btnPanelMini.addEventListener("click", (e) => {
    e.stopPropagation();
    spawnRipple(btnPanelMini, e);
    rpc({ type: "OPEN_SIDEPANEL" }).catch(() => {});
  });

  islandBody.addEventListener("click", async (e) => {
    const btn = e.target.closest("button");
    if (!btn || btn.disabled) return;
    spawnRipple(btn, e);

    if (btn.id === "btn-open-panel") {
      rpc({ type: "OPEN_SIDEPANEL" }).catch(() => {});
      return;
    }

    if (btn.id === "btn-refresh") {
      const orig = btn.innerHTML;
      btn.innerHTML = `<span class="inline-row">${SVG_ICO.refresh}<span>刷新中…</span></span>`;
      btn.disabled = true;
      try {
        await rpc({ type: "REFRESH" });
        btn.innerHTML = `<span class="inline-row">${SVG_ICO.check}<span>已刷新</span></span>`;
        if (refreshFlashTimer) clearTimeout(refreshFlashTimer);
        refreshFlashTimer = setTimeout(() => {
          if (btn.isConnected) {
            btn.innerHTML = orig;
            btn.disabled = false;
          }
        }, 900);
      } catch {
        btn.innerHTML = orig;
        btn.disabled = false;
      }
      return;
    }

    if (btn.hasAttribute("data-toggle-apr-stack")) {
      approvalsExpandedAll = !approvalsExpandedAll;
      if (currentState) renderBody(currentState);
      return;
    }

    const batchDecision = btn.getAttribute("data-decide-batch");
    if (batchDecision) {
      const ids = (currentState?.approvals || []).map((a) => a.id).filter(Boolean);
      if (!ids.length) return;
      busyId = "__batch__";
      renderBody(currentState);
      try {
        await rpc({ type: "APPROVAL_DECIDE_BATCH", ids, decision: batchDecision });
      } finally {
        busyId = "";
        approvalsExpandedAll = false;
        if ((currentState?.approvals || []).length === 0) {
          expanded = false;
        }
        if (currentState) render();
      }
      return;
    }

    const decideId = btn.getAttribute("data-decide");
    if (decideId) {
      const decision = btn.getAttribute("data-opt");
      busyId = decideId;
      renderBody(currentState);
      let decidedOk = false;
      try {
        await rpc({ type: "APPROVAL_DECIDE", id: decideId, decision });
        decidedOk = true;
      } finally {
        busyId = "";
        if (decidedOk) {
          const remaining = (currentState?.approvals || []).filter((a) => a.id !== decideId);
          if (remaining.length === 0) {
            expanded = false;
          }
        }
        if (currentState) render();
      }
      return;
    }

    const stopJobId = btn.getAttribute("data-stop-job");
    if (stopJobId) {
      btn.disabled = true;
      btn.textContent = "停止中…";
      rpc({ type: "JOB_STOP", id: stopJobId }).catch(() => {
        btn.disabled = false;
        btn.textContent = "停止";
      });
    }

    const wsId = btn.getAttribute("data-set-ws");
    if (wsId && !btn.classList.contains("active")) {
      btn.disabled = true;
      rpc({ type: "SET_DEFAULT_WORKSPACE", id: wsId }).catch(() => {
        btn.disabled = false;
      });
      return;
    }

    const nextMode = btn.getAttribute("data-set-mode");
    if (nextMode && !btn.classList.contains("active")) {
      btn.disabled = true;
      rpc({
        type: "SET_EXECUTION_MODE",
        mode: nextMode,
        ttl_minutes: nextMode === "unattended" ? 240 : 0,
      }).catch(() => {
        btn.disabled = false;
      });
    }
  });

  // Collapse the island when clicking anywhere outside it on the page.
  document.addEventListener(
    "pointerdown",
    (e) => {
      if (!expanded) return;
      const path = e.composedPath ? e.composedPath() : [];
      if (path.includes(islandEl)) return;
      const firstApproval = currentState?.approvals?.[0] || null;
      if (firstApproval) {
        manualCollapseForId = firstApproval.id;
      }
      expanded = false;
      render();
    },
    true
  );

  islandBody.addEventListener("submit", async (e) => {
    const form = e.target.closest("#island-login-form");
    if (!form) return;
    e.preventDefault();
    const pw = shadow.getElementById("island-pw")?.value || "";
    const errEl = shadow.getElementById("island-err");
    try {
      await rpc({ type: "LOGIN", password: pw });
    } catch (err) {
      if (errEl) errEl.textContent = err.message || "登录失败";
    }
  });

  // ------------------------------------------------------------------ render

  function renderBody(st) {
    if (!st) return;
    const approvals = st.approvals || [];
    const runningJobs = (st.jobs || []).filter((j) => j.status === "running");

    const bodyKey = JSON.stringify({
      c: st.connected,
      a: st.authenticated,
      e: st.error || "",
      busy: busyId,
      stack: approvalsExpandedAll,
      sota: Boolean(st.status?.sota_mode),
      mode: st.status?.execution_mode || "",
      until: Number(st.status?.unattended_until || 0),
      uLeft: st.status?.execution_mode === "unattended" ? formatUnattendedLeft(st.status?.unattended_until) : "",
      uStats: st.status?.unattended_stats ? [st.status.unattended_stats.commands, st.status.unattended_stats.fail_streak] : null,
      aprs: approvals.map((x) => [x.id, x.action, x.risk, x.command, x.diff]),
      jobs: runningJobs.map((j) => [j.id, j.command]),
      ws: (st.status?.workspaces || []).map((w) => [
        w.id,
        Boolean(w.is_default),
        w.git_branch || "",
        w.git_dirty || 0,
      ]),
      m:
        st.settings?.metricsEnabled !== false
          ? [
              geminiMetrics.turns,
              Math.round(geminiMetrics.contextTokens / 50),
              geminiThinking ? Math.round(geminiMetrics.liveGenSec) : Math.round(geminiMetrics.lastGenSec * 10),
              geminiThinking ? geminiMetrics.liveTokPerSec : geminiMetrics.lastGenTokPerSec,
            ]
          : null,
    });
    if (bodyKey === lastBodyKey) return;
    lastBodyKey = bodyKey;

    if (!st.connected) {
      islandBody.innerHTML = `
        <div class="err-msg">${esc(st.error || "后端未连接")}</div>
        <div class="quick-grid">
          <button class="btn btn-secondary" id="btn-refresh" type="button">重试连接</button>
          <button class="btn btn-primary" id="btn-open-panel" type="button">打开侧边控制台</button>
        </div>
      `;
      return;
    }

    if (!st.authenticated) {
      islandBody.innerHTML = `
        <form class="login-form" id="island-login-form">
          <input class="input" id="island-pw" type="password" placeholder="面板密码" autocomplete="current-password" required />
          <button class="btn btn-primary" type="submit">登录</button>
        </form>
        <div class="err-msg" id="island-err">${esc(st.error || "")}</div>
      `;
      return;
    }

    if (approvals.length <= 1) {
      approvalsExpandedAll = false;
    }

    const buildSingleCard = (a) => {
      const opts = (a.allow_options || ["allow_once", "deny"])
        .map((opt) => {
          const cls =
            opt === "deny" || opt === "cancel"
              ? "btn-danger"
              : opt === "allow_once"
              ? "btn-primary"
              : "btn-secondary";
          return `<button class="btn ${cls}" type="button" data-decide="${esc(a.id)}" data-opt="${esc(opt)}" ${busyId === a.id ? "disabled" : ""}>${esc(decisionLabel(opt))}</button>`;
        })
        .join("");

      const cmdOrDiff = a.command
        ? `<div class="code-box">$ ${esc(a.command)}</div>`
        : a.diff
        ? `<div class="code-box">${formatDiffHTML(a.diff)}</div>`
        : "";

      return `
        <div class="apr-card">
          <div class="apr-head">
            <div class="apr-action">
              <span>${esc(a.action)}</span>
              <span class="badge">${esc(a.workspace_id || "bridge")}</span>
              <span class="badge risk-${esc(a.risk || "unknown")}">${esc(a.risk || "ask")}</span>
            </div>
          </div>
          ${a.impact ? `<div class="apr-impact">${esc(a.impact)}</div>` : ""}
          ${cmdOrDiff}
          <div class="btn-row">${opts}</div>
        </div>
      `;
    };

    let aprCards = "";
    if (approvals.length >= 2 && !approvalsExpandedAll) {
      const batchBusy = busyId === "__batch__";
      const rows = approvals
        .map((a) => {
          const summary = a.command
            ? `$ ${a.command}`
            : a.impact || (a.targets || []).join(", ") || a.action;
          return `
            <div class="apr-stack-item" title="${esc(summary)}">
              <span class="badge">${esc(a.workspace_id || "bridge")}</span>
              <span class="badge risk-${esc(a.risk || "unknown")}">${esc(a.risk || "ask")}</span>
              <span class="apr-stack-cmd">${esc(summary)}</span>
              <span class="apr-stack-actions">
                <button class="stack-mini-btn ok" type="button" title="允许此项" data-decide="${esc(a.id)}" data-opt="allow_once" ${busyId === a.id || batchBusy ? "disabled" : ""}>✓</button>
                <button class="stack-mini-btn no" type="button" title="拒绝此项" data-decide="${esc(a.id)}" data-opt="deny" ${busyId === a.id || batchBusy ? "disabled" : ""}>×</button>
              </span>
            </div>
          `;
        })
        .join("");
      aprCards = `
        <div class="apr-stack-wrap">
          <div class="apr-card">
            <div class="apr-head">
              <div class="apr-action">
                <span>已堆叠 ${approvals.length} 项待审批</span>
              </div>
              <button class="btn btn-secondary" type="button" style="padding:3px 9px;font-size:11px;" data-toggle-apr-stack="1">展开逐项</button>
            </div>
            <div class="apr-stack-list">${rows}</div>
            <div class="btn-row">
              <button class="btn btn-primary" type="button" data-decide-batch="allow_once" ${batchBusy ? "disabled" : ""}>${batchBusy ? "处理中…" : `全部允许 (${approvals.length})`}</button>
              <button class="btn btn-danger" type="button" data-decide-batch="deny" ${batchBusy ? "disabled" : ""}>全部拒绝</button>
            </div>
          </div>
        </div>
      `;
    } else if (approvals.length >= 2) {
      const batchBusy = busyId === "__batch__";
      const bar = `
        <div class="apr-batch-bar">
          <span class="apr-batch-title"><span>共 ${approvals.length} 项待审批</span><button class="btn btn-secondary" type="button" style="padding:2px 8px;font-size:10.5px;" data-toggle-apr-stack="1">收起堆叠</button></span>
          <div style="display:flex;gap:6px;">
            <button class="btn btn-primary" type="button" style="padding:4px 10px;font-size:11px;" data-decide-batch="allow_once" ${batchBusy ? "disabled" : ""}>${batchBusy ? "处理中…" : `全部允许 (${approvals.length})`}</button>
            <button class="btn btn-danger" type="button" style="padding:4px 10px;font-size:11px;" data-decide-batch="deny" ${batchBusy ? "disabled" : ""}>全部拒绝</button>
          </div>
        </div>
      `;
      aprCards = bar + approvals.map(buildSingleCard).join("");
    } else if (approvals.length === 1) {
      aprCards = buildSingleCard(approvals[0]);
    }

    const jobsHTML = runningJobs
      .map(
        (j) => `
        <div class="job-row">
          <span class="inline-row" style="overflow:hidden;"><span style="color:#38bdf8;display:inline-flex;">${SVG_ICO.play}</span><span style="overflow:hidden;text-overflow:ellipsis;white-space:nowrap;">${esc(j.command)}</span></span>
          <button class="btn btn-danger" type="button" style="padding:4px 9px;font-size:11px;" data-stop-job="${esc(j.id)}">停止</button>
        </div>
      `
      )
      .join("");

    const execMode = st.status?.execution_mode || (st.status?.sota_mode ? "sota" : "standard");
    const unattendedLeft = execMode === "unattended" ? formatUnattendedLeft(st.status?.unattended_until) : "";
    const uStats = st.status?.unattended_stats;
    const uStatsText =
      execMode === "unattended" && uStats ? ` · 命令 ${uStats.commands}/${uStats.max_commands}` : "";
    const modeIdleBadge =
      execMode === "unattended"
        ? `<span class="inline-row" style="color:#fcd34d;">${SVG_ICO.zap}<span>无人值守${unattendedLeft ? ` · ${unattendedLeft}` : ""}${uStatsText}</span></span>`
        : execMode === "sota"
        ? `<span class="inline-row" style="color:#a5b4fc;">${SVG_ICO.zap}<span>SOTA 自治中</span></span>`
        : `<span>空闲中</span>`;
    const emptyHint =
      !approvals.length && !runningJobs.length
        ? `<div class="idle-hint">${modeIdleBadge}<span>${st.status?.workspaces?.length || 0} 个工作区就绪</span></div>`
        : "";

    const workspaces = st.status?.workspaces || [];
    const wsBarHTML =
      workspaces.length > 1
        ? `<div class="ws-bar"><span class="ws-label">工作区</span>${workspaces
            .map(
              (w) => {
                const gitMeta = w.git_repo && w.git_branch
                  ? `<span style="opacity:.72;font-size:10px;font-family:monospace;">${esc(w.git_branch)}${w.git_dirty > 0 ? `·${w.git_dirty}` : ""}</span>`
                  : "";
                const title = `${w.path}${w.git_branch ? ` (${w.git_branch}${w.git_dirty > 0 ? `, ${w.git_dirty} 变更` : ""})` : ""}`;
                return `<button class="ws-chip ${w.is_default ? "active" : ""}" type="button" data-set-ws="${esc(w.id)}" title="${esc(title)}">${w.is_default ? `<i class="ws-dot"></i>` : ""}<span>${esc(w.id)}</span>${gitMeta}</button>`;
              }
            )
            .join("")}</div>`
        : "";

    const metricsOn = st.settings?.metricsEnabled !== false;
    let metricsHTML = "";
    if (metricsOn && geminiMetrics.turns > 0) {
      const rightText = geminiThinking
        ? geminiMetrics.liveTokPerSec > 0
          ? `${formatElapsed(geminiMetrics.liveGenSec)} · ~${geminiMetrics.liveTokPerSec} tok/s`
          : `思考中 ${formatElapsed(geminiMetrics.liveGenSec)}`
        : geminiMetrics.lastGenTokPerSec > 0
        ? `上轮 ~${geminiMetrics.lastGenTokPerSec} tok/s · ${formatElapsed(geminiMetrics.lastGenSec)}`
        : "本地估算";
      metricsHTML = `
        <div class="metrics-bar">
          <span>第 <span class="m-val">${geminiMetrics.turns}</span> 轮 · 约 <span class="m-val">${formatTok(geminiMetrics.contextTokens)}</span> tok</span>
          <span class="m-val">${rightText}</span>
        </div>
      `;
    }

    const modeBarHTML = `
      <div class="mode-bar" role="group" aria-label="快捷切换执行模式">
        <button class="mode-chip ${execMode === "standard" ? "active" : ""}" type="button" data-set-mode="standard">标准</button>
        <button class="mode-chip ${execMode === "sota" ? "active" : ""}" type="button" data-set-mode="sota">SOTA</button>
        <button class="mode-chip ${execMode === "unattended" ? "active unattended" : ""}" type="button" data-set-mode="unattended">${execMode === "unattended" ? `无人值守${unattendedLeft ? ` ${unattendedLeft}` : ""}` : "无人值守 4h"}</button>
      </div>
    `;

    islandBody.innerHTML = `
      ${aprCards}
      ${jobsHTML}
      ${emptyHint}
      ${metricsHTML}
      ${wsBarHTML}
      ${modeBarHTML}
      <div class="quick-grid">
        <button class="btn btn-secondary" id="btn-refresh" type="button"><span class="inline-row">${SVG_ICO.refresh}<span>刷新状态</span></span></button>
        <button class="btn btn-primary" id="btn-open-panel" type="button"><span class="inline-row">${SVG_ICO.panel}<span>控制台</span></span></button>
      </div>
    `;
  }

  function render() {
    if (!currentState) return;
    applyIslandTheme(currentState);
    const islandEnabled = currentState.settings?.islandEnabled !== false;
    islandLayer.classList.toggle("hidden", !islandEnabled);

    // Always update independent floating Gemini-chan even if island is hidden
    updateMascot(currentState);
    if (!islandEnabled) return;

    const approvals = currentState.approvals || [];
    const runningJobs = (currentState.jobs || []).filter((j) => j.status === "running");
    const firstApproval = approvals[0] || null;
    const act = currentState.activity;
    const hasLiveActivity = Boolean(act && act.active && Date.now() - act.ts < 12000);
    const execMode = currentState.status?.execution_mode || (currentState.status?.sota_mode ? "sota" : "standard");
    const sotaOn = execMode === "sota" || execMode === "unattended";

    if (firstApproval && manualCollapseForId !== firstApproval.id) {
      expanded = true;
    } else if (!firstApproval) {
      manualCollapseForId = null;
    }

    let dotClass = "";
    let title = "Cyrene Bridge";
    let sub = currentState.petMessage || "";
    let showEq = false;

    if (!currentState.connected) {
      dotClass = "";
      title = "Cyrene Bridge · 离线";
    } else if (!currentState.authenticated) {
      dotClass = "auth";
      title = "Cyrene Bridge · 未登录";
    } else if (approvals.length > 0) {
      dotClass = "warn";
      title = `待审批 (${approvals.length}) · ${firstApproval.action}`;
      sub =
        firstApproval.command ||
        (firstApproval.targets || []).join(", ") ||
        firstApproval.workspace_id ||
        "";
    } else if (runningJobs.length > 0) {
      dotClass = "run";
      title = `执行命令 (${runningJobs.length})`;
      sub = runningJobs[0].command || "运行中…";
      showEq = true;
    } else if (hasLiveActivity) {
      dotClass = "run";
      title = `Cyrene · ${act.label || "执行工具"}`;
      sub = act.target || currentState.petMessage || "";
      showEq = true;
    } else if (currentState.settings?.metricsEnabled !== false && geminiThinking) {
      dotClass = "run";
      title = geminiMetrics.liveTokPerSec > 0 ? "Gemini · 生成中" : "Gemini · 思考中";
      sub =
        geminiMetrics.liveTokPerSec > 0
          ? `${formatElapsed(geminiMetrics.liveGenSec)} · ~${geminiMetrics.liveTokPerSec} tok/s`
          : `已耗时 ${formatElapsed(geminiMetrics.liveGenSec)}`;
      showEq = true;
    } else {
      dotClass = "ok";
      title = "Cyrene Bridge";
    }

    islandEl.classList.toggle("expanded", expanded);
    islandEl.classList.toggle("has-approval", approvals.length > 0);
    islandEl.classList.toggle("has-mode", sotaOn && currentState.authenticated);
    islandEl.classList.toggle(
      "has-active",
      !approvals.length && (runningJobs.length > 0 || hasLiveActivity || (currentState.settings?.metricsEnabled !== false && geminiThinking))
    );

    statusDot.className = `dot ${dotClass}`;
    eqBars.classList.toggle("active", showEq);
    sotaPill.classList.toggle("active", sotaOn && currentState.authenticated);
    sotaPill.classList.toggle("unattended", execMode === "unattended" && currentState.authenticated);
    if (execMode === "unattended") {
      const left = formatUnattendedLeft(currentState.status?.unattended_until);
      sotaPill.textContent = left ? `无人 ${left}` : "无人值守";
      sotaPill.title = left ? `无人值守模式（剩余 ${left}）` : "无人值守模式";
    } else {
      sotaPill.textContent = "SOTA";
      sotaPill.title = "SOTA 自治模式";
    }
    pillTitle.textContent = title;
    pillSub.textContent = sub;
    btnFold.textContent = expanded ? "收起" : "展开";
    btnFold.title = expanded ? "收起" : "展开";

    if (currentState.petPulseSeq && currentState.petPulseSeq !== lastPulseSeq) {
      lastPulseSeq = currentState.petPulseSeq;
      // Avoid scale-bouncing the expanded panel while the user is reading or clicking approvals.
      if (!expanded) {
        triggerIslandPop();
      }
    }

    renderBody(currentState);
  }

  // Preload Gemini-chan sprites so mood transitions never flicker.
  const PRELOAD_MOODS = [
    "idle", "thinking", "reading", "writing", "running", "searching",
    "working", "delegating", "drawing", "pat", "cache_happy", "cache_proud",
    "context_warn", "context_danger", "error", "sleeping",
  ];
  for (const m of PRELOAD_MOODS) {
    const img = new Image();
    img.src = chrome.runtime.getURL(`assets/gemini-chan/${m}.webp`);
  }

  // Long-lived port to receive live STATE_UPDATE pushes from background.js
  // without requiring the broad "tabs" permission.
  let islandPort = null;
  let portReconnectTimer = null;

  function connectPort() {
    if (portReconnectTimer) {
      clearTimeout(portReconnectTimer);
      portReconnectTimer = null;
    }
    if (!chrome.runtime?.id) return;
    try {
      const port = chrome.runtime.connect({ name: "cyrene-island" });
      islandPort = port;
      port.onMessage.addListener((msg) => {
        if (msg?.type === "STATE_UPDATE" && msg.state) {
          currentState = msg.state;
          render();
        }
      });
      port.onDisconnect.addListener(() => {
        if (islandPort === port) islandPort = null;
        if (!chrome.runtime?.id) return;
        portReconnectTimer = setTimeout(connectPort, 800);
      });
    } catch {
      if (chrome.runtime?.id) {
        portReconnectTimer = setTimeout(connectPort, 1500);
      }
    }
  }

  connectPort();

  chrome.runtime.onMessage.addListener((msg) => {
    if (msg?.type === "STATE_UPDATE" && msg.state) {
      currentState = msg.state;
      render();
    }
  });

  rpc({ type: "GET_STATE" })
    .then((st) => {
      currentState = st;
      render();
    })
    .catch(() => {});
})();

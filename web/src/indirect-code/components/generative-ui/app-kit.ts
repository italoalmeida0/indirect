/**
 * Prebuilt Personal App frontend helper kit (`indirect/app`).
 *
 * Served as a standalone, cacheable ES module at `/api/indirect-code/apps/lib/app-kit.js`
 * (and mapped in Obscura app lint as `"indirect/app"`). Exclusively available to
 * Personal Apps (never Talk widgets). Only `"react"` is imported statically.
 *
 * Design hygiene:
 *  - ZERO hardcoded hex colors, ZERO raw Tailwind palette classes
 *  - Uses ONLY `--gu-*` CSS variables, declared `--app-*` layout tokens,
 *    `color-mix(...)`, `rgba(...)`, or `transparent`
 *  - Font weights strictly `400` and `500`
 */

export const APP_KIT_MODULE_SPECIFIER = "indirect/app";

/** Named export surface of indirect/app (for AST validation and import auditing). */
export const APP_KIT_EXPORTS = [
  "rpc",
  "rpcStream",
  "useAppQuery",
  "useAppMutation",
  "useAppStream",
  "useAppEvent",
  "useAppMeta",
  "useAppToast",
  "AppToaster",
  "AppShell",
  "KanbanBoard",
  "DataTable",
  "SearchBar",
  "FilterPills",
  "FileBrowser",
  "AiChatPanel",
  "Modal",
  "SlideOver",
  "EmptyState",
  "ConfirmButton",
  "KeyValueList",
] as const;

export const APP_KIT_CSS = `
:root {
  --gu-border: var(--gu-line);
  --app-sidebar-w: 236px;
  --app-topbar-h: 54px;
  --app-radius: 12px;
  --app-radius-lg: 16px;
  --app-backdrop: rgba(0, 0, 0, 0.48);
}
[data-theme="light"] {
  --gu-border: var(--gu-line);
  --app-backdrop: rgba(0, 0, 0, 0.24);
}
html, body {
  height: 100%;
  min-height: 100%;
}
html[data-fullscreen="true"] body {
  overflow: hidden;
}
body {
  background: var(--gu-bg);
  color: var(--gu-text);
  font-size: 13.5px;
  line-height: 1.5;
  overflow: hidden;
}
#app-root {
  height: 100%;
  min-height: 100vh;
  width: 100%;
  display: flex;
  flex-direction: column;
  overflow: hidden;
}
:where(#app-root *) {
  min-width: 0;
}

/* ---- AppShell ---- */
.app-shell,
.gu-app-shell {
  display: flex;
  width: 100%;
  height: 100%;
  min-height: 100vh;
  background: var(--gu-bg);
  color: var(--gu-text);
  overflow: hidden;
}
.app-shell .gu-input,
.app-shell .gu-select,
.app-shell .gu-textarea,
.gu-app-shell .gu-input,
.gu-app-shell .gu-select,
.gu-app-shell .gu-textarea {
  background: var(--gu-bg);
  border: 1px solid var(--gu-border);
}
.app-shell .gu-input:hover:not(:focus),
.app-shell .gu-select:hover:not(:focus),
.app-shell .gu-textarea:hover:not(:focus),
.gu-app-shell .gu-input:hover:not(:focus),
.gu-app-shell .gu-select:hover:not(:focus),
.gu-app-shell .gu-textarea:hover:not(:focus) {
  border-color: color-mix(in oklab, var(--gu-text) 24%, var(--gu-border));
}
.app-shell .gu-card,
.gu-app-shell .gu-card {
  background: var(--gu-elev);
  border: 1px solid var(--gu-border);
}
.app-sidebar {
  flex: 0 0 var(--app-sidebar-w);
  width: var(--app-sidebar-w);
  display: flex;
  flex-direction: column;
  background: var(--gu-elev);
  border-right: 1px solid var(--gu-line);
  overflow: hidden;
}
.app-brand {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 14px 16px;
  min-height: var(--app-topbar-h);
  border-bottom: 1px solid var(--gu-line);
}
.app-brand-icon {
  flex: 0 0 auto;
  width: 28px;
  height: 28px;
  border-radius: 8px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  background: color-mix(in oklab, var(--gu-brand) 16%, var(--gu-fill));
  color: var(--gu-brand);
  font-size: 14px;
  font-weight: 500;
}
.app-brand-text {
  display: flex;
  flex-direction: column;
  min-width: 0;
  flex: 1 1 auto;
}
.app-brand-title {
  font-size: 13.5px;
  font-weight: 500;
  color: var(--gu-text);
  line-height: 1.25;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.app-brand-subtitle {
  font-size: 11.5px;
  font-weight: 400;
  color: var(--gu-text-faint);
  line-height: 1.3;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.app-nav {
  flex: 1 1 auto;
  overflow-y: auto;
  padding: 10px 8px;
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.app-nav-item {
  appearance: none;
  cursor: pointer;
  display: flex;
  align-items: center;
  gap: 9px;
  width: 100%;
  min-height: 34px;
  padding: 6px 10px;
  border: 0;
  border-radius: 8px;
  background: transparent;
  color: var(--gu-text-dim);
  font: inherit;
  font-size: 13px;
  font-weight: 500;
  text-align: left;
  transition: background 120ms ease, color 120ms ease;
}
.app-nav-item:hover {
  background: color-mix(in oklab, var(--gu-text) 6%, transparent);
  color: var(--gu-text);
}
.app-nav-item[aria-current="page"],
.app-nav-item.is-active {
  background: color-mix(in oklab, var(--gu-brand) 14%, var(--gu-fill));
  color: var(--gu-text);
}
.app-nav-item:focus-visible {
  outline: 2px solid var(--gu-brand);
  outline-offset: -2px;
}
.app-nav-icon {
  flex: 0 0 auto;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 18px;
  color: inherit;
  opacity: 0.85;
}
.app-nav-label {
  flex: 1 1 auto;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.app-nav-badge {
  flex: 0 0 auto;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  min-width: 20px;
  height: 18px;
  padding: 0 6px;
  border-radius: 999px;
  font-size: 11px;
  font-weight: 500;
  font-variant-numeric: tabular-nums;
  background: var(--gu-fill);
  color: var(--gu-text-dim);
}
.app-nav-item.is-active .app-nav-badge {
  background: color-mix(in oklab, var(--gu-brand) 22%, transparent);
  color: var(--gu-text);
}
.app-sidebar-footer {
  flex: 0 0 auto;
  padding: 10px 12px;
  border-top: 1px solid var(--gu-line);
  font-size: 12px;
  color: var(--gu-text-faint);
}
.app-main {
  flex: 1 1 auto;
  display: flex;
  flex-direction: column;
  min-width: 0;
  height: 100%;
  overflow: hidden;
}
.app-topbar {
  flex: 0 0 auto;
  min-height: var(--app-topbar-h);
  padding: 10px 20px;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  border-bottom: 1px solid var(--gu-line);
  background: var(--gu-bg);
}
.app-topbar-heading {
  display: flex;
  align-items: center;
  gap: 10px;
  min-width: 0;
}
.app-topbar-title {
  font-size: 15px;
  font-weight: 500;
  letter-spacing: -0.015em;
  color: var(--gu-text);
  margin: 0;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.app-topbar-actions {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}
.app-main-body {
  flex: 1 1 auto;
  overflow-y: auto;
  overflow-x: clip;
  padding: 20px;
}
.app-mobile-nav {
  display: none;
}

@media (max-width: 768px) {
  .app-shell {
    flex-direction: column;
  }
  .app-sidebar {
    display: none;
  }
  .app-topbar {
    padding: 10px 14px;
  }
  .app-mobile-nav {
    display: flex;
    align-items: center;
    gap: 6px;
    padding: 8px 12px;
    border-bottom: 1px solid var(--gu-line);
    background: var(--gu-elev);
    overflow-x: auto;
    -webkit-overflow-scrolling: touch;
    scrollbar-width: none;
  }
  .app-mobile-nav::-webkit-scrollbar {
    display: none;
  }
  .app-mobile-nav .app-nav-item {
    width: auto;
    flex: 0 0 auto;
    min-height: 32px;
    padding: 5px 10px;
  }
  .app-main-body {
    padding: 14px;
  }
}

/* ---- SearchBar ---- */
.app-search-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  width: 100%;
}
.app-search-wrap {
  position: relative;
  flex: 1 1 220px;
  display: flex;
  align-items: center;
}
.app-search-icon {
  position: absolute;
  left: 10px;
  color: var(--gu-text-faint);
  pointer-events: none;
  display: inline-flex;
}
.app-search-input {
  padding-left: 32px !important;
  padding-right: 30px !important;
}
.app-search-clear {
  position: absolute;
  right: 6px;
  width: 22px;
  height: 22px;
  border: 0;
  border-radius: 6px;
  background: transparent;
  color: var(--gu-text-faint);
  cursor: pointer;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  font-size: 14px;
}
.app-search-clear:hover {
  background: var(--gu-fill);
  color: var(--gu-text);
}

/* ---- KanbanBoard ---- */
.app-kanban {
  display: flex;
  align-items: flex-start;
  gap: 14px;
  overflow-x: auto;
  padding-bottom: 8px;
  width: 100%;
}
.app-kanban-col {
  flex: 1 0 264px;
  max-width: 360px;
  display: flex;
  flex-direction: column;
  gap: 10px;
  padding: 12px;
  border-radius: var(--app-radius);
  background: var(--gu-elev);
  border: 1px solid var(--gu-line);
  transition: border-color 140ms ease, background 140ms ease;
}
.app-kanban-col.is-drag-over {
  border-color: var(--gu-brand);
  background: color-mix(in oklab, var(--gu-brand) 6%, var(--gu-elev));
}
.app-kanban-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  padding: 2px 2px 6px;
  border-bottom: 1px solid var(--gu-line);
}
.app-kanban-title-group {
  display: flex;
  align-items: center;
  gap: 7px;
  min-width: 0;
}
.app-tone-dot {
  width: 8px;
  height: 8px;
  border-radius: 999px;
  flex: 0 0 auto;
  background: var(--gu-text-faint);
}
.app-tone-dot[data-tone="brand"] { background: var(--gu-brand); }
.app-tone-dot[data-tone="ok"] { background: var(--gu-ok); }
.app-tone-dot[data-tone="warn"] { background: var(--gu-warn); }
.app-tone-dot[data-tone="danger"] { background: var(--gu-danger); }
.app-kanban-title {
  font-size: 13px;
  font-weight: 500;
  color: var(--gu-text);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.app-kanban-cards {
  display: flex;
  flex-direction: column;
  gap: 8px;
  min-height: 36px;
}
.app-kanban-card {
  background: var(--gu-bg);
  border: 1px solid var(--gu-line);
  border-radius: 10px;
  padding: 10px 12px;
  transition: border-color 120ms ease;
}
.app-kanban-card:hover {
  border-color: color-mix(in oklab, var(--gu-brand) 44%, var(--gu-line));
}
.app-kanban-card-actions {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  gap: 4px;
  margin-top: 8px;
  padding-top: 6px;
  border-top: 1px solid color-mix(in oklab, var(--gu-line) 65%, transparent);
}
.app-kanban-add {
  display: flex;
  gap: 6px;
  padding-top: 4px;
}
.app-kanban-empty {
  padding: 14px 8px;
  text-align: center;
  font-size: 12px;
  color: var(--gu-text-faint);
  border: 1px dashed var(--gu-line);
  border-radius: 9px;
}

/* ---- DataTable ---- */
.app-table-card {
  display: flex;
  flex-direction: column;
  gap: 10px;
  width: 100%;
}
.app-table-toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
.app-table-shell {
  border: 1px solid var(--gu-line);
  border-radius: var(--app-radius);
  background: var(--gu-elev);
  overflow: hidden;
}
.app-table-shell .gu-table th {
  position: sticky;
  top: 0;
  z-index: 1;
  background: var(--gu-elev);
}
.app-table-sort-btn {
  appearance: none;
  border: 0;
  background: transparent;
  padding: 0;
  font: inherit;
  color: inherit;
  cursor: pointer;
  display: inline-flex;
  align-items: center;
  gap: 4px;
}
.app-table-sort-btn:hover {
  color: var(--gu-text);
}
.app-table-row-clickable {
  cursor: pointer;
  transition: background 100ms ease;
}
.app-table-row-clickable:hover {
  background: color-mix(in oklab, var(--gu-text) 4%, transparent) !important;
}
.app-table-pager {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  padding: 8px 12px;
  border-top: 1px solid var(--gu-line);
  font-size: 12px;
  color: var(--gu-text-faint);
}

/* ---- FileBrowser ---- */
.app-file-browser {
  display: flex;
  flex-direction: column;
  gap: 10px;
  width: 100%;
}
.app-file-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
.app-breadcrumbs {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 4px;
  font-size: 12.5px;
  color: var(--gu-text-dim);
}
.app-crumb {
  appearance: none;
  border: 0;
  background: transparent;
  color: var(--gu-text-dim);
  font: inherit;
  font-weight: 500;
  padding: 3px 6px;
  border-radius: 6px;
  cursor: pointer;
}
.app-crumb:hover {
  background: var(--gu-fill);
  color: var(--gu-text);
}
.app-crumb.is-current {
  color: var(--gu-text);
}
.app-file-grid {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: 12px;
}
.app-file-grid.has-preview {
  grid-template-columns: minmax(0, 1.1fr) minmax(0, 1.2fr);
}
@media (max-width: 760px) {
  .app-file-grid.has-preview {
    grid-template-columns: minmax(0, 1fr);
  }
}
.app-file-list {
  border: 1px solid var(--gu-line);
  border-radius: var(--app-radius);
  background: var(--gu-elev);
  overflow: hidden;
  display: flex;
  flex-direction: column;
}
.app-file-row {
  appearance: none;
  border: 0;
  border-bottom: 1px solid var(--gu-line);
  background: transparent;
  color: var(--gu-text);
  font: inherit;
  text-align: left;
  width: 100%;
  padding: 9px 12px;
  display: flex;
  align-items: center;
  gap: 10px;
  cursor: pointer;
  transition: background 100ms ease;
}
.app-file-row:last-child {
  border-bottom: 0;
}
.app-file-row:hover {
  background: color-mix(in oklab, var(--gu-text) 5%, transparent);
}
.app-file-row.is-selected {
  background: color-mix(in oklab, var(--gu-brand) 14%, var(--gu-elev));
}
.app-file-name {
  flex: 1 1 auto;
  font-weight: 500;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.app-file-meta {
  flex: 0 0 auto;
  font-size: 11.5px;
  color: var(--gu-text-faint);
  font-variant-numeric: tabular-nums;
}
.app-file-preview {
  border: 1px solid var(--gu-line);
  border-radius: var(--app-radius);
  background: var(--gu-elev);
  padding: 14px 16px;
  overflow: auto;
}

/* ---- AiChatPanel ---- */
.app-chat {
  display: flex;
  flex-direction: column;
  border: 1px solid var(--gu-line);
  border-radius: var(--app-radius);
  background: var(--gu-elev);
  overflow: hidden;
  width: 100%;
}
.app-chat-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  padding: 10px 14px;
  border-bottom: 1px solid var(--gu-line);
}
.app-chat-messages {
  flex: 1 1 auto;
  overflow-y: auto;
  padding: 14px;
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.app-chat-msg {
  max-width: 86%;
  padding: 10px 12px;
  border-radius: 12px;
  font-size: 13px;
  line-height: 1.5;
  white-space: pre-wrap;
  overflow-wrap: anywhere;
}
.app-chat-msg.is-user {
  align-self: flex-end;
  background: var(--gu-accent);
  color: var(--gu-accent-fg);
}
.app-chat-msg.is-assistant {
  align-self: flex-start;
  background: var(--gu-bg);
  border: 1px solid var(--gu-line);
  color: var(--gu-text);
}
.app-chat-composer {
  display: flex;
  align-items: flex-end;
  gap: 8px;
  padding: 10px 12px;
  border-top: 1px solid var(--gu-line);
  background: var(--gu-bg);
}

/* ---- Modal & SlideOver ---- */
.app-overlay {
  position: fixed;
  inset: 0;
  z-index: 60;
  background: var(--app-backdrop);
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 16px;
}
.app-overlay.is-sheet {
  justify-content: flex-end;
  align-items: stretch;
  padding: 0;
}
.app-dialog {
  width: 100%;
  max-height: calc(100vh - 32px);
  display: flex;
  flex-direction: column;
  background: var(--gu-elev);
  border: 1px solid var(--gu-line);
  border-radius: var(--app-radius-lg);
  overflow: hidden;
}
.app-sheet {
  width: 100%;
  height: 100%;
  display: flex;
  flex-direction: column;
  background: var(--gu-elev);
  border-left: 1px solid var(--gu-line);
  overflow: hidden;
}
.app-dialog-head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 12px;
  padding: 14px 18px;
  border-bottom: 1px solid var(--gu-line);
}
.app-dialog-body {
  flex: 1 1 auto;
  overflow-y: auto;
  padding: 16px 18px;
}
.app-dialog-foot {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  gap: 8px;
  padding: 12px 18px;
  border-top: 1px solid var(--gu-line);
}

/* ---- EmptyState & KeyValueList & ConfirmButton ---- */
.app-empty {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  text-align: center;
  gap: 8px;
  padding: 32px 20px;
  border: 1px dashed var(--gu-line);
  border-radius: var(--app-radius);
  background: color-mix(in oklab, var(--gu-elev) 60%, transparent);
}
.app-kv-list {
  display: flex;
  flex-direction: column;
  border: 1px solid var(--gu-line);
  border-radius: var(--app-radius);
  background: var(--gu-elev);
  overflow: hidden;
}
.app-kv-row {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  justify-content: space-between;
  gap: 6px 16px;
  padding: 10px 14px;
  border-bottom: 1px solid var(--gu-line);
}
.app-kv-row:last-child {
  border-bottom: 0;
}
.app-kv-label {
  font-size: 12.5px;
  font-weight: 500;
  color: var(--gu-text-faint);
}
.app-kv-value {
  font-size: 13px;
  font-weight: 400;
  color: var(--gu-text);
  overflow-wrap: anywhere;
}
.app-btn-danger {
  color: var(--gu-danger) !important;
  border-color: color-mix(in oklab, var(--gu-danger) 45%, var(--gu-line)) !important;
  background: color-mix(in oklab, var(--gu-danger) 10%, var(--gu-elev)) !important;
}
.app-btn-danger:hover {
  background: color-mix(in oklab, var(--gu-danger) 16%, var(--gu-elev)) !important;
}

/* ---- AppToaster ---- */
.app-toaster {
  position: fixed;
  z-index: 80;
  display: flex;
  flex-direction: column;
  gap: 8px;
  max-width: min(360px, calc(100vw - 24px));
  pointer-events: none;
}
.app-toaster[data-pos="bottom-right"] { right: 16px; bottom: 16px; }
.app-toaster[data-pos="top-right"] { right: 16px; top: 16px; }
.app-toaster[data-pos="bottom-left"] { left: 16px; bottom: 16px; }
.app-toaster[data-pos="top-left"] { left: 16px; top: 16px; }
.app-toast {
  pointer-events: auto;
  display: flex;
  align-items: flex-start;
  gap: 10px;
  padding: 10px 12px;
  border-radius: 10px;
  background: var(--gu-elev);
  border: 1px solid var(--gu-line);
  color: var(--gu-text);
  font-size: 13px;
  box-shadow: var(--gu-shadow);
}
.app-toast[data-tone="ok"] { border-left: 3px solid var(--gu-ok); }
.app-toast[data-tone="warn"] { border-left: 3px solid var(--gu-warn); }
.app-toast[data-tone="danger"] { border-left: 3px solid var(--gu-danger); }
.app-toast[data-tone="info"] { border-left: 3px solid var(--gu-brand); }
`;

const APP_KIT_MODULE_SOURCE = String.raw`import React, { useState, useEffect, useRef, useCallback, useMemo } from "react";

const h = React.createElement;

function __isObj(v) {
  return !!v && typeof v === "object" && !Array.isArray(v);
}

function __safeKey(v) {
  if (v === undefined) return "undefined";
  try {
    return JSON.stringify(v);
  } catch {
    return String(v);
  }
}

function __postApp(msg) {
  if (typeof window === "undefined") return;
  const target = window.parent && typeof window.parent.postMessage === "function"
    ? window.parent
    : (typeof window.postMessage === "function" ? window : null);
  if (target) target.postMessage(msg, "*");
}

function __makeRpcError(message, code, status, aborted) {
  const e = new Error(message || "Could not complete that action");
  if (aborted) e.name = "AbortError";
  if (code) e.code = code;
  if (typeof status === "number") e.status = status;
  if (aborted) e.aborted = true;
  return e;
}

function __cloneCapabilities(raw) {
  if (Array.isArray(raw)) return raw.slice();
  if (__isObj(raw)) return { ...raw };
  return [];
}

function __defaultMeta() {
  const raw = (typeof window !== "undefined" && __isObj(window.__APP_META__)) ? window.__APP_META__ : {};
  return {
    id: typeof raw.id === "string" ? raw.id : "",
    name: typeof raw.name === "string" ? raw.name : "Personal App",
    description: typeof raw.description === "string" ? raw.description : "",
    capabilities: __cloneCapabilities(raw.capabilities),
    backendStatus: typeof raw.backendStatus === "string" ? raw.backendStatus : "connected",
  };
}

let __bridgeInstalled = false;
let __rpcSeq = 0;
const __rpcPending = Object.create(null);
const __eventListeners = new Map();
const __metaListeners = new Set();
let __currentMeta = null;

function __getMeta() {
  if (!__currentMeta) __currentMeta = __defaultMeta();
  return __currentMeta;
}

function __cleanupRpc(reqId) {
  const entry = __rpcPending[reqId];
  if (!entry) return null;
  delete __rpcPending[reqId];
  if (entry.timer) clearTimeout(entry.timer);
  if (entry.signal && entry.onAbort && typeof entry.signal.removeEventListener === "function") {
    try { entry.signal.removeEventListener("abort", entry.onAbort); } catch {}
  }
  return entry;
}

function __abortRpc(reqId) {
  const entry = __cleanupRpc(reqId);
  if (!entry) return;
  try { __postApp({ __app: "rpcAbort", reqId }); } catch {}
  const err = __makeRpcError(entry.stream ? "Stream cancelled" : "Action cancelled", "aborted", undefined, true);
  if (typeof entry.onError === "function") {
    try { entry.onError(err); } catch {}
  }
  entry.reject(err);
}

function __ensureBridge() {
  if (__bridgeInstalled || typeof window === "undefined" || typeof window.addEventListener !== "function") {
    return;
  }
  __bridgeInstalled = true;
  window.addEventListener("message", (ev) => {
    if (window.parent && window.parent !== window && ev.source !== window.parent) return;
    const d = ev.data;
    if (!__isObj(d) || typeof d.__app !== "string") return;

    if (d.__app === "rpcStream" && typeof d.reqId === "string") {
      const entry = __rpcPending[d.reqId];
      if (!entry) return;
      if (typeof entry.resetTimeout === "function") entry.resetTimeout();
      const chunk = typeof d.delta === "string"
        ? d.delta
        : (typeof d.chunk === "string" ? d.chunk : (typeof d.text === "string" ? d.text : ""));
      if (chunk) {
        entry.fullText += chunk;
        if (typeof entry.onDelta === "function") {
          try { entry.onDelta(chunk, entry.fullText); } catch {}
        }
      }
      return;
    }

    if (d.__app === "rpcDone" && typeof d.reqId === "string") {
      const entry = __cleanupRpc(d.reqId);
      if (!entry) return;
      const data = d.data !== undefined ? d.data : d.result;
      if (entry.stream) {
        if (typeof entry.onDone === "function") {
          try { entry.onDone(data, entry.fullText); } catch {}
        }
        entry.resolve({ data, text: entry.fullText });
      } else {
        entry.resolve(data);
      }
      return;
    }

    if (d.__app === "rpcError" && typeof d.reqId === "string") {
      const entry = __cleanupRpc(d.reqId);
      if (!entry) return;
      const err = __makeRpcError(
        typeof d.error === "string" ? d.error : (typeof d.message === "string" ? d.message : "Could not complete that action"),
        typeof d.code === "string" ? d.code : undefined,
        typeof d.status === "number" ? d.status : undefined,
        !!d.aborted,
      );
      if (typeof entry.onError === "function") {
        try { entry.onError(err); } catch {}
      }
      entry.reject(err);
      return;
    }

    if (d.__app === "event") {
      const name = typeof d.event === "string" ? d.event : (typeof d.name === "string" ? d.name : "");
      if (!name) return;
      const payload = d.data !== undefined ? d.data : d.payload;
      const exact = __eventListeners.get(name);
      if (exact) {
        for (const fn of Array.from(exact)) {
          try { fn(payload, name); } catch {}
        }
      }
      const wild = __eventListeners.get("*");
      if (wild) {
        for (const fn of Array.from(wild)) {
          try { fn(payload, name); } catch {}
        }
      }
      return;
    }

    if (d.__app === "meta") {
      const src = __isObj(d.meta) ? d.meta : d;
      const prev = __getMeta();
      const next = {
        id: typeof src.id === "string" ? src.id : prev.id,
        name: typeof src.name === "string" ? src.name : prev.name,
        description: typeof src.description === "string" ? src.description : prev.description,
        capabilities: src.capabilities !== undefined ? __cloneCapabilities(src.capabilities) : prev.capabilities,
        backendStatus: typeof src.backendStatus === "string" ? src.backendStatus : prev.backendStatus,
      };
      __currentMeta = next;
      for (const fn of Array.from(__metaListeners)) {
        try { fn(next); } catch {}
      }
    }
  });
  try { __postApp({ __app: "ready" }); } catch {}
}

/**
 * Call a backend RPC method over the host postMessage bridge.
 */
export function rpc(method, payload, opts) {
  __ensureBridge();
  const cfg = __isObj(opts) ? opts : {};
  const signal = cfg.signal;
  const timeoutMs = typeof cfg.timeoutMs === "number" && Number.isFinite(cfg.timeoutMs) && cfg.timeoutMs > 0
    ? cfg.timeoutMs
    : 30000;
  const reqId = "rpc_" + (++__rpcSeq) + "_" + Date.now().toString(36);

  const p = new Promise((resolve, reject) => {
    if (typeof method !== "string" || !method.trim()) {
      reject(__makeRpcError("Action name is required", "invalid_method"));
      return;
    }
    if (signal && signal.aborted) {
      reject(__makeRpcError("Action cancelled", "aborted", undefined, true));
      return;
    }
    const entry = {
      resolve,
      reject,
      stream: false,
      fullText: "",
      signal,
      onAbort: null,
      timer: 0,
      resetTimeout: null,
    };
    entry.resetTimeout = () => {
      if (entry.timer) clearTimeout(entry.timer);
      entry.timer = setTimeout(() => {
        const timed = __cleanupRpc(reqId);
        if (timed) {
          try { __postApp({ __app: "rpcAbort", reqId }); } catch {}
          timed.reject(__makeRpcError("Action timed out", "timeout", 504, false));
        }
      }, timeoutMs);
    };
    entry.resetTimeout();

    if (signal && typeof signal.addEventListener === "function") {
      entry.onAbort = () => __abortRpc(reqId);
      try { signal.addEventListener("abort", entry.onAbort, { once: true }); } catch {}
    }
    __rpcPending[reqId] = entry;
    try {
      __postApp({
        __app: "rpc",
        reqId,
        method: method.trim(),
        payload: payload === undefined ? {} : payload,
        stream: false,
      });
    } catch (err) {
      const failed = __cleanupRpc(reqId);
      if (failed) failed.reject(__makeRpcError(String((err && err.message) || err), "bridge_error"));
    }
  });
  p.abort = () => __abortRpc(reqId);
  p.requestId = reqId;
  return p;
}

/**
 * Call a streaming backend RPC method with incremental delta callbacks.
 */
export function rpcStream(method, payload, handlers) {
  __ensureBridge();
  const cfg = typeof handlers === "function" ? { onDelta: handlers } : (__isObj(handlers) ? handlers : {});
  const onDelta = typeof cfg.onDelta === "function" ? cfg.onDelta : null;
  const onDone = typeof cfg.onDone === "function" ? cfg.onDone : null;
  const onError = typeof cfg.onError === "function" ? cfg.onError : null;
  const signal = cfg.signal;
  const timeoutMs = typeof cfg.timeoutMs === "number" && Number.isFinite(cfg.timeoutMs) && cfg.timeoutMs > 0
    ? cfg.timeoutMs
    : 120000;
  const reqId = "rpcs_" + (++__rpcSeq) + "_" + Date.now().toString(36);

  const p = new Promise((resolve, reject) => {
    if (typeof method !== "string" || !method.trim()) {
      const err = __makeRpcError("Action name is required", "invalid_method");
      if (onError) { try { onError(err); } catch {} }
      reject(err);
      return;
    }
    if (signal && signal.aborted) {
      const err = __makeRpcError("Stream cancelled", "aborted", undefined, true);
      if (onError) { try { onError(err); } catch {} }
      reject(err);
      return;
    }
    const entry = {
      resolve,
      reject,
      onDelta,
      onDone,
      onError,
      stream: true,
      fullText: "",
      signal,
      onAbort: null,
      timer: 0,
      resetTimeout: null,
    };
    entry.resetTimeout = () => {
      if (entry.timer) clearTimeout(entry.timer);
      entry.timer = setTimeout(() => {
        const timed = __cleanupRpc(reqId);
        if (timed) {
          try { __postApp({ __app: "rpcAbort", reqId }); } catch {}
          const err = __makeRpcError("Stream timed out", "timeout", 504, false);
          if (typeof timed.onError === "function") { try { timed.onError(err); } catch {} }
          timed.reject(err);
        }
      }, timeoutMs);
    };
    entry.resetTimeout();

    if (signal && typeof signal.addEventListener === "function") {
      entry.onAbort = () => __abortRpc(reqId);
      try { signal.addEventListener("abort", entry.onAbort, { once: true }); } catch {}
    }
    __rpcPending[reqId] = entry;
    try {
      __postApp({
        __app: "rpc",
        reqId,
        method: method.trim(),
        payload: payload === undefined ? {} : payload,
        stream: true,
      });
    } catch (err) {
      const failed = __cleanupRpc(reqId);
      const wrapped = __makeRpcError(String((err && err.message) || err), "bridge_error");
      if (failed) {
        if (typeof failed.onError === "function") { try { failed.onError(wrapped); } catch {} }
        failed.reject(wrapped);
      }
    }
  });
  if (onError) p.catch(() => {});
  p.abort = () => __abortRpc(reqId);
  p.requestId = reqId;
  return p;
}

/**
 * Subscribe to real-time backend push events.
 */
export function useAppEvent(eventName, handler) {
  const fnRef = useRef(handler);
  fnRef.current = handler;
  const namesKey = Array.isArray(eventName) ? eventName.join("\u0000") : String(eventName || "");

  useEffect(() => {
    __ensureBridge();
    const names = Array.isArray(eventName)
      ? eventName.filter((n) => typeof n === "string" && n.length > 0)
      : (typeof eventName === "string" && eventName.length > 0 ? [eventName] : []);
    if (names.length === 0) return;

    const listener = (payload, evName) => {
      if (typeof fnRef.current === "function") fnRef.current(payload, evName);
    };
    for (const n of names) {
      let set = __eventListeners.get(n);
      if (!set) {
        set = new Set();
        __eventListeners.set(n, set);
      }
      set.add(listener);
    }
    return () => {
      for (const n of names) {
        const set = __eventListeners.get(n);
        if (set) {
          set.delete(listener);
          if (set.size === 0) __eventListeners.delete(n);
        }
      }
    };
  }, [namesKey]);
}

/**
 * Reactive backend RPC query hook with optional polling and live event invalidation.
 */
export function useAppQuery(method, params, opts) {
  const cfg = __isObj(opts) ? opts : {};
  const enabled = cfg.enabled !== false;
  const pollMs = typeof cfg.pollMs === "number" && Number.isFinite(cfg.pollMs) && cfg.pollMs >= 250 ? cfg.pollMs : 0;
  const timeoutMs = cfg.timeoutMs;
  const paramsKey = __safeKey(params);
  const depsKey = Array.isArray(cfg.deps) ? __safeKey(cfg.deps) : "";

  const [data, setData] = useState(cfg.initialData !== undefined ? cfg.initialData : null);
  const [loading, setLoading] = useState(enabled);
  const [error, setError] = useState(null);

  const mountedRef = useRef(true);
  const seqRef = useRef(0);
  const activeReqRef = useRef(null);
  const paramsRef = useRef(params);
  paramsRef.current = params;

  const refetch = useCallback(() => {
    if (!method || typeof method !== "string") return Promise.resolve(null);
    if (activeReqRef.current && typeof activeReqRef.current.abort === "function") {
      try { activeReqRef.current.abort(); } catch {}
    }
    const seq = ++seqRef.current;
    if (mountedRef.current) {
      setLoading(true);
      setError(null);
    }
    const call = rpc(method, paramsRef.current, { timeoutMs });
    activeReqRef.current = call;
    return call.then(
      (res) => {
        if (mountedRef.current && seqRef.current === seq) {
          setData(res);
          setLoading(false);
          setError(null);
        }
        return res;
      },
      (err) => {
        if (err && err.aborted) return null;
        if (mountedRef.current && seqRef.current === seq) {
          setError(err instanceof Error ? err : new Error(String(err)));
          setLoading(false);
        }
        return null;
      },
    );
  }, [method, paramsKey, timeoutMs]);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      if (activeReqRef.current && typeof activeReqRef.current.abort === "function") {
        try { activeReqRef.current.abort(); } catch {}
      }
    };
  }, []);

  useEffect(() => {
    if (!enabled) {
      setLoading(false);
      return;
    }
    refetch();
  }, [enabled, refetch, depsKey]);

  useEffect(() => {
    if (!enabled || !pollMs) return;
    const id = setInterval(() => {
      refetch();
    }, pollMs);
    return () => clearInterval(id);
  }, [enabled, pollMs, refetch]);

  useAppEvent(enabled ? cfg.subscribeEvent : "", () => {
    if (enabled) refetch();
  });

  return useMemo(() => ({ data, loading, error, refetch, setData }), [data, loading, error, refetch]);
}

/**
 * Backend RPC mutation hook with loading/error tracking and callbacks.
 */
export function useAppMutation(method, opts) {
  const cfg = __isObj(opts) ? opts : {};
  const cbRef = useRef(cfg);
  cbRef.current = cfg;

  const [loading, setLoading] = useState(false);
  const [error, setError] = useState(null);
  const [data, setData] = useState(null);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => { mountedRef.current = false; };
  }, []);

  const reset = useCallback(() => {
    setError(null);
    setData(null);
  }, []);

  const mutate = useCallback((payload, callOpts) => {
    if (mountedRef.current) {
      setLoading(true);
      setError(null);
    }
    const mergedOpts = __isObj(callOpts)
      ? callOpts
      : (cbRef.current.timeoutMs ? { timeoutMs: cbRef.current.timeoutMs } : undefined);
    const p = rpc(method, payload, mergedOpts).then(
      (res) => {
        if (mountedRef.current) {
          setData(res);
          setLoading(false);
          setError(null);
        }
        if (typeof cbRef.current.onSuccess === "function") {
          try { cbRef.current.onSuccess(res, payload); } catch {}
        }
        return res;
      },
      (err) => {
        const e = err instanceof Error ? err : new Error(String(err));
        if (mountedRef.current) {
          setError(e);
          setLoading(false);
        }
        if (typeof cbRef.current.onError === "function") {
          try { cbRef.current.onError(e, payload); } catch {}
        }
        throw e;
      },
    );
    if (typeof cbRef.current.onError === "function") p.catch(() => {});
    return p;
  }, [method]);

  return useMemo(() => ({ mutate, loading, error, data, reset }), [mutate, loading, error, data, reset]);
}

/**
 * Streaming RPC hook with incremental text state, abort, and reset.
 */
export function useAppStream(method, opts) {
  const cfg = __isObj(opts) ? opts : {};
  const timeoutMs = cfg.timeoutMs;
  const [text, setText] = useState("");
  const [streaming, setStreaming] = useState(false);
  const [error, setError] = useState(null);

  const mountedRef = useRef(true);
  const activeRef = useRef(null);

  const abort = useCallback(() => {
    if (activeRef.current && typeof activeRef.current.abort === "function") {
      try { activeRef.current.abort(); } catch {}
      activeRef.current = null;
    }
    if (mountedRef.current) setStreaming(false);
  }, []);

  const reset = useCallback(() => {
    abort();
    if (mountedRef.current) {
      setText("");
      setError(null);
    }
  }, [abort]);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      if (activeRef.current && typeof activeRef.current.abort === "function") {
        try { activeRef.current.abort(); } catch {}
        activeRef.current = null;
      }
    };
  }, []);

  const run = useCallback((payload, runOpts) => {
    abort();
    if (mountedRef.current) {
      setText("");
      setError(null);
      setStreaming(true);
    }
    const rCfg = __isObj(runOpts) ? runOpts : {};
    const call = rpcStream(method, payload, {
      timeoutMs: rCfg.timeoutMs || timeoutMs,
      signal: rCfg.signal,
      onDelta: (delta, full) => {
        if (mountedRef.current) setText(full);
        if (typeof rCfg.onDelta === "function") rCfg.onDelta(delta, full);
      },
      onDone: (finalData, full) => {
        if (activeRef.current === call) activeRef.current = null;
        if (mountedRef.current) {
          if (!full && typeof finalData === "string") setText(finalData);
          setStreaming(false);
        }
        if (typeof rCfg.onDone === "function") rCfg.onDone(finalData, full);
      },
      onError: (err) => {
        if (activeRef.current === call) activeRef.current = null;
        if (mountedRef.current) {
          if (!err || !err.aborted) setError(err instanceof Error ? err : new Error(String(err)));
          setStreaming(false);
        }
        if (typeof rCfg.onError === "function") rCfg.onError(err);
      },
    });
    activeRef.current = call;
    return call;
  }, [method, timeoutMs, abort]);

  return useMemo(() => ({ text, streaming, error, run, abort, reset }), [text, streaming, error, run, abort, reset]);
}

/**
 * Live Personal App metadata from window.__APP_META__ and host updates.
 */
export function useAppMeta() {
  const [meta, setMeta] = useState(() => __getMeta());
  useEffect(() => {
    __ensureBridge();
    setMeta(__getMeta());
    const onUpdate = (next) => setMeta(next);
    __metaListeners.add(onUpdate);
    return () => { __metaListeners.delete(onUpdate); };
  }, []);
  return meta;
}

/* ---- Toast Store ---- */
let __toastSeq = 0;
let __toasts = [];
const __toastListeners = new Set();
const __toastTimers = new Map();

function __emitToasts() {
  const snap = __toasts.slice();
  for (const fn of Array.from(__toastListeners)) {
    try { fn(snap); } catch {}
  }
}

function __dismissToast(id) {
  const t = __toastTimers.get(id);
  if (t) {
    clearTimeout(t);
    __toastTimers.delete(id);
  }
  const next = __toasts.filter((item) => item.id !== id);
  if (next.length !== __toasts.length) {
    __toasts = next;
    __emitToasts();
  }
}

function __clearToasts() {
  for (const t of __toastTimers.values()) clearTimeout(t);
  __toastTimers.clear();
  if (__toasts.length > 0) {
    __toasts = [];
    __emitToasts();
  }
}

function __pushToast(message, opts) {
  const cfg = typeof opts === "string" ? { tone: opts } : (__isObj(opts) ? opts : {});
  const id = "toast_" + (++__toastSeq);
  const tone = cfg.tone === "ok" || cfg.tone === "warn" || cfg.tone === "danger" ? cfg.tone : "info";
  const durationMs = typeof cfg.durationMs === "number" && Number.isFinite(cfg.durationMs) ? cfg.durationMs : 4200;
  const entry = {
    id,
    title: typeof cfg.title === "string" ? cfg.title : "",
    message: String(message || ""),
    tone,
  };
  __toasts = [...__toasts.slice(-4), entry];
  __emitToasts();
  if (durationMs > 0) {
    const timer = setTimeout(() => __dismissToast(id), durationMs);
    __toastTimers.set(id, timer);
  }
  return id;
}

export function useAppToast() {
  return useMemo(() => ({
    toast: (msg, opts) => __pushToast(msg, opts),
    success: (msg, opts) => __pushToast(msg, { ...(__isObj(opts) ? opts : {}), tone: "ok" }),
    error: (msg, opts) => __pushToast(msg, { ...(__isObj(opts) ? opts : {}), tone: "danger" }),
    warn: (msg, opts) => __pushToast(msg, { ...(__isObj(opts) ? opts : {}), tone: "warn" }),
    info: (msg, opts) => __pushToast(msg, { ...(__isObj(opts) ? opts : {}), tone: "info" }),
    dismiss: __dismissToast,
    clear: __clearToasts,
  }), []);
}

export function AppToaster(props) {
  const cfg = props || {};
  const pos = cfg.position || "bottom-right";
  const [items, setItems] = useState(() => __toasts.slice());

  useEffect(() => {
    setItems(__toasts.slice());
    __toastListeners.add(setItems);
    return () => { __toastListeners.delete(setItems); };
  }, []);

  if (items.length === 0) return null;

  return h(
    "div",
    { className: "app-toaster", "data-pos": pos, role: "status", "aria-live": "polite" },
    items.map((t) =>
      h(
        "div",
        { key: t.id, className: "app-toast", "data-tone": t.tone },
        h(
          "div",
          { style: { flex: "1 1 auto" } },
          t.title ? h("div", { style: { fontWeight: 500, marginBottom: 2 } }, t.title) : null,
          h("div", { style: { color: t.title ? "var(--gu-text-dim)" : "var(--gu-text)" } }, t.message),
        ),
        h(
          "button",
          {
            type: "button",
            className: "gu-btn-ghost gu-btn-sm",
            style: { minHeight: 24, padding: "0 6px" },
            "aria-label": "Dismiss notification",
            onClick: () => __dismissToast(t.id),
          },
          "×",
        ),
      ),
    ),
  );
}

/* ---- High-Level UI Primitives ---- */

function __renderIcon(icon, fallbackText) {
  if (icon !== undefined && icon !== null && icon !== false) return icon;
  return fallbackText || null;
}

export function AppShell(props) {
  const cfg = props || {};
  const nav = Array.isArray(cfg.nav) ? cfg.nav : [];
  const activeNav = cfg.activeNav;
  const onNavChange = typeof cfg.onNavChange === "function" ? cfg.onNavChange : () => {};
  const activeItem = nav.find((item) => item && item.id === activeNav) || nav[0] || null;
  const title = cfg.title || "App";
  const initials = String(title).trim().slice(0, 1).toUpperCase() || "A";

  const renderNavBtn = (item) => {
    if (!item) return null;
    const active = item.id === activeNav;
    return h(
      "button",
      {
        key: item.id,
        type: "button",
        className: "app-nav-item" + (active ? " is-active" : ""),
        "aria-current": active ? "page" : undefined,
        onClick: () => onNavChange(item.id),
      },
      item.icon ? h("span", { className: "app-nav-icon", "aria-hidden": "true" }, item.icon) : null,
      h("span", { className: "app-nav-label" }, item.label || item.id),
      item.badge !== undefined && item.badge !== null && item.badge !== ""
        ? h("span", { className: "app-nav-badge" }, String(item.badge))
        : null,
    );
  };

  return h(
    "div",
    { className: "app-shell gu-app-shell" },
    nav.length > 0
      ? h(
          "aside",
          { className: "app-sidebar" },
          h(
            "div",
            { className: "app-brand" },
            h("div", { className: "app-brand-icon", "aria-hidden": "true" }, __renderIcon(cfg.icon, initials)),
            h(
              "div",
              { className: "app-brand-text" },
              h("div", { className: "app-brand-title" }, title),
              cfg.subtitle ? h("div", { className: "app-brand-subtitle" }, cfg.subtitle) : null,
            ),
          ),
          h("nav", { className: "app-nav", "aria-label": title + " navigation" }, nav.map(renderNavBtn)),
          cfg.sidebarFooter ? h("div", { className: "app-sidebar-footer" }, cfg.sidebarFooter) : null,
        )
      : null,
    h(
      "div",
      { className: "app-main" },
      h(
        "header",
        { className: "app-topbar" },
        h(
          "div",
          { className: "app-topbar-heading" },
          h("h1", { className: "app-topbar-title" }, activeItem ? activeItem.label : title),
          nav.length === 0 && cfg.subtitle ? h("span", { className: "gu-caption", style: { margin: 0 } }, cfg.subtitle) : null,
        ),
        cfg.actions ? h("div", { className: "app-topbar-actions" }, cfg.actions) : null,
      ),
      nav.length > 0
        ? h("nav", { className: "app-mobile-nav", "aria-label": title + " sections" }, nav.map(renderNavBtn))
        : null,
      h("main", { className: "app-main-body" }, cfg.children),
    ),
  );
}

export function SearchBar(props) {
  const cfg = props || {};
  const value = typeof cfg.value === "string" ? cfg.value : "";
  const onChange = typeof cfg.onChange === "function" ? cfg.onChange : () => {};
  const placeholder = cfg.placeholder || "Search...";

  return h(
    "div",
    { className: "app-search-row" },
    h(
      "div",
      { className: "app-search-wrap" },
      h(
        "span",
        { className: "app-search-icon", "aria-hidden": "true" },
        h(
          "svg",
          { width: 14, height: 14, viewBox: "0 0 24 24", fill: "none", stroke: "currentColor", strokeWidth: 2 },
          h("circle", { cx: 11, cy: 11, r: 7 }),
          h("path", { d: "M20 20l-3.5-3.5" }),
        ),
      ),
      h("input", {
        type: "search",
        className: "gu-input app-search-input",
        value,
        placeholder,
        "aria-label": placeholder,
        onInput: (e) => onChange(e.target ? e.target.value : ""),
        onChange: (e) => onChange(e.target ? e.target.value : ""),
      }),
      value
        ? h(
            "button",
            {
              type: "button",
              className: "app-search-clear",
              "aria-label": "Clear search",
              onClick: () => {
                onChange("");
                if (typeof cfg.onClear === "function") cfg.onClear();
              },
            },
            "×",
          )
        : null,
    ),
    cfg.actions ? h("div", { className: "gu-row" }, cfg.actions) : null,
  );
}

export function FilterPills(props) {
  const cfg = props || {};
  const options = Array.isArray(cfg.options) ? cfg.options : [];
  const multiple = !!cfg.multiple;
  const value = cfg.value;
  const onChange = typeof cfg.onChange === "function" ? cfg.onChange : () => {};

  const isSelected = (optVal) => {
    if (multiple && Array.isArray(value)) return value.includes(optVal);
    return value === optVal;
  };

  const toggle = (optVal) => {
    if (multiple) {
      const cur = Array.isArray(value) ? value : [];
      const next = cur.includes(optVal) ? cur.filter((v) => v !== optVal) : [...cur, optVal];
      onChange(next);
    } else {
      onChange(optVal);
    }
  };

  return h(
    "div",
    { className: "gu-chips", role: "group" },
    options.map((raw, idx) => {
      const opt = __isObj(raw) ? raw : { value: raw, label: String(raw) };
      const selected = isSelected(opt.value);
      return h(
        "button",
        {
          key: String(opt.value ?? idx),
          type: "button",
          className: "gu-chip" + (selected ? " is-active" : ""),
          "aria-pressed": selected ? "true" : "false",
          onClick: () => toggle(opt.value),
        },
        h("span", null, opt.label ?? String(opt.value)),
        opt.count !== undefined && opt.count !== null
          ? h("span", { style: { opacity: 0.72, fontVariantNumeric: "tabular-nums" } }, String(opt.count))
          : null,
      );
    }),
  );
}

export function EmptyState(props) {
  const cfg = props || {};
  return h(
    "div",
    { className: "app-empty" },
    cfg.icon ? h("div", { style: { fontSize: 22, color: "var(--gu-text-faint)" } }, cfg.icon) : null,
    h("div", { className: "gu-subtitle", style: { margin: 0 } }, cfg.title || "Nothing here yet"),
    cfg.description ? h("div", { className: "gu-caption", style: { margin: 0, maxWidth: 380 } }, cfg.description) : null,
    cfg.action ? h("div", { style: { marginTop: 6 } }, cfg.action) : null,
  );
}

export function ConfirmButton(props) {
  const cfg = props || {};
  const [armed, setArmed] = useState(false);
  const timerRef = useRef(0);

  useEffect(() => {
    return () => {
      if (timerRef.current) clearTimeout(timerRef.current);
    };
  }, []);

  const arm = () => {
    if (cfg.disabled) return;
    setArmed(true);
    if (timerRef.current) clearTimeout(timerRef.current);
    timerRef.current = setTimeout(() => {
      timerRef.current = 0;
      setArmed(false);
    }, 4000);
  };

  const cancel = () => {
    if (timerRef.current) {
      clearTimeout(timerRef.current);
      timerRef.current = 0;
    }
    setArmed(false);
  };

  const confirm = () => {
    cancel();
    if (typeof cfg.onConfirm === "function") cfg.onConfirm();
  };

  const sizeCls = cfg.size === "sm" ? " gu-btn-sm" : "";
  const toneCls = cfg.tone === "danger" ? " app-btn-danger" : (cfg.tone === "primary" ? " gu-btn-primary" : "");

  if (!armed) {
    return h(
      "button",
      {
        type: "button",
        className: "gu-btn" + sizeCls + toneCls,
        disabled: !!cfg.disabled,
        onClick: arm,
      },
      cfg.label || cfg.children || "Confirm",
    );
  }

  return h(
    "span",
    { style: { display: "inline-flex", alignItems: "center", gap: 6, flexWrap: "nowrap", whiteSpace: "nowrap" } },
    h(
      "button",
      {
        type: "button",
        className: "gu-btn" + sizeCls + (cfg.tone === "danger" ? " app-btn-danger" : " gu-btn-primary"),
        onClick: confirm,
      },
      cfg.confirmLabel || "Click to confirm",
    ),
    h(
      "button",
      {
        type: "button",
        className: "gu-btn-ghost" + sizeCls,
        onClick: cancel,
      },
      "Cancel",
    ),
  );
}

export function KeyValueList(props) {
  const cfg = props || {};
  const items = Array.isArray(cfg.items) ? cfg.items : [];
  if (items.length === 0) return h(EmptyState, { title: "No details" });

  return h(
    "div",
    { className: "app-kv-list" },
    items.map((item, idx) =>
      h(
        "div",
        { key: String(item.label ?? idx), className: "app-kv-row" },
        h("span", { className: "app-kv-label" }, item.label),
        h("span", { className: "app-kv-value" + (item.mono ? " gu-mono" : "") }, item.value ?? "—"),
      ),
    ),
  );
}

export function KanbanBoard(props) {
  const cfg = props || {};
  const columns = Array.isArray(cfg.columns) ? cfg.columns : [];
  const items = Array.isArray(cfg.items) ? cfg.items : [];
  const getColumn = typeof cfg.getColumn === "function" ? cfg.getColumn : (it) => (it && it.status);
  const getItemId = typeof cfg.getItemId === "function" ? cfg.getItemId : (it, idx) => (it && it.id != null ? String(it.id) : String(idx));
  const renderCard = typeof cfg.renderCard === "function" ? cfg.renderCard : (it) => h("div", null, String((it && (it.title || it.name)) || ""));
  const onMove = typeof cfg.onMove === "function" ? cfg.onMove : null;
  const onAdd = typeof cfg.onAdd === "function" ? cfg.onAdd : null;
  const emptyText = cfg.emptyText || "No items";

  const [dragItemId, setDragItemId] = useState(null);
  const [dragOverCol, setDragOverCol] = useState(null);
  const [drafts, setDrafts] = useState({});

  const itemById = useMemo(() => {
    const map = new Map();
    items.forEach((it, idx) => map.set(getItemId(it, idx), it));
    return map;
  }, [items, getItemId]);

  const submitAdd = (colId, e) => {
    if (e && typeof e.preventDefault === "function") e.preventDefault();
    const text = String(drafts[colId] || "").trim();
    if (!text || !onAdd) return;
    onAdd(colId, text);
    setDrafts((prev) => ({ ...prev, [colId]: "" }));
  };

  return h(
    "div",
    { className: "app-kanban" },
    columns.map((col, colIdx) => {
      const colItems = items.filter((it) => getColumn(it) === col.id);
      const isOver = dragOverCol === col.id;
      const prevCol = colIdx > 0 ? columns[colIdx - 1] : null;
      const nextCol = colIdx < columns.length - 1 ? columns[colIdx + 1] : null;

      return h(
        "section",
        {
          key: col.id,
          className: "app-kanban-col" + (isOver ? " is-drag-over" : ""),
          onDragOver: onMove
            ? (e) => {
                if (e && typeof e.preventDefault === "function") e.preventDefault();
                if (dragOverCol !== col.id) setDragOverCol(col.id);
              }
            : undefined,
          onDragLeave: onMove
            ? () => {
                if (dragOverCol === col.id) setDragOverCol(null);
              }
            : undefined,
          onDrop: onMove
            ? (e) => {
                if (e && typeof e.preventDefault === "function") e.preventDefault();
                const droppedId = dragItemId || (e.dataTransfer ? e.dataTransfer.getData("text/plain") : "");
                setDragOverCol(null);
                setDragItemId(null);
                const item = droppedId ? itemById.get(droppedId) : null;
                if (item && getColumn(item) !== col.id) onMove(item, col.id);
              }
            : undefined,
        },
        h(
          "div",
          { className: "app-kanban-head" },
          h(
            "div",
            { className: "app-kanban-title-group" },
            h("span", { className: "app-tone-dot", "data-tone": col.tone || "muted", "aria-hidden": "true" }),
            h("span", { className: "app-kanban-title" }, col.title || col.id),
          ),
          h("span", { className: "gu-badge" }, String(colItems.length)),
        ),
        h(
          "div",
          { className: "app-kanban-cards" },
          colItems.length === 0
            ? h("div", { className: "app-kanban-empty" }, emptyText)
            : colItems.map((it, idx) => {
                const id = getItemId(it, idx);
                return h(
                  "div",
                  {
                    key: id,
                    className: "app-kanban-card",
                    draggable: !!onMove,
                    onDragStart: onMove
                      ? (e) => {
                          setDragItemId(id);
                          try { e.dataTransfer && e.dataTransfer.setData("text/plain", id); } catch {}
                        }
                      : undefined,
                    onDragEnd: onMove
                      ? () => {
                          setDragItemId(null);
                          setDragOverCol(null);
                        }
                      : undefined,
                  },
                  renderCard(it, col),
                  onMove && (prevCol || nextCol)
                    ? h(
                        "div",
                        { className: "app-kanban-card-actions" },
                        prevCol
                          ? h(
                              "button",
                              {
                                type: "button",
                                className: "gu-btn-ghost gu-btn-sm",
                                "aria-label": "Move to " + prevCol.title,
                                onClick: () => onMove(it, prevCol.id),
                              },
                              "← " + prevCol.title,
                            )
                          : null,
                        nextCol
                          ? h(
                              "button",
                              {
                                type: "button",
                                className: "gu-btn-ghost gu-btn-sm",
                                "aria-label": "Move to " + nextCol.title,
                                onClick: () => onMove(it, nextCol.id),
                              },
                              nextCol.title + " →",
                            )
                          : null,
                      )
                    : null,
                );
              }),
        ),
        onAdd
          ? h(
              "form",
              { className: "app-kanban-add", onSubmit: (e) => submitAdd(col.id, e) },
              h("input", {
                type: "text",
                className: "gu-input",
                placeholder: "Add item...",
                value: drafts[col.id] || "",
                onInput: (e) => {
                  const val = e.target ? e.target.value : "";
                  setDrafts((prev) => ({ ...prev, [col.id]: val }));
                },
                onChange: (e) => {
                  const val = e.target ? e.target.value : "";
                  setDrafts((prev) => ({ ...prev, [col.id]: val }));
                },
              }),
              h("button", { type: "submit", className: "gu-btn gu-btn-sm" }, "Add"),
            )
          : null,
      );
    }),
  );
}

export function DataTable(props) {
  const cfg = props || {};
  const columns = Array.isArray(cfg.columns) ? cfg.columns : [];
  const rows = Array.isArray(cfg.rows) ? cfg.rows : [];
  const searchable = !!cfg.searchable;
  const pageSize = typeof cfg.pageSize === "number" && cfg.pageSize > 0 ? Math.floor(cfg.pageSize) : 25;
  const onRowClick = typeof cfg.onRowClick === "function" ? cfg.onRowClick : null;
  const rowKey = typeof cfg.rowKey === "function"
    ? cfg.rowKey
    : (typeof cfg.rowKey === "string"
        ? (r, i) => String(r && r[cfg.rowKey] != null ? r[cfg.rowKey] : i)
        : (r, i) => String(r && r.id != null ? r.id : i));

  const [query, setQuery] = useState("");
  const [sortKey, setSortKey] = useState(null);
  const [sortDir, setSortDir] = useState("asc");
  const [page, setPage] = useState(0);

  const filtered = useMemo(() => {
    const q = query.trim().toLowerCase();
    if (!q) return rows;
    return rows.filter((row) => {
      if (!row || typeof row !== "object") return String(row ?? "").toLowerCase().includes(q);
      for (const col of columns) {
        const val = row[col.key];
        if (val != null && String(val).toLowerCase().includes(q)) return true;
      }
      return false;
    });
  }, [rows, columns, query]);

  const sorted = useMemo(() => {
    if (!sortKey) return filtered;
    const copy = filtered.slice();
    copy.sort((a, b) => {
      const av = a && a[sortKey];
      const bv = b && b[sortKey];
      if (av == null && bv == null) return 0;
      if (av == null) return 1;
      if (bv == null) return -1;
      const an = typeof av === "number" ? av : Number(av);
      const bn = typeof bv === "number" ? bv : Number(bv);
      let cmp = 0;
      if (typeof av === "number" && typeof bv === "number" && Number.isFinite(an) && Number.isFinite(bn)) {
        cmp = an - bn;
      } else {
        cmp = String(av).localeCompare(String(bv), undefined, { numeric: true, sensitivity: "base" });
      }
      return sortDir === "asc" ? cmp : -cmp;
    });
    return copy;
  }, [filtered, sortKey, sortDir]);

  const totalPages = Math.max(1, Math.ceil(sorted.length / pageSize));
  const safePage = Math.min(page, totalPages - 1);
  const pageRows = sorted.slice(safePage * pageSize, (safePage + 1) * pageSize);

  const toggleSort = (key) => {
    if (sortKey === key) {
      setSortDir((d) => (d === "asc" ? "desc" : "asc"));
    } else {
      setSortKey(key);
      setSortDir("asc");
    }
    setPage(0);
  };

  return h(
    "div",
    { className: "app-table-card" },
    searchable || cfg.toolbarActions
      ? h(
          "div",
          { className: "app-table-toolbar" },
          searchable
            ? h(SearchBar, {
                value: query,
                onChange: (v) => { setQuery(v); setPage(0); },
                placeholder: cfg.searchPlaceholder || "Filter rows...",
                actions: cfg.toolbarActions,
              })
            : cfg.toolbarActions,
        )
      : null,
    pageRows.length === 0
      ? (cfg.empty || h(EmptyState, { title: query ? "No matching rows" : "No data" }))
      : h(
          "div",
          { className: "app-table-shell" },
          h(
            "div",
            { className: "gu-table-wrap" },
            h(
              "table",
              { className: "gu-table" },
              h(
                "thead",
                null,
                h(
                  "tr",
                  null,
                  columns.map((col) => {
                    const numCls = col.align === "right" ? "num" : undefined;
                    const arrow = sortKey === col.key ? (sortDir === "asc" ? " ↑" : " ↓") : "";
                    return h(
                      "th",
                      { key: col.key, className: numCls },
                      col.sortable
                        ? h(
                            "button",
                            {
                              type: "button",
                              className: "app-table-sort-btn",
                              onClick: () => toggleSort(col.key),
                            },
                            col.label + arrow,
                          )
                        : col.label,
                    );
                  }),
                ),
              ),
              h(
                "tbody",
                null,
                pageRows.map((row, idx) =>
                  h(
                    "tr",
                    {
                      key: rowKey(row, safePage * pageSize + idx),
                      className: onRowClick ? "app-table-row-clickable" : undefined,
                      onClick: onRowClick ? () => onRowClick(row) : undefined,
                    },
                    columns.map((col) => {
                      const val = row ? row[col.key] : undefined;
                      const content = typeof col.render === "function" ? col.render(val, row) : (val ?? "—");
                      return h(
                        "td",
                        { key: col.key, className: col.align === "right" ? "num" : undefined },
                        content,
                      );
                    }),
                  ),
                ),
              ),
            ),
          ),
          totalPages > 1
            ? h(
                "div",
                { className: "app-table-pager" },
                h(
                  "span",
                  null,
                  "Showing " + (safePage * pageSize + 1) + "–" + Math.min(sorted.length, (safePage + 1) * pageSize) + " of " + sorted.length,
                ),
                h(
                  "div",
                  { className: "gu-row" },
                  h(
                    "button",
                    {
                      type: "button",
                      className: "gu-btn gu-btn-sm",
                      disabled: safePage <= 0,
                      onClick: () => setPage((p) => Math.max(0, p - 1)),
                    },
                    "Previous",
                  ),
                  h(
                    "button",
                    {
                      type: "button",
                      className: "gu-btn gu-btn-sm",
                      disabled: safePage >= totalPages - 1,
                      onClick: () => setPage((p) => Math.min(totalPages - 1, p + 1)),
                    },
                    "Next",
                  ),
                ),
              )
            : null,
        ),
  );
}

function __formatBytes(n) {
  if (typeof n !== "number" || !Number.isFinite(n) || n < 0) return "";
  if (n < 1024) return n + " B";
  if (n < 1024 * 1024) return (n / 1024).toFixed(1) + " KB";
  if (n < 1024 * 1024 * 1024) return (n / (1024 * 1024)).toFixed(1) + " MB";
  return (n / (1024 * 1024 * 1024)).toFixed(2) + " GB";
}

export function FileBrowser(props) {
  const cfg = props || {};
  const curPath = typeof cfg.path === "string" ? cfg.path : "/";
  const entries = Array.isArray(cfg.entries) ? cfg.entries : [];
  const roots = Array.isArray(cfg.roots) ? cfg.roots : [];
  const onNavigate = typeof cfg.onNavigate === "function" ? cfg.onNavigate : () => {};
  const onSelect = typeof cfg.onSelect === "function" ? cfg.onSelect : () => {};
  const selectedPath = cfg.selectedPath;
  const renderPreview = typeof cfg.renderPreview === "function" ? cfg.renderPreview : null;

  const [filter, setFilter] = useState("");

  const crumbs = useMemo(() => {
    const clean = curPath.replace(/\\/g, "/");
    const parts = clean.split("/").filter(Boolean);
    const out = [{ label: "/", path: "/" }];
    let acc = "";
    for (const part of parts) {
      acc += "/" + part;
      out.push({ label: part, path: acc });
    }
    return out;
  }, [curPath]);

  const sortedEntries = useMemo(() => {
    const q = filter.trim().toLowerCase();
    return entries
      .filter((e) => e && (!q || String(e.name || "").toLowerCase().includes(q)))
      .slice()
      .sort((a, b) => {
        if (!!a.isDir !== !!b.isDir) return a.isDir ? -1 : 1;
        return String(a.name || "").localeCompare(String(b.name || ""), undefined, { sensitivity: "base" });
      });
  }, [entries, filter]);

  const selectedEntry = useMemo(
    () => entries.find((e) => e && e.path === selectedPath) || null,
    [entries, selectedPath],
  );

  return h(
    "div",
    { className: "app-file-browser" },
    roots.length > 0
      ? h(
          "div",
          { className: "gu-chips" },
          roots.map((r) => {
            const active = curPath === r.path || curPath.startsWith(r.path + "/");
            return h(
              "button",
              {
                key: r.path,
                type: "button",
                className: "gu-chip" + (active ? " is-active" : ""),
                "aria-pressed": active ? "true" : "false",
                onClick: () => onNavigate(r.path),
              },
              r.label || r.path,
            );
          }),
        )
      : null,
    h(
      "div",
      { className: "app-file-bar" },
      h(
        "nav",
        { className: "app-breadcrumbs", "aria-label": "Path breadcrumbs" },
        crumbs.map((c, idx) =>
          h(
            React.Fragment,
            { key: c.path },
            idx > 0 ? h("span", { "aria-hidden": "true", style: { opacity: 0.5 } }, "/") : null,
            h(
              "button",
              {
                type: "button",
                className: "app-crumb" + (idx === crumbs.length - 1 ? " is-current" : ""),
                onClick: () => onNavigate(c.path),
              },
              c.label,
            ),
          ),
        ),
      ),
      cfg.actions ? h("div", { className: "gu-row" }, cfg.actions) : null,
    ),
    h(SearchBar, { value: filter, onChange: setFilter, placeholder: "Filter files..." }),
    h(
      "div",
      { className: "app-file-grid" + (renderPreview ? " has-preview" : "") },
      sortedEntries.length === 0
        ? h(EmptyState, { title: cfg.emptyText || "Empty folder" })
        : h(
            "div",
            { className: "app-file-list" },
            sortedEntries.map((entry) => {
              const selected = entry.path === selectedPath;
              return h(
                "button",
                {
                  key: entry.path || entry.name,
                  type: "button",
                  className: "app-file-row" + (selected ? " is-selected" : ""),
                  onClick: () => {
                    if (entry.isDir) onNavigate(entry.path);
                    else onSelect(entry);
                  },
                },
                h(
                  "span",
                  { style: { color: entry.isDir ? "var(--gu-brand)" : "var(--gu-text-faint)", display: "inline-flex" }, "aria-hidden": "true" },
                  entry.isDir
                    ? h("svg", { width: 15, height: 15, viewBox: "0 0 24 24", fill: "none", stroke: "currentColor", strokeWidth: 2 }, h("path", { d: "M3 7a2 2 0 0 1 2-2h5l2 2h7a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V7z" }))
                    : h("svg", { width: 15, height: 15, viewBox: "0 0 24 24", fill: "none", stroke: "currentColor", strokeWidth: 2 }, h("path", { d: "M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z" }), h("path", { d: "M14 2v6h6" })),
                ),
                h("span", { className: "app-file-name" }, entry.name),
                !entry.isDir && entry.size != null
                  ? h("span", { className: "app-file-meta" }, __formatBytes(entry.size))
                  : null,
              );
            }),
          ),
      renderPreview
        ? h(
            "div",
            { className: "app-file-preview" },
            selectedEntry ? renderPreview(selectedEntry) : h(EmptyState, { title: "Select a file to preview" }),
          )
        : null,
    ),
  );
}

export function AiChatPanel(props) {
  const cfg = props || {};
  const title = cfg.title || "AI Assistant";
  const placeholder = cfg.placeholder || "Ask anything...";
  const rpcMethod = typeof cfg.rpcMethod === "string" && cfg.rpcMethod.trim() ? cfg.rpcMethod.trim() : "";
  const quickPrompts = Array.isArray(cfg.quickPrompts) ? cfg.quickPrompts : [];
  const height = cfg.height || 420;

  const [messages, setMessages] = useState([]);
  const [input, setInput] = useState("");
  const [streaming, setStreaming] = useState(false);
  const [error, setError] = useState(null);
  const activeRef = useRef(null);
  const listRef = useRef(null);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      if (activeRef.current && typeof activeRef.current.abort === "function") {
        try { activeRef.current.abort(); } catch {}
      }
    };
  }, []);

  useEffect(() => {
    const el = listRef.current;
    if (el) el.scrollTop = el.scrollHeight;
  }, [messages, streaming]);

  const stop = useCallback(() => {
    if (activeRef.current && typeof activeRef.current.abort === "function") {
      try { activeRef.current.abort(); } catch {}
      activeRef.current = null;
    }
    if (mountedRef.current) setStreaming(false);
  }, []);

  const send = useCallback((rawText) => {
    const text = String(rawText !== undefined ? rawText : input).trim();
    if (!text || streaming) return;
    setInput("");
    setError(null);
    const userMsg = { id: "u_" + Date.now(), role: "user", content: text };
    const assistantId = "a_" + (Date.now() + 1);
    const history = [...messages, userMsg];
    setMessages([...history, { id: assistantId, role: "assistant", content: "" }]);
    setStreaming(true);

    const updateAssistant = (nextContent) => {
      if (!mountedRef.current) return;
      setMessages((prev) => prev.map((m) => (m.id === assistantId ? { ...m, content: nextContent } : m)));
    };

    if (rpcMethod) {
      const req = rpcStream(
        rpcMethod,
        {
          prompt: text,
          message: text,
          messages: history.map((m) => ({ role: m.role, content: m.content })),
          system: cfg.system,
          context: cfg.context,
        },
        {
          onDelta: (_delta, full) => updateAssistant(full),
          onDone: (finalData, full) => {
            if (activeRef.current === req) activeRef.current = null;
            if (!full && typeof finalData === "string") updateAssistant(finalData);
            else if (!full && __isObj(finalData) && typeof finalData.text === "string") updateAssistant(finalData.text);
            if (mountedRef.current) setStreaming(false);
          },
          onError: (err) => {
            if (activeRef.current === req) activeRef.current = null;
            if (mountedRef.current) {
              if (!err || !err.aborted) setError(err ? err.message : "AI stream failed");
              setStreaming(false);
            }
          },
        },
      );
      activeRef.current = req;
      return;
    }

    const guAi = typeof window !== "undefined" && window.__gu && window.__gu.ai;
    if (!guAi || typeof guAi.stream !== "function") {
      setError("AI bridge is unavailable in this context");
      setStreaming(false);
      return;
    }
    const req = guAi.stream({
      system: cfg.system,
      messages: history.map((m) => ({ role: m.role, content: m.content })),
      onToken: (_delta, full) => updateAssistant(full),
    });
    activeRef.current = req;
    req.then(
      (res) => {
        if (activeRef.current === req) activeRef.current = null;
        if (res && typeof res.text === "string") updateAssistant(res.text);
        if (mountedRef.current) setStreaming(false);
      },
      (err) => {
        if (activeRef.current === req) activeRef.current = null;
        if (mountedRef.current) {
          if (!err || !err.aborted) setError(err ? err.message : "AI request failed");
          setStreaming(false);
        }
      },
    );
  }, [input, streaming, messages, rpcMethod, cfg.system, cfg.context]);

  return h(
    "div",
    { className: "app-chat", style: { height } },
    h(
      "div",
      { className: "app-chat-head" },
      h("span", { className: "gu-subtitle", style: { margin: 0 } }, title),
      messages.length > 0
        ? h(
            "button",
            {
              type: "button",
              className: "gu-btn-ghost gu-btn-sm",
              onClick: () => { stop(); setMessages([]); setError(null); },
            },
            "Clear",
          )
        : null,
    ),
    h(
      "div",
      { className: "app-chat-messages", ref: listRef },
      messages.length === 0
        ? h(
            "div",
            { className: "gu-stack-sm", style: { margin: "auto 0", alignItems: "center", textAlign: "center" } },
            h("div", { className: "gu-caption", style: { margin: 0 } }, cfg.emptyText || "Start a conversation"),
            quickPrompts.length > 0
              ? h(
                  "div",
                  { className: "gu-chips", style: { justifyContent: "center" } },
                  quickPrompts.map((qp, idx) =>
                    h(
                      "button",
                      {
                        key: String(idx),
                        type: "button",
                        className: "gu-chip",
                        onClick: () => send(qp),
                      },
                      qp,
                    ),
                  ),
                )
              : null,
          )
        : messages.map((m) =>
            h(
              "div",
              { key: m.id, className: "app-chat-msg " + (m.role === "user" ? "is-user" : "is-assistant") },
              m.content || (streaming && m.role === "assistant" ? "Thinking..." : ""),
            ),
          ),
      error ? h("div", { className: "gu-callout", style: { borderLeftColor: "var(--gu-danger)", color: "var(--gu-danger)" } }, error) : null,
    ),
    h(
      "form",
      {
        className: "app-chat-composer",
        onSubmit: (e) => {
          if (e && typeof e.preventDefault === "function") e.preventDefault();
          send();
        },
      },
      h("textarea", {
        className: "gu-textarea",
        rows: 1,
        style: { minHeight: 36, maxHeight: 120, flex: "1 1 auto" },
        placeholder,
        value: input,
        onInput: (e) => setInput(e.target ? e.target.value : ""),
        onChange: (e) => setInput(e.target ? e.target.value : ""),
        onKeyDown: (e) => {
          if (e && e.key === "Enter" && !e.shiftKey) {
            if (typeof e.preventDefault === "function") e.preventDefault();
            send();
          }
        },
      }),
      streaming
        ? h("button", { type: "button", className: "gu-btn", onClick: stop }, "Stop")
        : h("button", { type: "submit", className: "gu-btn-primary", disabled: !input.trim() }, "Send"),
    ),
  );
}

function __useEscapeClose(open, onClose) {
  const cbRef = useRef(onClose);
  cbRef.current = onClose;
  useEffect(() => {
    if (!open || typeof window === "undefined") return;
    const onKey = (e) => {
      if (e && e.key === "Escape" && typeof cbRef.current === "function") {
        if (typeof e.preventDefault === "function") e.preventDefault();
        cbRef.current();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [open]);
}

export function Modal(props) {
  const cfg = props || {};
  const open = !!cfg.open;
  const onClose = typeof cfg.onClose === "function" ? cfg.onClose : () => {};
  __useEscapeClose(open, onClose);
  if (!open) return null;

  return h(
    "div",
    {
      className: "app-overlay",
      role: "dialog",
      "aria-modal": "true",
      "aria-label": cfg.title || "Dialog",
      onClick: (e) => {
        if (e && e.target === e.currentTarget) onClose();
      },
    },
    h(
      "div",
      { className: "app-dialog", style: { maxWidth: cfg.width || 520 } },
      h(
        "div",
        { className: "app-dialog-head" },
        h(
          "div",
          null,
          cfg.title ? h("div", { className: "gu-subtitle", style: { margin: 0 } }, cfg.title) : null,
          cfg.subtitle ? h("div", { className: "gu-caption", style: { margin: "2px 0 0" } }, cfg.subtitle) : null,
        ),
        h(
          "button",
          { type: "button", className: "gu-btn-ghost gu-btn-sm", "aria-label": "Close dialog", onClick: onClose },
          "×",
        ),
      ),
      h("div", { className: "app-dialog-body" }, cfg.children),
      cfg.footer ? h("div", { className: "app-dialog-foot" }, cfg.footer) : null,
    ),
  );
}

export function SlideOver(props) {
  const cfg = props || {};
  const open = !!cfg.open;
  const onClose = typeof cfg.onClose === "function" ? cfg.onClose : () => {};
  __useEscapeClose(open, onClose);
  if (!open) return null;

  return h(
    "div",
    {
      className: "app-overlay is-sheet",
      role: "dialog",
      "aria-modal": "true",
      "aria-label": cfg.title || "Panel",
      onClick: (e) => {
        if (e && e.target === e.currentTarget) onClose();
      },
    },
    h(
      "div",
      { className: "app-sheet", style: { maxWidth: cfg.width || 440 } },
      h(
        "div",
        { className: "app-dialog-head" },
        h(
          "div",
          null,
          cfg.title ? h("div", { className: "gu-subtitle", style: { margin: 0 } }, cfg.title) : null,
          cfg.subtitle ? h("div", { className: "gu-caption", style: { margin: "2px 0 0" } }, cfg.subtitle) : null,
        ),
        h(
          "button",
          { type: "button", className: "gu-btn-ghost gu-btn-sm", "aria-label": "Close panel", onClick: onClose },
          "×",
        ),
      ),
      h("div", { className: "app-dialog-body" }, cfg.children),
      cfg.footer ? h("div", { className: "app-dialog-foot" }, cfg.footer) : null,
    ),
  );
}
`;

export function buildAppKitModule(): string {
  return APP_KIT_MODULE_SOURCE;
}

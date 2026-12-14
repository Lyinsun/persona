import { extIdOf } from "../extension-api";
import {
  actionBinding, isWebBundleEnabled, isWebBundleUseRejected, WEB_BUNDLE_GRANT_REVOKED,
  type ExtensionWebBundleClient, type WebBundlePageStatus, type WebBundlePayload,
} from "../extension-web-bundle";
import type { WebBundleValue } from "../extension-wire";
import { defaultManager, messageManager } from "../manager-choice";
import { onHubEvent } from "../store";
import { ACTION_BYTES_MOST, QUERY_REQUEST_BYTES_MOST } from "./limits";
import { FRAME_SANDBOX, frameNonce } from "./sanitize";
import { observePageThemeTokens, readPageThemeTokens, type ThemeSnapshot } from "./theme-tokens";
import { isVerifiedDesktopTier1 } from "./tier-router";
import { buildWebBundleDocument, WEB_BUNDLE_FRAME_NAME } from "./web-bundle-document";

export interface WebBundleFrameOptions {
  frame: HTMLIFrameElement;
  payload: WebBundlePayload;
  status: WebBundlePageStatus;
  manager?: string;
  client: ExtensionWebBundleClient;
  confirm(action: string, destructive: boolean, signal: AbortSignal): Promise<boolean>;
  onReady(): void;
  onStop(reason: "crash" | "revoked"): void;
  onError(): void;
  onUseRejected?: (grantId: string) => void;
}

async function copy(value: WebBundleValue | undefined) {
  if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error("Invalid copy");
  const { text, clearAfterSeconds } = value;
  if (typeof text !== "string" || !text || text.length > 4096 || (clearAfterSeconds !== undefined &&
      (typeof clearAfterSeconds !== "number" || !Number.isInteger(clearAfterSeconds) || clearAfterSeconds < 5 || clearAfterSeconds > 300))) {
    throw new Error("Invalid copy");
  }
  await navigator.clipboard.writeText(text);
  if (clearAfterSeconds) {
    setTimeout(() => {
      void navigator.clipboard.readText?.().then(current => {
        if (current === text) return navigator.clipboard.writeText("");
      }).catch(() => {});
    }, clearAfterSeconds * 1000);
  }
}

export function runWebBundle(options: WebBundleFrameOptions) {
  const { frame, status, payload, manager, client } = options;
  const { extension_id: extension, page_id: page } = status;
  const binding = actionBinding(status);
  const controller = new AbortController();
  const { signal } = controller;
  const nonce = frameNonce();
  const desktop = isVerifiedDesktopTier1();
  let port: MessagePort | undefined;
  let lastRequest = 0;
  let theme = readPageThemeTokens();
  const cleanups: (() => void)[] = [];

  function stop(reason?: "revoked" | "crash") {
    if (signal.aborted) return;
    controller.abort();
    for (const unsubscribe of cleanups) unsubscribe();
    port?.close();
    frame.srcdoc = "";
    if (reason) options.onStop(reason);
  }
  function updateTheme(next: ThemeSnapshot) {
    theme = next;
    frame.style.colorScheme = theme.dark ? "dark" : "light";
    port?.postMessage({ nonce, kind: "theme", dark: theme.dark, vars: theme.vars });
  }
  async function dispatch(message: Record<string, unknown>) {
    const { kind, name, input, gesture } = message;
    const limit = kind === "query" ? QUERY_REQUEST_BYTES_MOST : ACTION_BYTES_MOST;
    if (typeof name !== "string" || (input !== undefined && (typeof input !== "string" || input.length > limit ||
        new TextEncoder().encode(input).length > limit))) {
      throw new Error("Invalid request");
    }
    const params: WebBundleValue | undefined = input === undefined ? undefined : JSON.parse(input);
    if (kind === "query") {
      if (!binding || !status.allowed_queries?.includes(name)) throw new Error("Query denied");
      const result = await client.queryData(extension, page, name, { ...binding, params, signal, manager });
      return result.data;
    }
    if (gesture !== true || !navigator.userActivation?.isActive || document.activeElement !== frame) throw new Error("No gesture");
    if (kind === "copy") return copy(params);
    if (!binding || (kind !== "action" && kind !== "legacy") || !status.allowed_actions.includes(name)) throw new Error("Action denied");
    const destructive = status.destructive_actions?.includes(name) === true;
    const confirmed = destructive || status.confirm_actions?.includes(name) === true;
    if (confirmed && !await options.confirm(name, destructive, signal)) throw new Error("Cancelled");
    signal.throwIfAborted();
    const intent = { ...binding, confirmed, signal, manager };
    if (kind === "legacy") {
      if (!params || typeof params !== "object" || Array.isArray(params) || Object.values(params).some(value => typeof value !== "string")) {
        throw new Error("Invalid action values");
      }
      return client.invokeAction(extension, page, name, { ...intent, payload: params as Record<string, string> });
    }
    return client.invokeAction(extension, page, name, { ...intent, params });
  }
  async function receive({ data }: MessageEvent) {
    if (signal.aborted || data?.nonce !== nonce) return;
    if (data.kind === "ready") return options.onReady();
    if (data.kind === "error") return options.onError();
    if (data.kind === "closed") return stop("crash");
    const { id } = data;
    if (!Number.isSafeInteger(id) || id <= lastRequest) return;
    lastRequest = id;
    try {
      const value = await dispatch(data);
      if (!signal.aborted) port?.postMessage({ nonce, id, ok: true, value });
    } catch (error) {
      if (signal.aborted) return;
      if (binding && isWebBundleUseRejected(error)) {
        stop("revoked");
        options.onUseRejected?.(binding.grant_id);
      } else {
        port?.postMessage({ nonce, id, ok: false });
      }
    }
  }
  function connect(event: MessageEvent) {
    if (event.data?.type !== "persona.web-bundle" || event.data.nonce !== nonce || event.origin !== "null" || !event.ports[0]) return;
    const guest = desktop ? frame.contentWindow : frame.contentWindow?.[0];
    if (!guest || event.source !== guest) return;
    window.removeEventListener("message", connect);
    port = event.ports[0];
    port.onmessage = receive;
    updateTheme(theme);
  }
  try {
    if (frame.getAttribute("sandbox") !== FRAME_SANDBOX || !isWebBundleEnabled(status) ||
        payload.entry !== status.entry || payload.digest !== status.digest || payload.revision !== status.revision) {
      throw new Error("Invalid sandbox or grant");
    }
    const files = new Set(status.files.filter(file => file.diff !== "removed").map(file => file.path));
    if (!files.has(payload.entry)) throw new Error("Unlisted entry");
    for (const group of [payload.resources?.scripts, payload.resources?.styles, payload.assets]) {
      if (Object.keys(group ?? {}).some(path => !files.has(path))) throw new Error("Unlisted resource");
    }
    frame.name = WEB_BUNDLE_FRAME_NAME;
    frame.srcdoc = buildWebBundleDocument(payload, nonce, theme, desktop, frame.title);
    window.addEventListener("message", connect, { signal });
    cleanups.push(observePageThemeTokens(updateTheme));
    cleanups.push(onHubEvent("extension_ui", message => {
      if (message.invalidate === true && messageManager(message) === (manager ?? defaultManager()) &&
          extIdOf(message) === extension && (!message.id || message.id === page)) {
        port?.postMessage({ nonce, kind: "ui.invalidate" });
      }
    }));
    cleanups.push(onHubEvent(WEB_BUNDLE_GRANT_REVOKED, message => {
      if (messageManager(message) === (manager ?? defaultManager()) && message.grant_id === status.grant_id) stop("revoked");
    }));
  } catch {
    stop("crash");
  }
  return stop;
}

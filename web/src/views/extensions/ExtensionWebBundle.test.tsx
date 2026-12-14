// @vitest-environment jsdom
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { initI18n } from "../../i18n";
import {
  WEB_BUNDLE_GRANT_REVOKED,
  type ExtensionWebBundleClient,
  type WebBundlePageStatus,
  type WebBundlePayload,
} from "../../lib/extension-web-bundle";
import { FRAME_SANDBOX } from "../../lib/html-runtime/sanitize";
import { P_TOKEN_MAP, P_TOKEN_NAMES } from "../../lib/html-runtime/theme-tokens";
import { loadPages } from "../../lib/lazy-page";

vi.hoisted(() => {
  const g = globalThis as Record<string, unknown>;
  g.matchMedia = (q: string) => ({
    matches: q === "(any-pointer: fine)" || q === "(min-width: 768px)",
    media: q,
    addEventListener() {},
    removeEventListener() {},
  });
  Element.prototype.scrollIntoView ??= () => {};
});

const hubEvents = vi.hoisted(() => new Map<string, Set<(msg: Record<string, unknown>) => void>>());
vi.mock("../../lib/store", async (orig) => ({
  ...await orig<typeof import("../../lib/store")>(),
  onHubEvent(type: string, f: (msg: Record<string, unknown>) => void) {
    if (!hubEvents.has(type)) hubEvents.set(type, new Set());
    hubEvents.get(type)!.add(f);
    return () => hubEvents.get(type)?.delete(f);
  },
}));

import { ApiError } from "../../lib/api";
import * as tierRouter from "../../lib/html-runtime/tier-router";
import { ExtensionWebBundleHost, ExtensionWebBundleView } from "./ExtensionWebBundleHost";
import { ExtensionWebRiskCard } from "./ExtensionWebRiskCard";

const DIGEST_V1 = "sha256:1111222233334444555566667777888899990000aaaabbbbccccddddeeeeffff";
const DIGEST_V2 = "sha256:ffff222233334444555566667777888899990000aaaabbbbccccddddeeee1111";

function baseStatus(overrides: Partial<WebBundlePageStatus> = {}): WebBundlePageStatus {
  return {
    extension_id: "steam",
    extension_name: "Steam",
    page_id: "mahjong-table",
    page_title: "Mahjong Soul Table",
    publisher: { verified: true, name: "Persona Official" },
    tier: "static",
    entry: "index.html",
    state: "reviewed_pending_owner",
    digest: DIGEST_V1,
    revision: "fixture-revision-1",
    allowed_actions: [],
    fallback_ui: "mahjong-declarative",
    files: [
      { path: "index.html", sha256: "aaaa1111bbbb2222", bytes: 4096, diff: "unchanged" },
      { path: "assets/tiles/5m.png", sha256: "cccc3333dddd4444", bytes: 2048, diff: "added" },
    ],
    static_findings: [
      { id: "f1", code: "INLINE_SCRIPT", severity: "info", path: "index.html", line: 12, summary: "Local script runs in the sandbox." },
    ],
    ...overrides,
  };
}

function makePayload(overrides: Partial<WebBundlePayload> = {}): WebBundlePayload {
  return {
    digest: DIGEST_V1,
    revision: "fixture-revision-1",
    entry: "index.html",
    html: `<button data-tile="5m">5m</button>`,
    assets: {},
    ...overrides,
  };
}

function enabledStatus(overrides: Partial<WebBundlePageStatus> = {}): WebBundlePageStatus {
  return baseStatus({
    state: "enabled",
    activation_id: "active-page",
    grant_id: "active-grant",
    authorized_at: "2026-12-04T12:05:00Z",
    ...overrides,
  });
}

function clientFor(status: WebBundlePageStatus): ExtensionWebBundleClient {
  return {
    getStatus: vi.fn(async () => status),
    authorize: vi.fn(async () => status), revoke: vi.fn(async () => status),
    loadBundle: vi.fn(async () => makePayload()),
    queryData: vi.fn(async () => ({ data: {} })),
    invokeAction: vi.fn(async () => ({ state: "complete" })),
  };
}

let container: HTMLDivElement;
let root: Root | null = null;

function mount(node: ReactNode) {
  act(() => {
    root ??= createRoot(container);
    root.render(node);
  });
}

function byTestId<T extends HTMLElement = HTMLElement>(id: string): T {
  const el = container.querySelector(`[data-testid="${id}"]`);
  expect(el, `missing [data-testid="${id}"]`).toBeTruthy();
  return el as T;
}

function click(el: HTMLElement) {
  act(() => {
    el.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true }));
  });
}

async function flushUi(ticks = 6) {
  await act(async () => {
    for (let i = 0; i < ticks; i++) await Promise.resolve();
  });
}

async function clickAsync(el: HTMLElement) {
  await act(async () => {
    el.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true }));
    await Promise.resolve();
  });
}

beforeAll(async () => {
  (globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;
  await initI18n("en");
  await loadPages();
});

beforeEach(() => {
  vi.clearAllMocks();
  localStorage.clear();
  vi.spyOn(tierRouter, "isVerifiedDesktopTier1").mockReturnValue(true);
  vi.stubGlobal("navigator", { userActivation: { isActive: true } });
  container = document.createElement("div");
  document.body.appendChild(container);
  root = null;
});

afterEach(() => {
  if (root) {
    act(() => root!.unmount());
    root = null;
  }
  container.remove();
  document.documentElement.className = "";
  document.documentElement.removeAttribute("style");
  document.documentElement.removeAttribute("data-light-theme");
  document.documentElement.removeAttribute("data-dark-theme");
  document.documentElement.removeAttribute("data-accent");
  document.documentElement.removeAttribute("data-text-size");
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("ExtensionWebRiskCard", () => {
  it("shows source, allowed actions and their consequences before enabling", () => {
    const onAuthorize = vi.fn();
    const onSwitchToFallback = vi.fn();
    const status = baseStatus({ provenance: "third_party_signed", publisher: { verified: true, name: "Fixture key" },
      tier: "privileged", allowed_actions: ["preview", "reset"], confirm_actions: ["preview"], destructive_actions: ["reset"] });
    mount(<ExtensionWebRiskCard status={status} onAuthorize={onAuthorize} onSwitchToFallback={onSwitchToFallback} />);
    expect(container.textContent).toContain("Third-party signature · Fixture key");
    expect(container.textContent).toContain("Tier 2");
    expect(container.querySelector("[data-allowed-actions]")?.textContent).toBe("preview, reset");
    expect(container.textContent).toContain("Requires confirmationpreview");
    expect(container.textContent).toContain("Can change or delete datareset");
    click(byTestId("ext-web-fallback-btn"));
    expect(onSwitchToFallback).toHaveBeenCalledOnce();
    click(byTestId("ext-web-authorize-btn"));
    expect(onAuthorize).toHaveBeenCalledOnce();
  });
});

function connectFrame() {
  const frame = container.querySelector("iframe")!;
  const nonce = /"nonce":"([\w-]+)"/.exec(frame.srcdoc)![1];
  const port = { postMessage: vi.fn(), close: vi.fn(), onmessage: null } as unknown as MessagePort;
  const connect = (token: string, source: Window) => window.dispatchEvent(new MessageEvent("message", {
    data: { type: "persona.web-bundle", nonce: token }, source, origin: "null", ports: [port],
  }));
  connect("wrong", frame.contentWindow!);
  connect(nonce, window);
  expect(port.onmessage).toBeNull();
  connect(nonce, frame.contentWindow!);
  frame.focus();
  let id = 0;
  const send = (kind: string, fields: Record<string, unknown> = {}) => port.onmessage!.call(port, {
    data: { kind, nonce, id: ++id, ...fields },
  } as MessageEvent);
  act(() => { void send("ready"); });
  return { port, send, nonce, frame };
}

const privileged = () => enabledStatus({ tier: "privileged", backend_artifact_digest: "backend",
  allowed_actions: ["solve", "reset"], destructive_actions: ["reset"], allowed_queries: ["read"] });

describe("ExtensionWebBundleHost and ExtensionWebBundleView", () => {
  it("checks the nonce, gesture and action list before opening a host confirmation", async () => {
    const status = privileged();
    const client = clientFor(status);
    mount(<ExtensionWebBundleHost status={status} payload={makePayload()} client={client} onRevoke={vi.fn()} />);
    const { send, port } = connectFrame();
    await send("action", { name: "solve", gesture: true, nonce: "incorrect" });
    await send("action", { name: "unlisted", gesture: true });
    await send("action", { name: "solve", gesture: false });
    expect(client.invokeAction).not.toHaveBeenCalled();
    await send("legacy", { name: "solve", gesture: true, input: JSON.stringify({ input: "example" }) });
    expect(client.invokeAction).toHaveBeenLastCalledWith("steam", "mahjong-table", "solve", expect.objectContaining({
      grant_id: status.grant_id, activation_id: status.activation_id, backend_artifact_digest: "backend", confirmed: false, payload: { input: "example" },
    }));
    act(() => { void send("action", { name: "reset", gesture: true, input: "[1,2]" }); });
    const dialog = document.querySelector('[role="dialog"]')!;
    expect(dialog.textContent).toContain("This action can change or remove data.");
    expect(container.querySelector("iframe")!.contains(dialog)).toBe(false);
    expect(client.invokeAction).toHaveBeenCalledTimes(1);
    await clickAsync(dialog.querySelector('[data-testid="ext-web-confirm-action"]')!);
    expect(client.invokeAction).toHaveBeenLastCalledWith("steam", "mahjong-table", "reset", expect.objectContaining({ confirmed: true, params: [1, 2] }));
    expect(port.postMessage).toHaveBeenLastCalledWith(expect.objectContaining({ ok: true, value: { state: "complete" } }));
  });

  it("never grants backend access to a static page, including an official one", async () => {
    const status = { ...privileged(), tier: "static" as const, provenance: "official_signed" as const };
    const client = clientFor(status);
    mount(<ExtensionWebBundleHost status={status} payload={makePayload()} client={client} onRevoke={vi.fn()} />);
    const { send, port } = connectFrame();
    await send("query", { name: "read" });
    await send("action", { name: "solve", gesture: true });
    expect(client.queryData).not.toHaveBeenCalled();
    expect(client.invokeAction).not.toHaveBeenCalled();
    expect(port.postMessage).toHaveBeenLastCalledWith(expect.objectContaining({ ok: false }));
  });

  it("requires a current host gesture and clears only an unchanged clipboard", async () => {
    vi.useFakeTimers();
    try {
      const clipboard = { writeText: vi.fn(async () => {}), readText: vi.fn(async () => "replacement") };
      const userActivation = { isActive: false };
      vi.stubGlobal("navigator", { userActivation, clipboard });
      mount(<ExtensionWebBundleHost status={enabledStatus()} payload={makePayload()} onRevoke={vi.fn()} />);
      const { send } = connectFrame();
      const copy = (text: string) => send("copy", { gesture: true, name: "", input: JSON.stringify({ text, clearAfterSeconds: 5 }) });
      await copy("example");
      userActivation.isActive = true;
      await copy("x".repeat(4097));
      expect(clipboard.writeText).not.toHaveBeenCalled();
      await copy("example");
      await vi.advanceTimersByTimeAsync(5000);
      expect(clipboard.writeText).toHaveBeenCalledExactlyOnceWith("example");
      clipboard.readText.mockResolvedValueOnce("example");
      await copy("example");
      await vi.advanceTimersByTimeAsync(5000);
      expect(clipboard.writeText).toHaveBeenLastCalledWith("");
    } finally {
      vi.useRealTimers();
    }
  });

  it("rejects resources outside the live file list before starting the guest", () => {
    const payload = makePayload({ resources: { scripts: { "other.js": "" } } });
    mount(<ExtensionWebBundleHost status={enabledStatus()} payload={payload} onRevoke={vi.fn()} />);
    expect(container.querySelector("iframe")).toBeNull();
    expect(container.querySelector("[data-sandbox-reason=crash]")).toBeTruthy();
  });

  it.each(["revoke", "digest", "stale query"])("aborts all live requests and closes the port on %s", async cause => {
    const status = privileged();
    const client = clientFor(status);
    const onUseRejected = vi.fn();
    const props = { status, client, onRevoke: vi.fn(), onUseRejected };
    vi.mocked(client.invokeAction).mockReturnValue(new Promise(() => {}));
    vi.mocked(client.queryData).mockReturnValue(new Promise(() => {}));
    mount(<ExtensionWebBundleHost {...props} payload={makePayload()} />);
    const { send, frame, port } = connectFrame();
    void send("action", { gesture: true, name: "solve" });
    void send("query", { name: "read" });
    const action = vi.mocked(client.invokeAction).mock.calls[0][3];
    const query = vi.mocked(client.queryData).mock.calls[0][3];
    expect(query.signal.aborted).toBe(false);
    if (cause === "revoke") click(byTestId("ext-web-revoke-btn"));
    if (cause === "digest") mount(<ExtensionWebBundleHost {...props} payload={makePayload({ digest: DIGEST_V2 })} />);
    if (cause === "stale query") {
      vi.mocked(client.queryData).mockRejectedValueOnce(new ApiError(409, "", { code: "web_bundle_stale" }));
      await act(async () => { await send("query", { name: "read" }); });
      expect(onUseRejected).toHaveBeenCalledWith(status.grant_id);
    }
    expect(query.signal.aborted && action.signal.aborted).toBe(true);
    expect(frame.srcdoc).toBe("");
    expect(port.close).toHaveBeenCalledOnce();
    expect(container.querySelector("iframe")).toBeNull();
    expect(hubEvents.get("extension_ui")?.size).toBe(0);
  });

  it("synchronously clears the live frame on its Hub grant revocation and rejects a stale enabled status", async () => {
    const status = enabledStatus({ provenance: "official_signed" });
    const client = clientFor(status);
    mount(<ExtensionWebBundleView extensionId="steam" pageId="mahjong-table" manager="manager-example"
      initialStatus={status} client={client} />);
    await act(async () => {});
    const frame = container.querySelector("iframe")!;
    expect(frame).toBeTruthy();
    expect(container.textContent).toContain("Official signature");
    frame.srcdoc = "<p>Previous drawing</p>";
    const emit = (manager: string, grant: string) => hubEvents.get(WEB_BUNDLE_GRANT_REVOKED)?.forEach(
      (receive) => receive({ manager, grant_id: grant }),
    );
    act(() => { emit("manager-other", "active-grant"); emit("manager-example", "old-grant"); });
    expect(frame.isConnected).toBe(true);
    await act(async () => {
      emit("manager-example", "active-grant");
      expect(frame.srcdoc).toBe("");
      expect(container.querySelector("iframe")).toBeNull();
      expect(container.querySelector("[data-extension-web-risk-card]")).toBeTruthy();
    });
    expect(client.getStatus).toHaveBeenCalledTimes(1);
    expect(client.loadBundle).toHaveBeenCalledTimes(1);
    expect(container.querySelector("iframe")).toBeNull();
  });

  it("never loads an initial status whose grant was revoked before the queued render", async () => {
    const status = enabledStatus();
    const client = clientFor(status);
    let reply!: (status: WebBundlePageStatus) => void;
    vi.mocked(client.getStatus).mockReturnValueOnce(new Promise((resolve) => { reply = resolve; }));
    mount(<ExtensionWebBundleView extensionId="steam" pageId="mahjong-table" manager="manager-example" client={client} />);
    await act(async () => {
      reply(status);
      await Promise.resolve();
      for (const receive of hubEvents.get(WEB_BUNDLE_GRANT_REVOKED) ?? []) {
        receive({ manager: "manager-example", grant_id: status.grant_id });
      }
    });
    expect(container.querySelector("[data-extension-web-risk-card]")).toBeTruthy();
    expect(client.loadBundle).not.toHaveBeenCalled();
  });

  it("renders unforgeable host chrome outside the sandbox and clears it immediately on revoke", () => {
    const onRevoke = vi.fn();

    mount(
      <ExtensionWebBundleHost
        status={enabledStatus()}
        payload={makePayload()}
        onRevoke={onRevoke}
      />,
    );

    // Unforgeable chrome sits OUTSIDE the sandbox viewport
    const chrome = container.querySelector("[data-extension-web-chrome]");
    const sandbox = container.querySelector("[data-extension-web-sandbox]");
    const iframe = sandbox?.querySelector("iframe");
    expect(chrome).toBeTruthy();
    expect(sandbox).toBeTruthy();
    expect(iframe).toBeTruthy();
    expect(chrome?.contains(iframe!)).toBe(false);
    expect(iframe?.getAttribute("sandbox")).toBe(FRAME_SANDBOX);
    expect(chrome?.textContent).toContain("Steam");
    expect(chrome?.textContent).toContain("Verified · Persona Official");
    expect(chrome?.textContent).toContain("Sandboxed Web View · Offline");

    expect(iframe?.name).toMatch(/^persona-html-sandbox:/);
    click(byTestId("ext-web-revoke-btn"));
    expect(iframe?.srcdoc).toBe("");
    expect(onRevoke).toHaveBeenCalledTimes(1);
    expect(container.querySelector("iframe")).toBeNull();
    expect(container.querySelector("[data-extension-web-host]")?.getAttribute("data-sandbox-reason")).toBe("revoked");
  });

  it("refuses to mount sandbox when payload digest mismatches status digest", () => {
    mount(
      <ExtensionWebBundleHost
        status={enabledStatus()}
        payload={makePayload({ digest: DIGEST_V2 })}
        onRevoke={vi.fn()}
      />,
    );
    expect(container.querySelector("iframe")).toBeNull();
    expect(container.querySelector("[data-extension-web-host]")?.getAttribute("data-sandbox-reason")).toBe("digest_mismatch");
  });

  it("restarts the sandbox cleanly when Run again is clicked after a runtime stop", () => {
    mount(<ExtensionWebBundleHost status={enabledStatus()} payload={makePayload()} onRevoke={vi.fn()} />);
    const first = connectFrame();
    expect(container.querySelector("[data-extension-web-host]")?.getAttribute("data-sandbox-state")).toBe("running");
    act(() => { void first.send("closed"); });
    expect(container.querySelector("iframe")).toBeNull();
    expect(container.querySelector("[data-extension-web-host]")?.getAttribute("data-sandbox-reason")).toBe("crash");
    click(byTestId("ext-web-retry-btn"));
    const next = connectFrame();
    expect(next.nonce).not.toBe(first.nonce);
    expect(container.querySelector("[data-extension-web-host]")?.getAttribute("data-sandbox-state")).toBe("running");
  });

  it("recovers automatically when a matching digest payload arrives after a digest mismatch", () => {
    const statusV1 = enabledStatus({
      digest: DIGEST_V1,
      revision: "fixture-revision-1",
    });
    const statusV2 = enabledStatus({
      digest: DIGEST_V2,
      revision: "fixture-revision-2",
    });

    // 1. Mount running with matching v1 payload
    mount(
      <ExtensionWebBundleHost
        status={statusV1}
        payload={makePayload({ digest: DIGEST_V1, revision: "fixture-revision-1" })}
        onRevoke={vi.fn()}
      />,
    );
    const first = connectFrame();
    expect(container.querySelector("iframe")).toBeTruthy();

    // 2. Status upgrades to v2 while payload is still v1 -> immediate teardown
    mount(
      <ExtensionWebBundleHost
        status={statusV2}
        payload={makePayload({ digest: DIGEST_V1, revision: "fixture-revision-1" })}
        onRevoke={vi.fn()}
      />,
    );
    expect(container.querySelector("iframe")).toBeNull();
    expect(container.querySelector("[data-extension-web-host]")?.getAttribute("data-sandbox-reason")).toBe("digest_mismatch");

    // 3. Matching v2 payload arrives -> automatically remounts and starts v2
    mount(
      <ExtensionWebBundleHost
        status={statusV2}
        payload={makePayload({ digest: DIGEST_V2, revision: "fixture-revision-2", html: `<button data-tile="6m">6m</button>` })}
        onRevoke={vi.fn()}
      />,
    );
    expect(connectFrame().nonce).not.toBe(first.nonce);
    expect(container.querySelector("iframe")).toBeTruthy();
    expect(container.querySelector("[data-extension-web-host]")?.getAttribute("data-sandbox-state")).toBe("running");
  });

  it.each(["third_party_signed", "unsigned"] as const)("enables %s once without polling, then requires an explicit new grant", async (provenance) => {
    vi.useFakeTimers();
    try {
      const pending = baseStatus({ provenance, publisher: { verified: provenance === "third_party_signed" } });
      const client = clientFor(pending);
      vi.mocked(client.authorize).mockResolvedValueOnce(enabledStatus({ provenance }))
        .mockResolvedValueOnce(enabledStatus({ provenance, grant_id: "replacement", revision: "next" }));
      vi.mocked(client.revoke).mockResolvedValueOnce({ ...pending, revision: "next", revoked: true });
      vi.mocked(client.loadBundle).mockResolvedValueOnce(makePayload()).mockResolvedValueOnce(makePayload({ revision: "next" }));
      mount(<ExtensionWebBundleView extensionId="steam" pageId="mahjong-table" client={client} />);
      await flushUi();
      await act(async () => { await vi.advanceTimersByTimeAsync(10_000); });
      expect(client.getStatus).toHaveBeenCalledOnce();
      expect(client.loadBundle).not.toHaveBeenCalled();
      expect(container.textContent).toContain(provenance === "unsigned" ? "Unsigned / Local" : "Third-party signature");
      await clickAsync(byTestId("ext-web-authorize-btn"));
      expect(client.authorize).toHaveBeenCalledOnce();
      expect(container.querySelector("iframe")).toBeTruthy();
      await clickAsync(byTestId("ext-web-revoke-btn"));
      expect(container.querySelector("iframe")).toBeNull();
      expect(container.textContent).toContain("Disabled");
      expect(byTestId("ext-web-authorize-btn").textContent).toContain("Enable again");
      await clickAsync(byTestId("ext-web-authorize-btn"));
      expect(client.authorize).toHaveBeenLastCalledWith("steam", "mahjong-table", expect.objectContaining({ revision: "next" }));
      expect(container.querySelector("iframe")).toBeTruthy();
      expect(client.getStatus).toHaveBeenCalledOnce();
    } finally {
      vi.useRealTimers();
    }
  });

  it("signals full-viewport mode only while the authorized sandbox host is mounted and resets on revoke, hub revocation, and unmount (#27741)", async () => {
    const pending = baseStatus();
    let grantSeq = 0;
    let currentGrantId = "";
    let resolvePayload!: (payload: WebBundlePayload) => void;
    const onFullViewport = vi.fn();
    const client: ExtensionWebBundleClient = {
      getStatus: vi.fn(async () => pending),
      authorize: vi.fn(async () => {
        currentGrantId = `active-grant-${++grantSeq}`;
        return enabledStatus({ grant_id: currentGrantId });
      }),
      revoke: vi.fn(async () => pending),
      loadBundle: vi.fn(() => new Promise<WebBundlePayload>((resolve) => { resolvePayload = resolve; })),
      queryData: vi.fn(async () => ({ data: {} })),
      invokeAction: vi.fn(async () => ({ state: "complete" })),
    };

    mount(
      <ExtensionWebBundleView
        extensionId="steam"
        pageId="mahjong-table"
        manager="manager-example"
        client={client}
        onFullViewport={onFullViewport}
      />,
    );

    // Loading state and Risk Card keep centered reading layout (full-viewport off).
    expect(onFullViewport).toHaveBeenLastCalledWith(false);
    await flushUi();
    expect(container.querySelector("[data-extension-web-risk-card]")).toBeTruthy();
    expect(onFullViewport).toHaveBeenLastCalledWith(false);

    // Authorize transitions to payload loading (still full-viewport off until payload mounts host).
    await clickAsync(byTestId("ext-web-authorize-btn"));
    await flushUi();
    expect(container.querySelector("[data-extension-web-host]")).toBeNull();
    expect(onFullViewport).toHaveBeenLastCalledWith(false);

    // Payload resolves -> host mounts -> full-viewport turns on, preserving compact chrome & isolation invariants.
    await act(async () => {
      resolvePayload(makePayload());
      await Promise.resolve();
    });
    const hostEl = container.querySelector<HTMLElement>("[data-extension-web-host]")!;
    const chromeEl = container.querySelector<HTMLElement>("[data-extension-web-chrome]")!;
    const sandboxEl = container.querySelector<HTMLElement>("[data-extension-web-sandbox]")!;
    const iframeEl = sandboxEl.querySelector("iframe")!;
    expect(hostEl.className).toContain("flex-1");
    expect(hostEl.className).toContain("min-h-0");
    expect(chromeEl.className).toContain("py-1.5");
    expect(chromeEl.contains(iframeEl)).toBe(false);
    expect(sandboxEl.className).toContain("isolate");
    expect(sandboxEl.className).toContain("z-0");
    expect(iframeEl.getAttribute("sandbox")).toBe(FRAME_SANDBOX);
    expect(iframeEl.className).toContain("flex-1");
    expect(iframeEl.className).toContain("min-h-0");
    expect(onFullViewport).toHaveBeenLastCalledWith(true);

    // Revoking immediately restores full-viewport off and returns to Risk Card.
    await clickAsync(byTestId("ext-web-revoke-btn"));
    await flushUi();
    expect(container.querySelector("[data-extension-web-risk-card]")).toBeTruthy();
    expect(onFullViewport).toHaveBeenLastCalledWith(false);

    // Re-authorize, mount payload, then simulate Hub revocation -> synchronously turns full-viewport off.
    await clickAsync(byTestId("ext-web-authorize-btn"));
    await flushUi();
    await act(async () => {
      resolvePayload(makePayload());
      await Promise.resolve();
    });
    expect(onFullViewport).toHaveBeenLastCalledWith(true);
    await act(async () => {
      hubEvents.get(WEB_BUNDLE_GRANT_REVOKED)?.forEach((receive) =>
        receive({ manager: "manager-example", grant_id: currentGrantId }),
      );
    });
    expect(container.querySelector("[data-extension-web-risk-card]")).toBeTruthy();
    expect(onFullViewport).toHaveBeenLastCalledWith(false);

    // Unmounting while active also cleanly signals full-viewport off.
    const unmountSignal = vi.fn();
    const freshActive = enabledStatus({ grant_id: "active-grant-unmount" });
    const activeClient = clientFor(freshActive);
    mount(
      <ExtensionWebBundleView
        extensionId="steam"
        pageId="mahjong-table"
        initialStatus={freshActive}
        client={activeClient}
        onFullViewport={unmountSignal}
      />,
    );
    await flushUi();
    expect(unmountSignal).toHaveBeenLastCalledWith(true);
    act(() => {
      root!.unmount();
      root = null;
    });
    expect(unmountSignal).toHaveBeenLastCalledWith(false);
  });

  it("hot-updates all 25 tokens over one private port and disconnects on unmount", async () => {
    P_TOKEN_NAMES.forEach((name, index) => document.documentElement.style.setProperty(P_TOKEN_MAP[name], `rgb(${index} 20 40)`));
    mount(<ExtensionWebBundleHost status={enabledStatus({ provenance: "official_signed" })} payload={makePayload()} onRevoke={vi.fn()} />);
    const { frame, port } = connectFrame();
    const initial = frame.srcdoc;
    const posted = vi.mocked(port.postMessage);
    const vars = posted.mock.calls[0][0].vars;
    expect(Object.keys(vars)).toHaveLength(25);
    P_TOKEN_NAMES.forEach((name, index) => expect(vars[name]).toBe(`rgb(${index} 20 40)`));
    expect(frame.style.colorScheme).toBe("light");
    await act(async () => {
      document.documentElement.classList.add("dark");
      document.documentElement.style.setProperty("--accent", "rgb(217 119 6)");
    });
    expect(frame.style.colorScheme).toBe("dark");
    expect(posted).toHaveBeenLastCalledWith(expect.objectContaining({
      kind: "theme", dark: true, vars: expect.objectContaining({ "--p-accent": "rgb(217 119 6)" }),
    }));
    await act(async () => { document.documentElement.style.setProperty("--page", "rgb(18 22 38)"); });
    expect(posted).toHaveBeenCalledTimes(3);
    expect(posted.mock.lastCall![0].vars["--p-page"]).toBe("rgb(18 22 38)");
    expect(container.querySelector("iframe")).toBe(frame);
    expect(frame.srcdoc).toBe(initial);
    act(() => { root!.unmount(); root = null; });
    expect(port.close).toHaveBeenCalledOnce();
    await act(async () => { document.documentElement.classList.remove("dark"); });
    expect(posted).toHaveBeenCalledTimes(3);
  });

  it("renders distinct restrained host chrome tiers for official, third-party, and unsigned bundles with immediate revoke teardown", () => {
    const cases: Array<{
      label: string;
      status: WebBundlePageStatus;
      trust: "official" | "third_party" | "unsigned";
      verified: "true" | "false";
      expectedPublisher: string;
      expectIconOnlyRevoke: boolean;
    }> = [
      {
        label: "official_signed",
        status: enabledStatus({ provenance: "official_signed", publisher: { verified: true, name: "Persona Official" } }),
        trust: "official",
        verified: "true",
        expectedPublisher: "Official signature · Persona Official",
        expectIconOnlyRevoke: true,
      },
      {
        label: "third_party_signed",
        status: enabledStatus({ provenance: "third_party_signed", publisher: { verified: true, name: "Studio Example" } }),
        trust: "third_party",
        verified: "true",
        expectedPublisher: "Third-party signature · Studio Example",
        expectIconOnlyRevoke: false,
      },
      {
        label: "unsigned",
        status: enabledStatus({ provenance: "unsigned", publisher: { verified: false } }),
        trust: "unsigned",
        verified: "false",
        expectedPublisher: "Unsigned / Local",
        expectIconOnlyRevoke: false,
      },
    ];

    for (const tc of cases) {
      const onRevoke = vi.fn();
      const onSwitchToFallback = vi.fn();
      mount(
        <ExtensionWebBundleHost
          status={tc.status}
          payload={makePayload()}
          onRevoke={onRevoke}
          onSwitchToFallback={onSwitchToFallback}
        />,
      );

      const chrome = container.querySelector<HTMLElement>("[data-extension-web-chrome]")!;
      const sandbox = container.querySelector<HTMLElement>("[data-extension-web-sandbox]")!;
      const iframe = sandbox.querySelector("iframe")!;
      expect(chrome.getAttribute("data-chrome-trust"), tc.label).toBe(tc.trust);
      expect(chrome.contains(iframe), tc.label).toBe(false);
      expect(sandbox.className, tc.label).toContain("isolate");
      expect(sandbox.className, tc.label).toContain("overflow-hidden");
      expect(sandbox.className, tc.label).toContain("z-0");

      const publisherEl = chrome.querySelector<HTMLElement>(`[data-chrome-publisher-verified="${tc.verified}"]`)!;
      expect(publisherEl, tc.label).toBeTruthy();
      expect(publisherEl.textContent, tc.label).toContain(tc.expectedPublisher);
      expect(chrome.querySelector("[data-chrome-sandbox-badge]"), tc.label).toBeTruthy();

      const fallbackBtn = byTestId<HTMLButtonElement>("ext-web-chrome-fallback-btn");
      click(fallbackBtn);
      expect(onSwitchToFallback).toHaveBeenCalledTimes(1);

      const revokeBtn = byTestId<HTMLButtonElement>("ext-web-revoke-btn");
      expect(revokeBtn.getAttribute("aria-label"), tc.label).toBe("Disable / Revoke");
      if (tc.expectIconOnlyRevoke) {
        expect(revokeBtn.textContent?.trim(), tc.label).toBe("");
      } else {
        expect(revokeBtn.textContent, tc.label).toContain("Disable");
      }

      iframe.srcdoc = "<p>Running</p>";
      click(revokeBtn);
      expect(onRevoke, tc.label).toHaveBeenCalledTimes(1);
      expect(iframe.srcdoc, tc.label).toBe("");
      expect(container.querySelector("iframe"), tc.label).toBeNull();
      expect(container.querySelector("[data-extension-web-host]")?.getAttribute("data-sandbox-reason"), tc.label).toBe("revoked");

      act(() => {
        root!.unmount();
        root = null;
      });
    }
  });
});

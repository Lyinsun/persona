// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { initI18n } from "../../i18n";
import { applyCompleteSessions, getState, patchAssistant, reset } from "../../lib/store";
import type { Item, Session } from "../../lib/types";
import { forgetExpanded } from "./expanded";

await initI18n("en");

vi.hoisted(() => {
  const g = globalThis as Record<string, unknown>;
  g.matchMedia = () => ({ matches: false, addEventListener() {}, removeEventListener() {} });
  g.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
  g.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} takeRecords() { return []; } };
});

const transcript = vi.hoisted(() => ({ items: [] as Item[] }));
vi.mock("./useTranscript", () => ({
  useTranscript: () => ({
    items: transcript.items, loading: false, firstRead: true, error: "", hasMore: false,
    streaming: "", history: "leader-history", reload: vi.fn(), loadEarlier: vi.fn(), expandFold: vi.fn(),
  }),
}));
vi.mock("./Composer", async (load) => ({ ...await load<typeof import("./Composer")>(), Composer: () => null }));
vi.mock("../../lib/panel", async (load) => ({ ...await load<typeof import("../../lib/panel")>(), usePanel: () => null }));
vi.mock("../assistant/Persona", () => ({ usePersona: () => ({ name: "Persona" }) }));

const { ChatView } = await import("./ChatView");
const MID = "hub";
const SID = "direction-leader";
const OTHER = "other-direction-leader";
const row: Session = { machine_id: MID, session_id: SID, title: "Direction", cwd: "/example", status: "idle", state: "idle", assistant: true };
const otherRow: Session = { ...row, session_id: OTHER, title: "Other direction" };
const at = "2026-12-15T12:00:00Z";
const routine: Item = {
  id: "routine#0", seq: 1, ts: at, role: "user", kind: "text", text: "Routine scheduled input",
  injected: { kind: "followup", state: "daily", title: "Routine check", line: "Routine check started" },
  source: { kind: "patrol", title: "Routine check" },
};
const routineAnswer: Item = { id: "routine-answer#0", seq: 2, ts: at, role: "assistant", kind: "text", text: "Routine answer remains reachable" };
const sourceOnlyWarning: Item = {
  id: "source-only#0", seq: 3, ts: at, role: "user", kind: "text", text: "Historical event with unknown severity",
  source: { kind: "extension", title: "Legacy monitor" },
};

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
let host: HTMLDivElement;
let root: Root;

beforeEach(() => {
  localStorage.clear();
  forgetExpanded();
  transcript.items = [];
  reset();
  Object.assign(getState(), {
    loaded: true,
    assistant: { machine_id: MID, main: "main-chat", leaders: [SID, OTHER], conversations: [row, otherRow] },
  });
  applyCompleteSessions([row, otherRow]);
  history.replaceState(null, "", `/persona/${SID}`);
  vi.stubGlobal("fetch", vi.fn(async () => Response.json({})));
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(async () => {
  await act(async () => root.unmount());
  host.remove();
  history.replaceState(null, "", "/");
  reset();
  forgetExpanded();
  vi.unstubAllGlobals();
});

async function open(embedded = false, sid = SID) {
  history.replaceState(null, "", `/persona/${sid}`);
  await act(async () => { root.render(<ChatView mid={MID} sid={sid} assistant embedded={embedded} />); });
  for (let i = 0; i < 6; i++) await act(async () => { await vi.dynamicImportSettled(); });
}

describe("ChatView leader timeline integration", () => {
  it("keeps the Full log control available in an embedded leader pane", async () => {
    transcript.items = [routine, routineAnswer];
    await open(true);
    const bar = host.querySelector('[data-testid="leader-timeline-bar"]');
    expect(bar).not.toBeNull();
    expect(host.querySelector("[data-background-fold-group]")).not.toBeNull();
    expect(host.textContent).not.toContain(routineAnswer.text);
    await act(async () => { host.querySelector<HTMLButtonElement>('[data-testid="leader-view-full"]')!.click(); });
    expect(bar?.getAttribute("data-leader-view-mode")).toBe("full");
    expect(host.querySelector("[data-background-fold-group]")).toBeNull();
    expect(host.textContent).toContain(routineAnswer.text);
  });

  it("isolates and restores each leader conversation's view choice", async () => {
    transcript.items = [routine, routineAnswer];
    await open();
    await act(async () => { host.querySelector<HTMLButtonElement>('[data-testid="leader-view-full"]')!.click(); });
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')?.getAttribute("data-leader-view-mode")).toBe("full");
    await open(false, OTHER);
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')?.getAttribute("data-leader-view-mode")).toBe("focused");
    await open();
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')?.getAttribute("data-leader-view-mode")).toBe("full");
  });

  it("counts a fail-visible automated row as attention, not as folded or an empty focused view", async () => {
    transcript.items = [sourceOnlyWarning];
    await open();
    expect(host.querySelector('[data-testid="leader-timeline-status"]')?.textContent).toBe("Showing 1 attention event");
    expect(host.querySelector('[data-testid="leader-only-folded-hint"]')).toBeNull();
    expect(host.textContent).toContain("Legacy monitor");
  });

  it("hides the switch bar when the owner Labs setting is on but keeps the fold summary expandable", async () => {
    transcript.items = [routine, routineAnswer];
    await open();
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).not.toBeNull();
    await act(async () => { patchAssistant({ hide_leader_view_bar: true }); });
    await vi.dynamicImportSettled();
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();
    const group = host.querySelector("[data-background-fold-group]");
    expect(group).not.toBeNull();
    expect(group?.getAttribute("data-background-fold-state")).toBe("collapsed");
    expect(host.textContent).not.toContain(routineAnswer.text);
    await act(async () => { host.querySelector<HTMLButtonElement>('[data-testid="background-fold-toggle"]')!.click(); });
    expect(host.querySelector("[data-background-fold-group]")?.getAttribute("data-background-fold-state")).toBe("expanded");
    expect(host.querySelectorAll("[data-background-fold-item]").length).toBeGreaterThan(0);
  });

  it("stays Focused when the bar is hidden even if Full log was remembered", async () => {
    transcript.items = [routine, routineAnswer];
    await open();
    await act(async () => { host.querySelector<HTMLButtonElement>('[data-testid="leader-view-full"]')!.click(); });
    expect(host.querySelector("[data-background-fold-group]")).toBeNull();
    expect(host.textContent).toContain(routineAnswer.text);
    await act(async () => { patchAssistant({ hide_leader_view_bar: true }); });
    await vi.dynamicImportSettled();
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();
    const group = host.querySelector("[data-background-fold-group]");
    expect(group).not.toBeNull();
    expect(group?.getAttribute("data-background-fold-state")).toBe("collapsed");
    expect(host.textContent).not.toContain(routineAnswer.text);
  });
});

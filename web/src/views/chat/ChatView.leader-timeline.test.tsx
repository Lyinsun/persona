// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { initI18n } from "../../i18n";
import { applyCompleteSessions, getState, patchAssistant, reset } from "../../lib/store";
import type { Item, Session } from "../../lib/types";
import type { PublicPlacements } from "../../lib/ui-placements-client";
import {
  uIPlacementID,
  uIPlacementManagerID,
  uIPlacementRegionID,
  uIPlacementRevision,
  uIPlacementScope,
  type UIPlacementEntry,
  type UIPlacementVisibility,
} from "../../lib/ui-placements-wire";
import {
  CONVERSATION_CHROME_REGION,
  CONVERSATION_GOAL_BAR,
  CONVERSATION_LEADER_TIMELINE,
  CONVERSATION_NAV_RAIL,
  CONVERSATION_PINNED_ANCHOR_BAR,
  CONVERSATION_QUEUE_STRIP,
  CONVERSATION_RELATION_BAR,
  CONVERSATION_RUNNING_STATUS_BAR,
  CONVERSATION_TOPICS_BAR,
} from "./conversation-chrome-placements";
import { forgetExpanded } from "./expanded";

await initI18n("en");

vi.hoisted(() => {
  const g = globalThis as Record<string, unknown>;
  g.matchMedia = () => ({ matches: false, addEventListener() {}, removeEventListener() {} });
  g.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
  g.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} takeRecords() { return []; } };
});

const placementState = vi.hoisted(() => ({
  snapshot: undefined as PublicPlacements | undefined,
  listeners: new Set<() => void>(),
}));
vi.mock("../../lib/ui-placements-client", async (load) => {
  const actual = await load<typeof import("../../lib/ui-placements-client")>();
  const { useSyncExternalStore } = await import("react");
  const subscribe = (listener: () => void) => {
    placementState.listeners.add(listener);
    return () => { placementState.listeners.delete(listener); };
  };
  return {
    ...actual,
    usePublicUIPlacements: () => useSyncExternalStore(subscribe, () => placementState.snapshot, () => placementState.snapshot),
    usePublicUIPlacementsReadOnly: () => undefined,
  };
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

const owner = { kind: "hub_public" as const, hub_scope: "test-hub", manager_id: uIPlacementManagerID("assistant") };
const webEntry = (id: string, visibility: UIPlacementVisibility): UIPlacementEntry => ({
  id: uIPlacementID(id), visibility, binding: { hosts: ["web"] },
});

function makeChromePlacements(
  mode: "unadopted" | "hidden" | "pinned" | "old-hub",
): PublicPlacements {
  const region_id = uIPlacementRegionID(CONVERSATION_CHROME_REGION);
  if (mode === "old-hub") {
    return {
      layout: { owner, revision: uIPlacementRevision("rev-old"), baseline: [], overrides: [] },
      recommendation: { digest: "digest-old", baseline: [] },
    };
  }
  const baseEntries = [
    webEntry(CONVERSATION_NAV_RAIL, "pinned"),
    webEntry(CONVERSATION_RELATION_BAR, "pinned"),
    webEntry(CONVERSATION_TOPICS_BAR, "pinned"),
    webEntry(CONVERSATION_PINNED_ANCHOR_BAR, "pinned"),
    webEntry(CONVERSATION_GOAL_BAR, "pinned"),
    webEntry(CONVERSATION_RUNNING_STATUS_BAR, "pinned"),
    webEntry(CONVERSATION_QUEUE_STRIP, "pinned"),
    ...(mode === "unadopted" ? [] : [webEntry(CONVERSATION_LEADER_TIMELINE, "hidden")]),
  ];
  return {
    layout: {
      owner,
      revision: uIPlacementRevision(`rev-${mode}`),
      baseline: [{ scope: uIPlacementScope("global"), region_id, entries: baseEntries }],
      overrides: mode === "pinned"
        ? [{ scope: uIPlacementScope("web:regular"), region_id, entries: [{ id: uIPlacementID(CONVERSATION_LEADER_TIMELINE), visibility: "pinned" }] }]
        : [],
    },
    recommendation: {
      digest: "digest-chrome",
      baseline: [{ scope: uIPlacementScope("global"), region_id, entries: [...baseEntries, ...(mode === "unadopted" ? [webEntry(CONVERSATION_LEADER_TIMELINE, "hidden")] : [])] }],
    },
  };
}

function setPlacements(next: PublicPlacements | undefined) {
  placementState.snapshot = next;
  placementState.listeners.forEach((listener) => listener());
}

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
let host: HTMLDivElement;
let root: Root;

beforeEach(() => {
  localStorage.clear();
  forgetExpanded();
  transcript.items = [];
  placementState.snapshot = undefined;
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

describe("ChatView leader timeline governance (#33369)", () => {
  it.each([
    ["cold start (undefined placements)", undefined, false],
    ["fresh install (default hidden)", makeChromePlacements("hidden"), false],
    ["upgrade without adoption", makeChromePlacements("unadopted"), false],
    ["old hub without chrome bucket", makeChromePlacements("old-hub"), false],
    ["embedded pane default hidden", makeChromePlacements("hidden"), true],
    ["embedded pane cold start", undefined, true],
  ] as const)("stays in legacy mode with no bar, no compactAutomated, and no leader-only fold on %s", async (_label, snap, embedded) => {
    setPlacements(snap);
    // Pre-existing localStorage preference must NOT opt in the feature by itself.
    const modeKey = `persona.leaderTimelineMode:${MID}/${SID}`;
    localStorage.setItem(modeKey, "full");
    transcript.items = [routine, routineAnswer];
    await open(embedded);

    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();
    expect(host.querySelector('[data-compact-automated="true"]')).toBeNull();
    expect(host.querySelector("[data-background-fold-group]")).toBeNull();
    expect(host.textContent).toContain(routineAnswer.text);
    // Stored preference stays intact for when the user explicitly opts in later.
    expect(localStorage.getItem(modeKey)).toBe("full");
  });

  it("shows LeaderTimelineBar in both full-page and embedded views once explicitly pinned, and cleanly returns to legacy when hidden again", async () => {
    transcript.items = [routine, routineAnswer];
    const modeKey = `persona.leaderTimelineMode:${MID}/${SID}`;
    localStorage.setItem(modeKey, "full");

    // 1. Default hidden -> legacy mode in main view
    setPlacements(makeChromePlacements("hidden"));
    await open(false);
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();
    expect(host.querySelector('[data-compact-automated="true"]')).toBeNull();

    // 2. Explicitly pin core/conversation.leader-timeline -> restores saved "full" mode immediately
    await act(async () => { setPlacements(makeChromePlacements("pinned")); });
    for (let i = 0; i < 4; i++) await act(async () => { await vi.dynamicImportSettled(); });
    const bar = host.querySelector('[data-testid="leader-timeline-bar"]');
    expect(bar).not.toBeNull();
    expect(bar?.getAttribute("data-leader-view-mode")).toBe("full");
    expect(host.querySelector('[data-compact-automated="true"]')).not.toBeNull();
    expect(host.textContent).toContain(routineAnswer.text);

    // 3. Switch to Focused -> folds routine patrol round
    await act(async () => { host.querySelector<HTMLButtonElement>('[data-testid="leader-view-focused"]')!.click(); });
    expect(bar?.getAttribute("data-leader-view-mode")).toBe("focused");
    expect(host.querySelector("[data-background-fold-group]")).not.toBeNull();
    expect(host.textContent).not.toContain(routineAnswer.text);
    expect(localStorage.getItem(modeKey)).toBe("focused");

    // 4. Turn placement back to hidden -> returns cleanly to legacy mode (no bar, no compactAutomated, no leader-only fold)
    await act(async () => { setPlacements(makeChromePlacements("hidden")); });
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();
    expect(host.querySelector('[data-compact-automated="true"]')).toBeNull();
    expect(host.querySelector("[data-background-fold-group]")).toBeNull();
    expect(host.textContent).toContain(routineAnswer.text);
    // Saved preference survives disable
    expect(localStorage.getItem(modeKey)).toBe("focused");

    // 5. Same behavior in embedded view when explicitly enabled
    await act(async () => { setPlacements(makeChromePlacements("pinned")); });
    await open(true);
    const embeddedBar = host.querySelector('[data-testid="leader-timeline-bar"]');
    expect(embeddedBar).not.toBeNull();
    expect(embeddedBar?.getAttribute("data-leader-view-mode")).toBe("focused");
    expect(host.querySelector("[data-background-fold-group]")).not.toBeNull();
    await act(async () => { host.querySelector<HTMLButtonElement>('[data-testid="leader-view-full"]')!.click(); });
    expect(embeddedBar?.getAttribute("data-leader-view-mode")).toBe("full");
    expect(host.querySelector("[data-background-fold-group]")).toBeNull();
    expect(host.textContent).toContain(routineAnswer.text);
  });

  it("isolates and restores each leader conversation's view choice when enabled", async () => {
    setPlacements(makeChromePlacements("pinned"));
    transcript.items = [routine, routineAnswer];
    await open();
    await act(async () => { host.querySelector<HTMLButtonElement>('[data-testid="leader-view-full"]')!.click(); });
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')?.getAttribute("data-leader-view-mode")).toBe("full");
    await open(false, OTHER);
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')?.getAttribute("data-leader-view-mode")).toBe("focused");
    await open();
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')?.getAttribute("data-leader-view-mode")).toBe("full");
  });

  it("counts a fail-visible automated row as attention, not as folded or an empty focused view when enabled", async () => {
    setPlacements(makeChromePlacements("pinned"));
    transcript.items = [sourceOnlyWarning];
    await open();
    expect(host.querySelector('[data-testid="leader-timeline-status"]')?.textContent).toBe("Showing 1 attention event");
    expect(host.querySelector('[data-testid="leader-only-folded-hint"]')).toBeNull();
    expect(host.textContent).toContain("Legacy monitor");
  });

  it("hides the switch bar when the owner Labs setting is on but keeps the fold summary expandable", async () => {
    setPlacements(makeChromePlacements("pinned"));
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
    setPlacements(makeChromePlacements("pinned"));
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
    await act(async () => { patchAssistant({ hide_leader_view_bar: false }); });
    await act(async () => { await vi.dynamicImportSettled(); });
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')?.getAttribute("data-leader-view-mode")).toBe("full");
    expect(host.textContent).toContain(routineAnswer.text);
  });

  it.each([false, true])("keeps the hide-bar preference subordinate to placement opt-in (embedded=%s)", async (embedded) => {
    transcript.items = [routine, routineAnswer];
    patchAssistant({ hide_leader_view_bar: true });
    setPlacements(makeChromePlacements("unadopted"));
    await open(embedded);
    const expectLegacy = () => {
      expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();
      expect(host.querySelector('[data-compact-automated="true"]')).toBeNull();
      expect(host.querySelector("[data-background-fold-group]")).toBeNull();
      expect(host.textContent).toContain(routineAnswer.text);
    };
    expectLegacy();
    await act(async () => { setPlacements(makeChromePlacements("pinned")); });
    expect(host.querySelector('[data-testid="leader-timeline-bar"]')).toBeNull();
    expect(host.querySelector("[data-background-fold-group]")).not.toBeNull();
    await act(async () => { setPlacements(makeChromePlacements("hidden")); });
    expectLegacy();
  });
});

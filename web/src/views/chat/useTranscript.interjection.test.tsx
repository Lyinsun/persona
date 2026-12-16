// @vitest-environment jsdom
// Verifies history-reload recovery in useTranscript (#32887): folds spanning a real user
// follow-up boundary or hiding a prior user-facing reply before a follow-up are expanded
// silently on load without opening the UI work drawer or looping on errors/session switches.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { chatLines } from "../../lib/turns";
import type { Item, ItemsPage } from "../../lib/types";

const calls: { path: string; signal?: AbortSignal; resolve: (page: ItemsPage) => void; reject: (err: unknown) => void }[] = [];

vi.mock("../../lib/api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../lib/api")>()),
  api: vi.fn((path: string, options?: { signal?: AbortSignal }) => new Promise<ItemsPage>((resolve, reject) => {
    calls.push({ path, signal: options?.signal, resolve, reject });
  })),
}));

vi.mock("../../lib/store", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../lib/store")>()),
  getState: () => ({ conn: "online", machines: [], sessions: [] }),
  listenSession: () => () => {},
  markConversationDeleted: () => {},
  send: () => {},
}));

vi.mock("../../lib/early-reads", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../lib/early-reads")>()),
  noteItemsRead: () => {},
  takeEarlyItems: () => undefined,
}));

const { useTranscript, resetStalePullsForTests } = await import("./useTranscript");
const { discardMemoryPage } = await import("../../lib/feed-cache");

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const T0 = Date.parse("2026-12-15T15:00:00Z");
const at = (seconds: number) => new Date(T0 + seconds * 1000).toISOString();
const user = (seq: number, text: string, extra: Partial<Item> = {}): Item => ({
  id: `u${seq}#0`,
  seq,
  role: "user",
  kind: "text",
  text,
  ts: at(seq * 10),
  ...extra,
});
const reply = (seq: number, text: string, extra: Partial<Item> = {}): Item => ({
  id: `a${seq}#0`,
  seq,
  role: "assistant",
  kind: "text",
  text,
  ts: at(seq * 10),
  ...extra,
});
const tool = (seq: number, id: string): Item => ({
  id: `t${seq}#0`,
  seq,
  role: "assistant",
  kind: "tool_use",
  tool_use_id: id,
  tool_name: "Bash",
  tool_input: { command: `step ${seq}` },
  ts: at(seq * 10),
});
const res = (seq: number, id: string): Item => ({
  id: `r${seq}#0`,
  seq,
  role: "user",
  kind: "tool_result",
  tool_use_id: id,
  text: "ok",
  ts: at(seq * 10),
});

let host: HTMLDivElement;
let root: Root;
let shown: ReturnType<typeof useTranscript>;

function Probe({ mid = "m1", sid = "s1" }: { mid?: string; sid?: string }) {
  shown = useTranscript(mid, sid, { assistant: true });
  return null;
}

async function flushMicrotasks() {
  for (let i = 0; i < 4; i++) {
    await act(async () => {
      await Promise.resolve();
    });
  }
}

async function answerCall(match: string, page: ItemsPage) {
  const idx = calls.findIndex((c) => c.path.includes(match));
  if (idx < 0) throw new Error(`no pending call matching ${match}; have: ${calls.map((c) => c.path).join(", ")}`);
  const [call] = calls.splice(idx, 1);
  call.resolve(page);
  await flushMicrotasks();
}

beforeEach(() => {
  calls.length = 0;
  resetStalePullsForTests();
  discardMemoryPage(null, "m1", "s1");
  discardMemoryPage(null, "m1", "s2");
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(() => {
  act(() => root.unmount());
  host.remove();
  calls.length = 0;
});

describe("useTranscript boundary fold recovery on history reload (#32887)", () => {
  it("recovers prior user-facing replies hidden inside pre-interjection and spanning folds on cold reload", async () => {
    const guide1 = "第一步：打开 https://console.example.com/setup 完成授权";
    const guide2 = "第二步：执行 verify 并核对 https://docs.example.com/check";
    const foldBeforeInterjection: Item = {
      id: "fold:t2#0",
      seq: 2,
      role: "assistant",
      kind: "fold",
      ts: at(20),
      fold: { items: 5, tools: 2, thoughts: 0, until: at(60), through_seq: 6, through_id: "r6#0" },
    };
    const spanningFold: Item = {
      id: "fold:t8#0",
      seq: 8,
      role: "assistant",
      kind: "fold",
      ts: at(80),
      fold: { items: 8, tools: 3, thoughts: 0, until: at(150), through_seq: 15, through_id: "r15#0" },
    };

    act(() => root.render(<Probe />));
    await answerCall("turns=2", {
      history: "h1",
      to_seq: 16,
      has_more: false,
      items: [
        user(1, "给我操作步骤"),
        foldBeforeInterjection,
        user(7, "下一步怎么验证？", { queued: true }),
        spanningFold,
        user(12, "再帮我顺便查日志", { queued: true }),
        reply(16, "日志检查完成。"),
      ],
    });

    // Both the pre-interjection fold (2..6) and the spanning fold (8..15) should be recovered silently.
    await answerCall("from_seq=2&through_seq=6", {
      history: "h1",
      more: false,
      items: [tool(2, "c1"), res(3, "c1"), reply(4, guide1, { narration: true }), tool(5, "c2"), res(6, "c2")],
    });
    await answerCall("from_seq=8&through_seq=15", {
      history: "h1",
      more: false,
      items: [
        tool(8, "c3"),
        res(9, "c3"),
        reply(10, guide2, { narration: true }),
        user(12, "再帮我顺便查日志", { queued: true }),
        tool(13, "c4"),
        res(14, "c4"),
        tool(15, "c5"),
      ],
    });

    const segs = chatLines(shown.items).flatMap((l) => (l.kind === "segment" ? [l.seg] : []));
    expect(segs).toHaveLength(3);
    expect(segs[0].answer?.text).toBe(guide1);
    expect(segs[1].answer?.text).toBe(guide2);
    expect(segs[2].answer?.text).toBe("日志检查完成。");
    expect(calls).toHaveLength(0);
  });

  it("does not trigger extra requests on a normal single-turn folded page or loop when a recovery fetch fails", async () => {
    const singleTurnFold: Item = {
      id: "fold:t2#0",
      seq: 2,
      role: "assistant",
      kind: "fold",
      ts: at(20),
      fold: { items: 5, tools: 2, thoughts: 0, until: at(60), through_seq: 6, through_id: "r6#0" },
    };
    act(() => root.render(<Probe sid="s1" />));
    await answerCall("turns=2", {
      history: "h1",
      to_seq: 7,
      has_more: false,
      items: [user(1, "修复单测"), singleTurnFold, reply(7, "修好了。")],
    });
    expect(calls).toHaveLength(0);

    // Switch to another session whose spanning fold fails to load: must only attempt once and never leak across switch.
    act(() => root.render(<Probe sid="s2" />));
    const failingSpanning: Item = {
      id: "fold:t2#0",
      seq: 2,
      role: "assistant",
      kind: "fold",
      ts: at(20),
      fold: { items: 6, tools: 2, thoughts: 0, until: at(90), through_seq: 9, through_id: "r9#0" },
    };
    await answerCall("/s2/items?", {
      history: "h2",
      to_seq: 10,
      has_more: false,
      items: [user(1, "第一问"), failingSpanning, user(5, "插话", { queued: true }), reply(10, "结束")],
    });
    expect(calls.filter((c) => c.path.includes("from_seq=2&through_seq=9"))).toHaveLength(1);
    calls.shift()!.reject(new Error("network down"));
    await flushMicrotasks();
    // Must not spin/retry in a loop after failing once.
    expect(calls).toHaveLength(0);
  });

  it("aborts an in-flight recovery when the session changes", async () => {
    const spanning: Item = {
      id: "fold:t2#0",
      seq: 2,
      role: "assistant",
      kind: "fold",
      fold: { items: 4, tools: 1, thoughts: 0, through_seq: 6, through_id: "r6#0" },
    };
    act(() => root.render(<Probe sid="s1" />));
    await answerCall("turns=2", {
      history: "h1",
      to_seq: 7,
      has_more: false,
      items: [user(1, "First question"), spanning, user(5, "Follow-up", { queued: true }), reply(7, "Done")],
    });
    const recovery = calls.find((c) => c.path.includes("from_seq=2&through_seq=6"));
    expect(recovery).toBeDefined();

    act(() => root.render(<Probe sid="s2" />));
    expect(recovery?.signal?.aborted).toBe(true);
    await answerCall("/s2/items?", { history: "h2", to_seq: 0, has_more: false, items: [] });
  });

  it("caps recovery reads and never retries duplicate folds or empty responses", async () => {
    const folded: Item[] = [];
    for (let n = 0; n < 10; n++) {
      const base = n * 10;
      const fold: Item = {
        id: `fold:t${base + 2}#0`,
        seq: base + 2,
        role: "assistant",
        kind: "fold",
        fold: { items: 1, tools: 0, thoughts: 0, through_seq: base + 4, through_id: `a${base + 4}#0` },
      };
      folded.push(user(base + 1, `Question ${n}`), fold, fold, user(base + 5, `Follow-up ${n}`, { queued: true }));
    }
    const page: ItemsPage = { history: "h1", to_seq: 100, has_more: false, items: [...folded, reply(100, "Done")] };
    act(() => root.render(<Probe sid="s1" />));
    await answerCall("turns=2", page);

    const recoveries = calls.filter((c) => c.path.includes("from_seq="));
    expect(recoveries).toHaveLength(8);
    expect(new Set(recoveries.map((c) => c.path)).size).toBe(8);
    for (const call of recoveries) {
      calls.splice(calls.indexOf(call), 1);
      call.resolve({ history: "h1", more: false, items: [] });
      await flushMicrotasks();
    }
    expect(calls.filter((c) => c.path.includes("from_seq="))).toHaveLength(0);

    let refresh: Promise<void> | void;
    act(() => {
      refresh = shown.refresh!();
    });
    await answerCall("turns=2", page);
    await act(async () => refresh);
    expect(calls.filter((c) => c.path.includes("from_seq="))).toHaveLength(0);
  });
});

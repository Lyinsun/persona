/// <reference types="node" />
// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeAll, beforeEach, describe, expect, it } from "vitest";
import { initI18n } from "../../i18n";
import { assistantEntries } from "../../lib/assistant-entries";
import { hubNeedsYou, triage } from "../../lib/todo-triage";
import { reset as resetStore, putTodo } from "../../lib/store";
import { outsideExecutingLabel, todoStatusLabel, waitsForOwner, type Todo } from "../../lib/todos";
import { filterTaskSummaries } from "../../features/tasks/cache";
import { AssistantTrayContents } from "./AssistantTrayContents";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

function makeOutsideExecutingTodo(overrides: Partial<Todo> = {}): Todo {
  return {
    id: "todo_od_oral_1",
    title: "Publish the nightly build?",
    created_at: "2026-12-12T10:00:00Z",
    updated_at: "2026-12-12T10:05:00Z",
    done_at: null,
    outside_executing: true,
    outside_option: "Hold",
    waiting_kind: "external",
    waiting_on: "已拍板·执行中（Hold）",
    view: {
      phase: "working",
      section: "working",
      reason: "agent_running",
      line: { key: "outside_decided_executing", args: { option: "Hold" } },
    },
    ...overrides,
  };
}

describe("outside_executing decided-executing state", () => {
  let host: HTMLDivElement;
  let root: Root;

  beforeAll(async () => {
    await initI18n("zh-Hans");
  });

  beforeEach(() => {
    resetStore();
    host = document.createElement("div");
    document.body.appendChild(host);
    root = createRoot(host);
  });

  afterEach(async () => {
    await act(async () => {
      root.unmount();
    });
    host.remove();
    resetStore();
  });

  it("routes outside_executing to-dos into In progress and never into Needs you", () => {
    const todo = makeOutsideExecutingTodo();
    expect(waitsForOwner(todo)).toBe(false);
    expect(hubNeedsYou(todo, () => false)).toBe(false);
    expect(triage(todo, undefined, Date.parse("2026-12-12T10:06:00Z")).section).toBe("working");
    expect(outsideExecutingLabel(todo)).toBe("已拍板·执行中（Hold）");
    expect(todoStatusLabel(todo, "not_started")).toBe("已拍板·执行中（Hold）");

    const entries = assistantEntries({
      conversation: "conv-main",
      main: "conv-main",
      todos: [todo],
      sessions: [],
      interactions: [],
      plans: {},
      feed: [],
      now: Date.parse("2026-12-12T10:06:00Z"),
    });
    expect(entries.needsYou).toHaveLength(0);
    expect(entries.running.map((item) => item.key)).toContain("task:todo_od_oral_1");

    const filteredNeedsYou = filterTaskSummaries([
      {
        id: "todo_od_oral_1" as never,
        manager: "assistant" as never,
        title: "Publish the nightly build?" as never,
        phase: "working",
        updated_at: "2026-12-12T10:05:00Z",
        outside_executing: true,
        outside_option: "Hold",
        waiting_on: "已拍板·执行中（Hold）",
      },
    ], "needs_you", "");
    expect(filteredNeedsYou).toHaveLength(0);
  });

  it("renders 已拍板·执行中（Hold） in AssistantTrayContents running tray", async () => {
    const todo = makeOutsideExecutingTodo();
    putTodo(todo, true);
    const entries = assistantEntries({
      conversation: "conv-main",
      main: "conv-main",
      todos: [todo],
      sessions: [],
      interactions: [],
      plans: {},
      feed: [],
      now: Date.parse("2026-12-12T10:06:00Z"),
    });

    await act(async () => {
      root.render(
        <AssistantTrayContents
          tray="running"
          id="tray-running"
          label="进行中"
          count={entries.running.length}
          entries={entries}
          conversation="conv-main"
          close={() => {}}
          openTodos={() => {}}
          waiting={entries.needsYou}
          directWaiting={false}
          needsCount={0}
          ownAsks={[]}
          openRows={new Set()}
          toggleRow={() => {}}
          openOwn={() => {}}
          showShelved={false}
          toggleShelved={() => {}}
        />,
      );
    });
    await act(async () => {
      await Promise.resolve();
    });

    expect(host.textContent).toContain("Publish the nightly build?");
    expect(host.textContent).toContain("已拍板·执行中（Hold）");
  });
});

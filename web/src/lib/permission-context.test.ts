import { describe, expect, it } from "vitest";
import { permissionContext, permissionExcerpt, stripPermissionProtocol } from "./permission-context";
import type { Interaction, Item } from "./types";

function item(partial: Partial<Item> & Pick<Item, "id" | "role" | "kind">): Item {
  return { seq: 0, ...partial } as Item;
}

const permission = (over: Partial<Interaction> = {}): Interaction => ({
  id: "ix_1", machine_id: "m", session_id: "s", kind: "permission", tool_name: "Bash",
  tool_use_id: "call_1", created_at: "2026-12-10T03:00:00Z", ...over,
});

describe("permissionContext", () => {
  it("drops a truncated protocol tag while preserving preceding text", () => {
    expect(stripPermissionProtocol("Please help <persona-")).toBe("Please help");
    expect(stripPermissionProtocol("<persona-approval-res")).toBe("");
  });

  it("strips nested same-name and self-closing persona protocol tags cleanly", () => {
    expect(
      stripPermissionProtocol(
        "前文<persona-context>第一层<persona-context>第二层</persona-context>第三层</persona-context>后文",
      ),
    ).toBe("前文后文");
    expect(
      stripPermissionProtocol('A<persona-meta k="1"/><persona-context><persona-inner>x</persona-inner></persona-context>B'),
    ).toBe("AB");
  });

  it("skips approval callbacks and cleans mixed user and assistant text", () => {
    const items: Item[] = [
      item({ id: "u1", role: "user", kind: "text", text: '<persona-context kind="context">private</persona-context>\nFind the report' }),
      item({ id: "u2", role: "user", kind: "text", text: '<persona-approval-result>{"status":"approved"}</persona-approval-result>' }),
      item({ id: "u3", role: "user", kind: "text", text: '<persona-approval-result>{"status":"approved"}</persona-approval-result>' }),
      item({ id: "a1", role: "assistant", kind: "text", text: '<persona-other>private</persona-other>Read the report' }),
      item({ id: "a2", role: "assistant", kind: "text", text: '<persona-approval-result>{"status":' }),
      item({ id: "t1", role: "assistant", kind: "tool_use", tool_use_id: "call_1" }),
    ];
    expect(permissionContext(permission(), items)).toEqual({
      request: { id: "u1", text: "Find the report" },
      rationale: { id: "a1", text: "Read the report" }, sourceItemId: "a1",
    });
  });

  it("returns no context for consecutive internal and truncated messages", () => {
    const items: Item[] = [
      item({ id: "u1", role: "user", kind: "text", text: '<persona-approval-result>{}</persona-approval-result>' }),
      item({ id: "u2", role: "user", kind: "text", text: '<persona-approval-result>{"status":' }),
      item({ id: "t1", role: "assistant", kind: "tool_use", tool_use_id: "call_1" }),
    ];
    expect(permissionContext(permission(), items)).toEqual({});
  });
  it("returns the assistant explanation right before the call and the owner request", () => {
    const items: Item[] = [
      item({ id: "u1", role: "user", kind: "text", text: "帮我查一下重启明细", ts: "2026-12-10T02:58:00Z" }),
      item({ id: "a1", role: "assistant", kind: "text", text: "先定位重启明细表并读记录。", ts: "2026-12-10T02:59:00Z" }),
      item({ id: "t1", role: "assistant", kind: "tool_use", tool_use_id: "call_1", tool_name: "Bash", tool_input: { command: "ol routes" }, ts: "2026-12-10T03:00:00Z" }),
    ];
    const ctx = permissionContext(permission(), items);
    expect(ctx.rationale?.id).toBe("a1");
    expect(ctx.rationale?.text).toBe("先定位重启明细表并读记录。");
    expect(ctx.request?.id).toBe("u1");
    expect(ctx.sourceItemId).toBe("a1");
  });

  it("skips tool-result user items when finding the request", () => {
    const items: Item[] = [
      item({ id: "u1", role: "user", kind: "text", text: "继续", ts: "2026-12-10T02:57:00Z" }),
      item({ id: "tr1", role: "user", kind: "tool_result", tool_use_id: "call_0", text: "result", ts: "2026-12-10T02:58:00Z" }),
      item({ id: "a1", role: "assistant", kind: "text", text: "下一步读路由。", ts: "2026-12-10T02:59:00Z" }),
      item({ id: "t1", role: "assistant", kind: "tool_use", tool_use_id: "call_1", ts: "2026-12-10T03:00:00Z" }),
    ];
    const ctx = permissionContext(permission(), items);
    expect(ctx.request?.id).toBe("u1");
  });

  it("ignores withdrawn assistant messages", () => {
    const items: Item[] = [
      item({ id: "a1", role: "assistant", kind: "text", text: "撤回的话", withdrawn: true }),
      item({ id: "t1", role: "assistant", kind: "tool_use", tool_use_id: "call_1" }),
    ];
    expect(permissionContext(permission(), items).rationale).toBeUndefined();
  });

  it("matches an id-less card by normalized command and picks the latest before the card", () => {
    const ix = permission({ tool_use_id: undefined, tool_input: { command: "ol routes" } });
    const items: Item[] = [
      item({ id: "a0", role: "assistant", kind: "text", text: "早先一次", ts: "2026-12-10T01:00:00Z" }),
      item({ id: "t0", role: "assistant", kind: "tool_use", tool_use_id: "call_old", tool_input: { command: "ol routes" }, ts: "2026-12-10T01:01:00Z" }),
      item({ id: "a1", role: "assistant", kind: "text", text: "最近一次的理由", ts: "2026-12-10T02:59:00Z" }),
      item({ id: "t1", role: "assistant", kind: "tool_use", tool_use_id: "call_new", tool_input: { command: "ol routes" }, ts: "2026-12-10T03:00:00Z" }),
    ];
    const ctx = permissionContext(ix, items);
    expect(ctx.rationale?.id).toBe("a1");
  });

  it("does not return context for non-permission cards or empty transcripts", () => {
    expect(permissionContext({ ...permission(), kind: "question" }, [])).toEqual({});
    expect(permissionContext(permission(), [])).toEqual({});
  });

  it("falls back to the last assistant text for an uncorrelated card", () => {
    const ix = permission({ tool_use_id: "call_missing", created_at: "2026-12-10T03:00:00Z" });
    const items: Item[] = [
      item({ id: "a1", role: "assistant", kind: "text", text: "没有对应调用的理由", ts: "2026-12-10T02:59:00Z" }),
    ];
    const ctx = permissionContext(ix, items);
    expect(ctx.rationale?.id).toBe("a1");
  });

  it("bounds long messages to an excerpt instead of carrying the whole text", () => {
    const long = "理由".repeat(300);
    const items: Item[] = [
      item({ id: "a1", role: "assistant", kind: "text", text: long }),
      item({ id: "t1", role: "assistant", kind: "tool_use", tool_use_id: "call_1" }),
    ];
    const ctx = permissionContext(permission(), items);
    expect(ctx.rationale?.text.length).toBeLessThanOrEqual(240);
    expect(ctx.rationale?.text.endsWith("…")).toBe(true);
  });

  it("does not use a newer text as fallback when the card predates it", () => {
    const ix = permission({ tool_use_id: "call_missing", created_at: "2026-12-10T03:00:00Z" });
    const items: Item[] = [
      item({ id: "a1", role: "assistant", kind: "text", text: "卡之后才说的话", ts: "2026-12-10T04:00:00Z" }),
    ];
    expect(permissionContext(ix, items).rationale).toBeUndefined();
  });
});

describe("permissionExcerpt", () => {
  it("flattens whitespace and markdown emphasis and truncates", () => {
    expect(permissionExcerpt("**加粗**  多行\n文本", 100)).toBe("加粗 多行 文本");
    expect(permissionExcerpt("a".repeat(300), 240)).toHaveLength(240);
  });
});

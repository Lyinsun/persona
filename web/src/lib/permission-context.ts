// The conversational background behind a permission card: the assistant's own
// explanation immediately before the call (the "why"), and the owner request
// that opened the turn. The card is often shown detached from the transcript
// (the To decide dock, a needs-you row), so it has to carry a short excerpt and
// a stable message id to land on. Correlation follows the same rules as
// decision-details.ts and approval-wait.ts: the runtime's tool_use id first,
// then the normalized command.
import { commandFromToolInput } from "./approval-wait";
import type { Interaction, Item } from "./types";

export interface PermissionSourceText {
  id: string;
  text: string;
}

export interface PermissionContext {
  /** The assistant message that explains the call, nearest before it. */
  rationale?: PermissionSourceText;
  /** The owner message that requested the work. */
  request?: PermissionSourceText;
  /** The message a jump should land on (the rationale when present). */
  sourceItemId?: string;
}

/** Items scanned backwards from the call: a long turn still keeps the search bounded. */
const WINDOW = 400;

function isVisibleText(item: Item | undefined): item is Item & { text: string } {
  return Boolean(item && item.kind === "text" && item.role && item.text?.trim() && !item.withdrawn);
}

export function stripPermissionProtocol(text: string): string {
  const open = /<persona-[\w-]*(?=[\s/>]|$)/gi;
  let result = "";
  let from = 0;
  for (let match = open.exec(text); match; match = open.exec(text)) {
    result += text.slice(from, match.index);
    const end = text.indexOf(">", open.lastIndex);
    if (end < 0) return result.trim();
    if (text[end - 1] === "/") {
      from = end + 1;
    } else {
      const tagName = match[0].slice(1);
      const token = new RegExp(`<(\\/)?${tagName}(?=[\\s/>]|$)`, "gi");
      token.lastIndex = end + 1;
      let depth = 1;
      let nextFrom = -1;
      for (let t = token.exec(text); t; t = token.exec(text)) {
        const tEnd = text.indexOf(">", token.lastIndex);
        if (tEnd < 0) return result.trim();
        if (t[1]) {
          depth -= 1;
          if (depth === 0) {
            nextFrom = tEnd + 1;
            break;
          }
        } else if (text[tEnd - 1] !== "/") {
          depth += 1;
        }
        token.lastIndex = tEnd + 1;
      }
      if (nextFrom < 0) return result.trim();
      from = nextFrom;
    }
    open.lastIndex = from;
  }
  return (result + text.slice(from)).trim();
}

/** Normalize for excerpt display and matching: collapse whitespace, drop markdown emphasis. */
export function permissionExcerpt(text: string, max = 240): string {
  const flat = text.replace(/\*\*|__|`/g, "").replace(/\s+/g, " ").trim();
  return flat.length > max ? `${flat.slice(0, max - 1)}…` : flat;
}

/** Locate the transcript call that raised the card. ID cards match exactly; command-only cards pick the latest
 *  matching call at or before the card, then the latest overall, mirroring resolveAwaitingCall's deterministic rule. */
function findCallIndex(ix: Interaction, items: readonly Item[]): number {
  const lo = Math.max(0, items.length - WINDOW);
  if (ix.tool_use_id) {
    for (let i = items.length - 1; i >= lo; i--) {
      if (items[i]!.kind === "tool_use" && items[i]!.tool_use_id === ix.tool_use_id) return i;
    }
    return -1;
  }
  const command = commandFromToolInput(ix.tool_input ?? {});
  if (!command) return -1;
  const matches: number[] = [];
  for (let i = items.length - 1; i >= lo; i--) {
    const item = items[i]!;
    if (item.kind === "tool_use" && commandFromToolInput(item.tool_input ?? {}) === command) matches.push(i);
  }
  if (matches.length === 0) return -1;
  const cardAt = Date.parse(ix.created_at ?? "") || 0;
  if (cardAt) {
    const atOrBefore = matches.filter((i) => (Date.parse(items[i]!.ts ?? "") || 0) <= cardAt);
    if (atOrBefore.length) return atOrBefore[0]!; // matches are reverse order, [0] is the latest
  }
  return matches[0]!;
}

/** Extract the motivating messages around a permission card. Returns an empty object when the transcript does not
 *  contain the call or any usable text (older hubs, folded summaries, other machines). */
export function permissionContext(ix: Interaction, items: readonly Item[]): PermissionContext {
  if (ix.kind !== "permission" || items.length === 0) return {};
  const call = findCallIndex(ix, items);
  // A call we cannot pin: fall back to the last assistant explanation before the card's creation time within the
  // window, so id-less/non-command cards still gain context in the common single-turn case.
  let rationaleIndex = -1;
  let requestIndex = -1;
  const scanFrom = call >= 0 ? call - 1 : items.length - 1;
  for (let i = scanFrom; i >= Math.max(0, items.length - WINDOW); i--) {
    const item = items[i]!;
    if (!isVisibleText(item) || !stripPermissionProtocol(item.text)) continue;
    if (rationaleIndex < 0 && item.role === "assistant") rationaleIndex = i;
    if (requestIndex < 0 && item.role === "user" && !item.tool_use_id) {
      requestIndex = i;
    }
    if (rationaleIndex >= 0 && requestIndex >= 0) break;
  }
  // Without a pinned call, only trust a rationale that predates the card; otherwise the last text may belong to a later turn.
  if (call < 0 && rationaleIndex >= 0) {
    const cardAt = Date.parse(ix.created_at ?? "") || 0;
    const at = Date.parse(items[rationaleIndex]!.ts ?? "") || 0;
    if (cardAt && at > cardAt) rationaleIndex = -1;
  }
  const out: PermissionContext = {};
  if (rationaleIndex >= 0) {
    const item = items[rationaleIndex]!;
    // Bounded excerpt, not the whole message: the card is a short background cue, and the jump opens the full one.
    out.rationale = { id: item.id, text: permissionExcerpt(stripPermissionProtocol(item.text!)) };
    out.sourceItemId = item.id;
  }
  if (requestIndex >= 0) {
    const item = items[requestIndex]!;
    out.request = { id: item.id, text: permissionExcerpt(stripPermissionProtocol(item.text!)) };
    out.sourceItemId ??= item.id;
  }
  return out;
}

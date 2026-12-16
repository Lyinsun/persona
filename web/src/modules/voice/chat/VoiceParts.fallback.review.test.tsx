// @vitest-environment jsdom
// Review of #33495 (adversarial): an answered outbound call whose conversation page cannot start voice must still fall
// back to walkie-talkie within fallbackAfterMs. Copy into web/src/modules/voice/chat/ and run:
//   node node_modules/vitest/vitest.mjs run src/modules/voice/chat/VoiceParts.fallback.review.test.tsx
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Session } from "../../../lib/types";
import type { VoiceProbe } from "../support";
import { requestVoiceCall } from "../../../lib/voice-request";
import { useVoiceEntry } from "./VoiceParts";

const probe: VoiceProbe = { extensions: [], info: { kind: "info", info: { protocol: 2, features: ["target", "runs", "call"], setup: [] } } };
vi.mock("../support", async (orig) => ({ ...(await orig<typeof import("../support")>()), useVoiceProbe: () => probe }));
vi.mock("../elsewhere", () => ({ callsElsewhere: () => [], deviceLabel: () => "phone", endCallElsewhere: async () => {} }));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

function Entry({ session }: { session: Session }) {
  const entry = useVoiceEntry({ mid: session.machine_id, sid: session.session_id, owner: "test", session, items: () => [], label: "Persona" });
  return <>{entry.dialog}</>;
}

let host: HTMLDivElement;
let root: Root;
beforeEach(() => {
  vi.stubGlobal("isSecureContext", true);
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});
afterEach(() => {
  act(() => root.unmount());
  host.remove();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe("review #33495: outbound call fallback", () => {
  it("falls back within 2 s when the conversation page cannot start voice (no voice extension running)", async () => {
    vi.useFakeTimers();
    const session = { machine_id: "server", session_id: "8a1d2c3e-0000-4000-8000-000000000009", assistant: true, title: "Persona" } as Session;
    const outcomes: string[] = [];
    act(() => root.render(<Entry session={session} />));
    act(() =>
      requestVoiceCall(session.machine_id, session.session_id, undefined, {
        callID: "call_review",
        fallbackAfterMs: 2_000,
        onOutcome: (o) => outcomes.push(o),
      }),
    );
    await act(async () => {
      await vi.advanceTimersByTimeAsync(25_000);
    });
    expect(outcomes).toEqual(["fallback"]);
  });
});

// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { initI18n } from "../../i18n";
import { UrgentCallSettingsRows, type UrgentCallSettingsData } from "./UrgentCallSettings";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let host: HTMLDivElement;
let root: Root;

const flush = async (times = 6) => {
  for (let i = 0; i < times; i++) {
    await act(async () => {
      await Promise.resolve();
    });
  }
};

const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });

beforeEach(async () => {
  await initI18n("en");
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(async () => {
  act(() => root.unmount());
  host.remove();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  await initI18n("zh-Hans");
});

describe("UrgentCallSettingsRows", () => {
  it("renders master switch, per-trigger oncall switch, P0 quiet override, and undoable auto-tightening", async () => {
    let settings: UrgentCallSettingsData = {
      enabled: false,
      ring_computers: true,
      daily_cap: 3,
      quiet: null,
      retry_minutes: 3,
      oncall_p0_break_quiet: false,
      triggers: {
        oncall: { enabled: false, push_window_minutes: 3, min_severity: "P1" },
      },
      auto_tightenings: [
        {
          id: "t_rec1",
          rule_id: "oncall",
          change: "severity_p0_only",
          applied_at: "2026-12-16T06:00:00Z",
          previous_min_severity: "P1",
          current_min_severity: "P0",
        },
      ],
    };
    const candidates = [
      { sender_app: "cli_example_oncall", sender_name: "Oncall Bot", chat_id: "oc_oncall", chat_name: "Oncall Notice" },
    ];
    const puts: UrgentCallSettingsData[] = [];
    const undos: unknown[] = [];

    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = typeof input === "string" ? input : input.toString();
        const method = init?.method ?? "GET";
        const body = typeof init?.body === "string" ? JSON.parse(init.body) : undefined;
        if (url.includes("/assistant/urgent-call/undo-tighten") && method === "POST") {
          undos.push(body);
          settings = {
            ...settings,
            triggers: { oncall: { ...(settings.triggers?.oncall ?? { enabled: true }), min_severity: "P1" } },
            auto_tightenings: [],
          };
          return json({ can_write: true, today: 1, settings, oncall_candidates: candidates });
        }
        if (url.includes("/assistant/urgent-call")) {
          if (method === "PUT" && body) {
            settings = body as UrgentCallSettingsData;
            puts.push(settings);
          }
          return json({ can_write: true, today: 1, settings, oncall_candidates: candidates });
        }
        return json({});
      }),
    );

    act(() => root.render(<UrgentCallSettingsRows />));
    await flush();

    // Master switch starts off; triggers are hidden until master is turned on.
    const master = host.querySelector<HTMLButtonElement>('[data-settings-row="notify-urgent-enabled"] [role="switch"]')!;
    expect(master.getAttribute("aria-checked")).toBe("false");
    expect(host.querySelector('[data-settings-row="notify-urgent-trigger-oncall"]')).toBeNull();

    // Turn master on -> reveals oncall trigger, daily cap, quiet hours, and auto-tighten undo.
    await act(async () => master.click());
    await flush();
    expect(master.getAttribute("aria-checked")).toBe("true");
    expect(puts.at(-1)?.enabled).toBe(true);

    const oncallSwitch = host.querySelector<HTMLButtonElement>(
      '[data-settings-row="notify-urgent-trigger-oncall"] [role="switch"]',
    )!;
    expect(oncallSwitch.getAttribute("aria-checked")).toBe("false");

    // Turn oncall trigger on -> shows empty-source notice and pre-populated candidate bot checkbox.
    await act(async () => oncallSwitch.click());
    await flush();
    expect(host.querySelector('[data-testid="urgent-oncall-sources-empty"]')).not.toBeNull();
    const candBox = host.querySelector<HTMLInputElement>('[data-testid="urgent-oncall-source-cli_example_oncall"]')!;
    expect(candBox).not.toBeNull();
    await act(async () => candBox.click());
    await flush();
    expect(puts.at(-1)?.triggers?.oncall?.trusted_senders).toEqual(["cli_example_oncall"]);
    expect(host.querySelector('[data-testid="urgent-oncall-sources-empty"]')).toBeNull();

    const p0QuietSwitch = host.querySelector<HTMLButtonElement>(
      '[data-settings-row="notify-urgent-oncall-p0-quiet"] [role="switch"]',
    )!;
    expect(p0QuietSwitch.getAttribute("aria-checked")).toBe("false");

    await act(async () => p0QuietSwitch.click());
    await flush();
    expect(puts.at(-1)?.oncall_p0_break_quiet).toBe(true);

    // Undo auto-tightening button calls undo-tighten endpoint with the exact record id and removes the notice.
    const undoBtn = host.querySelector<HTMLButtonElement>('[data-testid="urgent-undo-tighten-t_rec1"]')!;
    expect(undoBtn).not.toBeNull();
    await act(async () => undoBtn.click());
    await flush();
    expect(undos).toEqual([{ id: "t_rec1", rule_id: "oncall" }]);
    expect(host.querySelector('[data-testid="urgent-undo-tighten-t_rec1"]')).toBeNull();
  });
});

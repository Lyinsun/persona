import { afterEach, describe, expect, it, vi } from "vitest";
import { safeExtensionOpenURL } from "./extension-ui-read";

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("safeExtensionOpenURL", () => {
  it("accepts credential-free https URLs regardless of page origin", () => {
    expect(safeExtensionOpenURL("https://hub.example.ts.net/api/v1/lead-workbench/kanban?sig=v1.abc.def")).toBe(
      "https://hub.example.ts.net/api/v1/lead-workbench/kanban?sig=v1.abc.def",
    );
    expect(safeExtensionOpenURL("https://user:pass@hub.example.com/x")).toBeUndefined();
    expect(safeExtensionOpenURL("https://hub.example.ts.net\\evil")).toBeUndefined();
  });

  it("accepts same-origin signed /api/v1/ URLs on http origin and blocks external/unsafe targets", () => {
    const orig = "http://127.0.0.1:18660";
    vi.stubGlobal("location", { origin: orig });

    const signedRel = "/api/v1/lead-workbench/kanban?sig=v1.abc_1.def-2";
    expect(safeExtensionOpenURL(signedRel)).toBe(`${orig}${signedRel}`);
    expect(safeExtensionOpenURL(`${orig}${signedRel}`)).toBe(`${orig}${signedRel}`);

    for (const bad of [
      "http://evil.example.com/api/v1/lead-workbench/kanban?sig=v1.abc.def",
      "http://127.0.0.1:8790/api/v1/lead-workbench/kanban?sig=v1.abc.def",
      "/api/v1/lead-workbench/kanban",
      "/api/v1/lead-workbench/kanban?token=pext_secret",
      "/api/v1/lead-workbench/kanban?sig=v1.abc.def&token=pext_secret",
      "/api/v1/lead-workbench/kanban?sig=v2.abc.def",
      "/api/v1/lead-workbench/kanban?sig=v1.abc.def#frag",
      "/api/v1/auth/tokens?sig=v1.abc.def",
      "/api/v1/admin/devices?sig=v1.abc.def",
      "/api/v1/lead-workbench/../sessions?sig=v1.abc.def",
      "/api/v1/lead-workbench/%2e%2e/sessions?sig=v1.abc.def",
      "//evil.example.com/api/v1/lead-workbench/kanban?sig=v1.abc.def",
      "javascript:alert(1)",
      "data:text/html,<h1>x</h1>",
      "file:///etc/passwd",
    ]) {
      expect(safeExtensionOpenURL(bad), bad).toBeUndefined();
    }
  });

  it("refuses http:// downgrade when page origin is https://", () => {
    vi.stubGlobal("location", { origin: "https://hub.example.ts.net" });
    expect(safeExtensionOpenURL("http://hub.example.ts.net/api/v1/lead-workbench/kanban?sig=v1.abc.def")).toBeUndefined();
    expect(safeExtensionOpenURL("http://127.0.0.1:18660/api/v1/lead-workbench/kanban?sig=v1.abc.def")).toBeUndefined();
    expect(safeExtensionOpenURL("/api/v1/lead-workbench/kanban?sig=v1.abc.def")).toBe(
      "https://hub.example.ts.net/api/v1/lead-workbench/kanban?sig=v1.abc.def",
    );
  });
});

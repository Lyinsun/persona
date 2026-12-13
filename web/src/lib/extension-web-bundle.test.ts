import { afterEach, describe, expect, it, vi } from "vitest";
import * as hub from "./api";
import { ACTION_BYTES_MOST, BUNDLE_PAYLOAD_BYTES_MOST } from "./html-runtime/limits";
import {
  createHubWebBundleClient,
  isWebBundleEnabled,
  formatByteSize,
  highestFindingSeverity,
  summarizeBundleFiles,
  webBundleRoot,
} from "./extension-web-bundle";

afterEach(() => vi.restoreAllMocks());

describe("extension Web bundle fail-closed authorization gate", () => {
  it("summarizes bundle files, upgrade diffs, static scan severities, and Hub paths", () => {
    const summary = summarizeBundleFiles([
      { path: "index.html", sha256: "aaa", bytes: 1000, diff: "modified" },
      { path: "assets/new.png", sha256: "bbb", bytes: 500, diff: "added" },
      { path: "assets/old.png", sha256: "ccc", bytes: 9999, diff: "removed" },
      { path: "style.css", sha256: "ddd", bytes: 250, diff: "unchanged" },
    ]);
    expect(summary).toEqual({ totalFiles: 3, totalBytes: 1750, added: 1, modified: 1, removed: 1 });
    expect(highestFindingSeverity([])).toBeNull();
    expect(highestFindingSeverity([
      { id: "1", code: "A", severity: "info", summary: "info" },
      { id: "2", code: "B", severity: "high", summary: "high" },
      { id: "3", code: "C", severity: "warning", summary: "warn" },
    ])).toBe("high");
    expect(formatByteSize(512)).toBe("512 B");
    expect(formatByteSize(2048)).toBe("2.0 KB");
    expect(formatByteSize(2 * 1024 * 1024)).toBe("2.00 MB");
    expect(webBundleRoot("steam", "mahjong")).toContain("/steam/-/web-bundles/mahjong");
  });
});

describe("extension Web bundle Hub control endpoints", () => {
  const digest = "a".repeat(64);
  const pageRevision = "sample-page-revision";
  const activation = "sample-activation";
  const initial = {
    identity: { extension_id: "fixture-web", page_id: "example", owner: "fixture-owner" },
    entry: "index.html",
    tier: "privileged",
    state: "reviewed_pending_owner",
    activation_id: activation,
    page_revision: pageRevision,
    digest,
    publisher: "unsigned",
    files: [{ path: "index.html", sha256: digest, bytes: 20 }],
    upgrade_diff: [{ path: "index.html", before: "b".repeat(64), after: digest }],
    static_scan_summary: { findings: ["script_element (index.html)"] },
    action_contract: { allowed_actions: ["preview", "reset"], confirm_actions: ["preview"], destructive_actions: ["reset"] },
    backend_artifact_digest: "c".repeat(64),
  };
  const grant = { id: "grant", digest, page_revision: pageRevision, granted_at: "2026-12-04T12:00:00Z" };

  it("reads a large sealed page through the bounded JSON reader, not the action budget", async () => {
    const client = createHubWebBundleClient();
    const script = "x".repeat(1024 * 1024);
    const body = JSON.stringify({ digest, revision: pageRevision, entry: "index.html", html: "", assets: {}, resources: { scripts: { "assets/main.js": script } } });
    const request = vi.spyOn(hub, "apiBlob").mockImplementation(async (_, init) =>
      init!.readBlob!(new Response(body, { headers: { "Content-Type": "application/json; charset=utf-8" } })));
    const payload = await client.loadBundle("fixture-web", "example", { digest });
    expect(payload.resources?.scripts?.["assets/main.js"]).toBe(script);
    expect(body.length).toBeGreaterThan(ACTION_BYTES_MOST);
    request.mockImplementationOnce(async (_, init) => init!.readBlob!(new Response(body, {
      headers: { "Content-Type": "application/json", "Content-Length": String(BUNDLE_PAYLOAD_BYTES_MOST + 1) },
    })));
    await expect(client.loadBundle("fixture-web", "example", { digest })).rejects.toThrow();
  });

  it("accepts the exact encoded limit and refuses one extra streamed byte without a length header", async () => {
    const client = createHubWebBundleClient();
    const body = JSON.stringify({ digest, revision: pageRevision, entry: "index.html", html: "", assets: {} });
    const padded = body.padEnd(BUNDLE_PAYLOAD_BYTES_MOST, " ");
    const read = (text: string) => new Response(text, { headers: { "Content-Type": "application/json" } });
    const request = vi.spyOn(hub, "apiBlob").mockImplementation(async (_, init) => init!.readBlob!(read(padded)));
    await expect(client.loadBundle("fixture-web", "example", { digest })).resolves.toMatchObject({ digest });
    request.mockImplementationOnce(async (_, init) => init!.readBlob!(read(padded + " ")));
    await expect(client.loadBundle("fixture-web", "example", { digest })).rejects.toThrow("exceeds blob limit");
  });

  it("only sends bound owner decisions and projects the current capabilities", async () => {
    const request = vi.spyOn(hub, "api")
      .mockResolvedValueOnce(initial)
      .mockResolvedValueOnce({ ...initial, state: "enabled", grant })
      .mockResolvedValueOnce({ ...initial, revoked: true, page_revision: "revision-after-revoke" });
    const client = createHubWebBundleClient();
    const path = "/extensions/fixture-web/-/web-bundles/example";
    const opts = { digest, revision: pageRevision };

    const status = await client.getStatus("fixture-web", "example");
    expect(status.files[0]).toMatchObject({ diff: "modified", previous_sha256: "b".repeat(64) });
    expect(status.static_findings).toMatchObject([{ summary: "script_element (index.html)" }]);
    expect(status.publisher.verified).toBe(false);
    expect(status.allowed_actions).toEqual(["preview", "reset"]);
    expect(status.confirm_actions).toEqual(["preview"]);
    expect(status.destructive_actions).toEqual(["reset"]);
    expect(isWebBundleEnabled(await client.authorize("fixture-web", "example", opts))).toBe(true);
    const revoked = await client.revoke("fixture-web", "example", opts);
    expect(revoked.revision).toBe("revision-after-revoke");
    expect(revoked.state).toBe("reviewed_pending_owner");
    expect(revoked.revoked).toBe(true);

    const intent = { digest, page_revision: pageRevision };
    expect(request.mock.calls.map(([url, args]) => [url, args?.json])).toEqual([
      [path, undefined],
      [path + "/authorize", intent],
      [path + "/revoke", intent],
    ]);
  });

  it.each(["official_signed", "third_party_signed", "unsigned"])("opens a receipt-free %s grant and projects its source", async (provenance) => {
    vi.spyOn(hub, "api").mockResolvedValueOnce({ ...initial, publisher: "fixture-key", provenance, state: "enabled", grant });
    const status = await createHubWebBundleClient().getStatus("fixture-web", "example");
    expect(status.provenance).toBe(provenance);
    expect(status.publisher.verified).toBe(provenance !== "unsigned");
    expect(status.authorized_at).toBe(grant.granted_at);
    expect(status.grant_id).toBe(grant.id);
    expect(isWebBundleEnabled(status)).toBe(true);
  });

  it.each([{ id: "" }, { granted_at: "" }, { digest: "old" }, { page_revision: "old" }])("rejects malformed or stale grants: %o", async (change) => {
    vi.spyOn(hub, "api").mockResolvedValueOnce({ ...initial, state: "enabled", grant: { ...grant, ...change } });
    await expect(createHubWebBundleClient().getStatus("fixture-web", "example")).rejects.toThrow();
  });

  it("never infers source or active authority from a publisher or stray grant", async () => {
    vi.spyOn(hub, "api").mockResolvedValueOnce({ ...initial, provenance: "unknown", publisher: "official_signed", grant });
    const status = await createHubWebBundleClient().getStatus("fixture-web", "example");
    expect(status.provenance).toBeUndefined();
    expect(status.publisher.verified).toBe(false);
    expect(status.grant_id).toBeUndefined();
    expect(isWebBundleEnabled(status)).toBe(false);
  });
});

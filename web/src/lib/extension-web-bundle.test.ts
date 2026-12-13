// Unit tests for the extension Web bundle 3-state authorization contract and fail-closed gates (#22675).
import { afterEach, describe, expect, it, vi } from "vitest";
import * as hub from "./api";
import {
  canOwnerAuthorize,
  createHubWebBundleClient,
  defaultReviewOption,
  deriveRiskGateState,
  formatByteSize,
  hasValidPassReceipt,
  highestFindingSeverity,
  isDefaultReviewerSelection,
  isInvalidWebBundleReviewerError,
  matchingReceipt,
  reconcileReviewerSelection,
  reviewOptionLauncher,
  serializeReviewerSelection,
  shortDigest,
  summarizeBundleFiles,
  webBundleRoot,
  type WebBundlePageStatus,
  type WebBundleReviewOption,
} from "./extension-web-bundle";

afterEach(() => vi.restoreAllMocks());

function makeStatus(overrides: Partial<WebBundlePageStatus> = {}): WebBundlePageStatus {
  return {
    extension_id: "steam",
    extension_name: "Steam",
    page_id: "mahjong-trainer",
    page_title: "Mahjong Soul Trainer",
    publisher: { verified: true, name: "Persona Extensions" },
    tier: "static",
    entry: "index.html",
    state: "unreviewed",
    digest: "sha256:abcdef1234567890abcdef1234567890",
    revision: "fixture-revision-1",
    allowed_actions: [],
    fallback_ui: "mahjong-declarative",
    files: [
      { path: "index.html", sha256: "1111aaaa", bytes: 4200, diff: "unchanged" },
      { path: "assets/tiles/5m.png", sha256: "2222bbbb", bytes: 2800, diff: "added" },
    ],
    static_findings: [],
    ...overrides,
  };
}

describe("extension Web bundle fail-closed authorization gate", () => {
  it("locks authorization when unreviewed or while a review job is actively running", () => {
    const unreviewed = makeStatus();
    expect(deriveRiskGateState(unreviewed)).toBe("unreviewed");
    expect(canOwnerAuthorize(unreviewed)).toBe(false);
    expect(hasValidPassReceipt(unreviewed)).toBe(false);

    const reviewing = makeStatus({
      review_job: { job_id: "job-1", status: "running", digest: unreviewed.digest, session_id: "sess-1" },
    });
    expect(deriveRiskGateState(reviewing)).toBe("reviewing");
    expect(canOwnerAuthorize(reviewing)).toBe(false);
  });

  it("keeps legacy unreviewed pages blocked and displays their findings", () => {
    const highRisk = makeStatus({
      receipt: {
        receipt_id: "rcpt-high",
        digest: "sha256:abcdef1234567890abcdef1234567890",
        revision: "fixture-revision-1",
        verdict: "HIGH_RISK",
        report: "Found dynamic eval attempting credential harvesting.",
        block_reason: "High-risk obfuscation detected.",
        reviewed_at: "2026-12-04T12:00:00Z",
      },
    });
    expect(deriveRiskGateState(highRisk)).toBe("high_risk_blocked");
    expect(canOwnerAuthorize(highRisk)).toBe(false);

    const incomplete = makeStatus({
      receipt: {
        receipt_id: "rcpt-inc",
        digest: "sha256:abcdef1234567890abcdef1234567890",
        revision: "fixture-revision-1",
        verdict: "INCOMPLETE",
        report: "Review timed out before finishing.",
        reviewed_at: "2026-12-04T12:00:00Z",
      },
    });
    expect(deriveRiskGateState(incomplete)).toBe("incomplete_blocked");
    expect(canOwnerAuthorize(incomplete)).toBe(false);
  });

  it("uses the owner's pending state independently of optional review evidence", () => {
    const pass = makeStatus({
      state: "reviewed_pending_owner",
      receipt: {
        receipt_id: "rcpt-pass",
        digest: "sha256:abcdef1234567890abcdef1234567890",
        revision: "fixture-revision-1",
        verdict: "PASS",
        report: "Pure local Mahjong tile trainer; zero external calls.",
        reviewed_at: "2026-12-04T12:00:00Z",
      },
    });
    expect(deriveRiskGateState(pass)).toBe("reviewed_pending_owner");
    expect(canOwnerAuthorize(pass)).toBe(true);
    expect(hasValidPassReceipt(pass)).toBe(true);

    const upgraded = makeStatus({
      state: "reviewed_pending_owner",
      digest: "sha256:9999999999999999",
      revision: "fixture-revision-2",
      receipt: pass.receipt,
    });
    expect(matchingReceipt(upgraded)).toBeUndefined();
    expect(deriveRiskGateState(upgraded)).toBe("reviewed_pending_owner");
    expect(canOwnerAuthorize(upgraded)).toBe(true);

    const forgedEnabled = makeStatus({ state: "enabled", receipt: pass.receipt });
    expect(deriveRiskGateState(forgedEnabled)).toBe("unreviewed");

    const enabled = makeStatus({ state: "enabled", grant_id: "grant", authorized_at: "2026-12-04T12:05:00Z" });
    expect(deriveRiskGateState(enabled)).toBe("enabled");
  });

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
    expect(shortDigest("sha256:0123456789abcdef0123", 12)).toBe("0123456789ab");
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
    state: "unreviewed",
    activation_id: activation,
    page_revision: pageRevision,
    digest,
    publisher: "unsigned",
    files: [{ path: "index.html", sha256: digest, bytes: 20 }],
    upgrade_diff: [{ path: "index.html", before: "b".repeat(64), after: digest }],
    static_scan_summary: { findings: ["script_element (index.html)"] },
    action_contract: ["preview"],
    backend_artifact_digest: "c".repeat(64),
  };
  const receipt = {
    id: "fixture-receipt", verdict: "PASS", activation_id: activation, digest,
    created_at: "2026-12-04T12:00:00Z",
  };
  const reviewed = {
    ...initial, state: "reviewed_pending_owner", receipt, risk_report: "Checked all files.",
  };

  it("uses the Hub's methods, intent and status shape throughout review, authorization and revocation", async () => {
    const request = vi.spyOn(hub, "api")
      .mockResolvedValueOnce(initial)
      .mockResolvedValueOnce({ ...initial, review_job_id: "fixture-job", review_expires_at: "2026-12-04T12:03:00Z" })
      .mockResolvedValueOnce(reviewed)
      .mockResolvedValueOnce({ ...reviewed, state: "enabled", grant: {
        id: "fixture-grant", receipt_id: receipt.id, digest, page_revision: pageRevision, granted_at: receipt.created_at,
      } })
      .mockResolvedValueOnce({ ...reviewed, page_revision: "revision-after-revoke" });
    const client = createHubWebBundleClient();
    const path = "/extensions/fixture-web/-/web-bundles/example";
    const opts = { digest, revision: pageRevision };

    const status = await client.getStatus("fixture-web", "example");
    expect(status.files[0]).toMatchObject({ diff: "modified", previous_sha256: "b".repeat(64) });
    expect(status.static_findings).toMatchObject([{ summary: "script_element (index.html)" }]);
    expect(status.publisher.verified).toBe(false);
    expect(status.allowed_actions).toEqual(["preview"]);
    expect(status.review_job).toBeUndefined();

    expect(deriveRiskGateState(await client.startReview("fixture-web", "example", opts))).toBe("reviewing");
    const ready = await client.getStatus("fixture-web", "example");
    expect(canOwnerAuthorize(ready)).toBe(true);
    expect(ready.receipt?.report).toBe("Checked all files.");
    expect(deriveRiskGateState(await client.authorize("fixture-web", "example", opts))).toBe("enabled");
    const revoked = await client.revoke("fixture-web", "example", opts);
    expect(revoked.revision).toBe("revision-after-revoke");
    expect(deriveRiskGateState(revoked)).toBe("reviewed_pending_owner");

    const intent = { digest, page_revision: pageRevision };
    expect(request.mock.calls.map(([url, args]) => [url, args?.json])).toEqual([
      [path, undefined],
      [path + "/review", intent],
      [path, undefined],
      [path + "/authorize", intent],
      [path + "/revoke", intent],
    ]);
  });

  it("ignores an old activation's receipt and never runs without a grant", async () => {
    vi.spyOn(hub, "api")
      .mockResolvedValueOnce({ ...reviewed, activation_id: "rolled-back-activation" })
      .mockResolvedValueOnce({ ...reviewed, state: "enabled" });
    const client = createHubWebBundleClient();
    const pending = await client.getStatus("fixture-web", "example");
    expect(pending.receipt).toBeUndefined();
    expect(canOwnerAuthorize(pending)).toBe(true);
    expect(deriveRiskGateState(await client.getStatus("fixture-web", "example"))).toBe("unreviewed");
  });

  const grant = { id: "grant", digest, page_revision: pageRevision, granted_at: receipt.created_at };

  it.each(["official_signed", "third_party_signed", "unsigned"])("opens a receipt-free %s grant and projects its source", async (provenance) => {
    vi.spyOn(hub, "api").mockResolvedValueOnce({ ...initial, publisher: "fixture-key", provenance, state: "enabled", grant });
    const status = await createHubWebBundleClient().getStatus("fixture-web", "example");
    expect(status.provenance).toBe(provenance);
    expect(status.publisher.verified).toBe(provenance !== "unsigned");
    expect(status.receipt).toBeUndefined();
    expect(status.authorized_at).toBe(grant.granted_at);
    expect(status.grant_id).toBe(grant.id);
    expect(deriveRiskGateState(status)).toBe("enabled");
  });

  it.each([{ id: "" }, { granted_at: "" }, { digest: "old" }, { page_revision: "old" }])("rejects malformed or stale grants: %o", async (change) => {
    vi.spyOn(hub, "api").mockResolvedValueOnce({ ...reviewed, state: "enabled", grant: { ...grant, ...change } });
    const status = await createHubWebBundleClient().getStatus("fixture-web", "example");
    expect(status.grant_id).toBeUndefined();
    expect(deriveRiskGateState(status)).not.toBe("enabled");
  });

  it("never infers source or active authority from a publisher, receipt or stray grant", async () => {
    vi.spyOn(hub, "api").mockResolvedValueOnce({ ...reviewed, provenance: "unknown", publisher: "official_signed", grant,
      receipt: { ...receipt, verdict: "HIGH_RISK" } });
    const status = await createHubWebBundleClient().getStatus("fixture-web", "example");
    expect(status.provenance).toBeUndefined();
    expect(status.publisher.verified).toBe(false);
    expect(status.grant_id).toBeUndefined();
    expect(canOwnerAuthorize(status)).toBe(true);
  });

  it("parses review_options metadata, reconciles by provider, and serializes strict reviewer payloads without unknown fields", async () => {
    const request = vi.spyOn(hub, "api")
      .mockResolvedValueOnce({
        ...initial,
        review_options: [
          {
            provider: "launcher.fixture-api",
            model: "gpt-5",
            effort: "",
            label: "OpenAI API",
            agent: "codex",
            direct: true,
            models: [
              { id: "gpt-5", name: "GPT-5", efforts: ["none", "low", "high", "low"], default_effort: "low", default: true },
              { id: "gpt-5-fast", name: "GPT-5 Fast", no_effort: true },
              { id: "gpt-5", name: "Duplicate Model" },
              { id: "" },
            ],
          },
          {
            provider: "launcher.codex",
            model: "codex-mini",
            effort: "high",
            label: "Codex Local",
            agent: "codex",
            machine_id: "mac-mini-1",
            default: true,
            models: [
              { id: "codex-mini", name: "Codex Mini", efforts: ["low", "high"], default_effort: "high", default: true },
            ],
          },
          { provider: "anthropic", model: "claude-sonnet", label: "Claude API", direct: true, default: true },
          { provider: "launcher.codex", model: "other-model", label: "Duplicate Provider" },
          { provider: "", label: "Broken" },
          { provider: "missing-label" },
        ],
      })
      .mockResolvedValueOnce({ ...initial, review_job_id: "job-with-reviewer" })
      .mockResolvedValueOnce({ ...initial, review_job_id: "job-minimal-reviewer" })
      .mockResolvedValueOnce({ ...initial, review_options: [] });

    const client = createHubWebBundleClient();
    const status = await client.getStatus("fixture-web", "example");
    expect(status.review_options).toEqual([
      {
        provider: "launcher.fixture-api",
        model: "gpt-5",
        label: "OpenAI API",
        agent: "codex",
        direct: true,
        models: [
          { id: "gpt-5", name: "GPT-5", efforts: ["none", "low", "high"], default_effort: "low", default: true },
          { id: "gpt-5-fast", name: "GPT-5 Fast", no_effort: true },
        ],
      },
      {
        provider: "launcher.codex",
        model: "codex-mini",
        effort: "high",
        label: "Codex Local",
        agent: "codex",
        machine_id: "mac-mini-1",
        default: true,
        models: [
          { id: "codex-mini", name: "Codex Mini", efforts: ["low", "high"], default_effort: "high", default: true },
        ],
      },
      { provider: "anthropic", model: "claude-sonnet", label: "Claude API", direct: true },
    ]);

    // Local launcher extraction strips `launcher.` only for non-direct options with `machine_id`
    expect(reviewOptionLauncher(status.review_options![0])).toBeUndefined();
    expect(reviewOptionLauncher(status.review_options![1])).toBe("codex");
    expect(reviewOptionLauncher(status.review_options![2])).toBeUndefined();

    // Default resolution and provider-level reconciliation across polls
    expect(defaultReviewOption(status.review_options)?.provider).toBe("launcher.codex");
    expect(defaultReviewOption([
      { provider: "openai", label: "OpenAI" },
      { provider: "anthropic", label: "Anthropic" },
    ])?.provider).toBe("openai");
    expect(defaultReviewOption([])).toBeUndefined();

    const chosen: WebBundleReviewOption = status.review_options![0];
    expect(reconcileReviewerSelection(status.review_options, chosen)).toEqual({
      provider: "launcher.fixture-api",
      model: "gpt-5",
    });
    // Explicit model/effort override under an offered provider survives status polls
    const customUnderCodex = { provider: "launcher.codex", model: "gpt-5.4", effort: "xhigh" };
    expect(reconcileReviewerSelection(status.review_options, customUnderCodex)).toEqual(customUnderCodex);
    expect(isDefaultReviewerSelection(status.review_options, customUnderCodex)).toBe(false);
    expect(isDefaultReviewerSelection(status.review_options, status.review_options![1])).toBe(true);
    // Removed provider falls back cleanly to server default
    expect(reconcileReviewerSelection(status.review_options?.slice(1), chosen)).toEqual({
      provider: "launcher.codex",
      model: "codex-mini",
      effort: "high",
    });

    // Passing a full WebBundleReviewOption strips label/default/agent/direct/machine_id/models
    await client.startReview("fixture-web", "example", {
      digest,
      revision: pageRevision,
      reviewer: status.review_options![1],
    });
    const fullBody = request.mock.calls[1][1]?.json as Record<string, unknown>;
    expect(fullBody).toEqual({
      digest,
      page_revision: pageRevision,
      reviewer: { provider: "launcher.codex", model: "codex-mini", effort: "high" },
    });
    expect(Object.keys(fullBody.reviewer as Record<string, unknown>).sort()).toEqual(["effort", "model", "provider"]);

    await client.startReview("fixture-web", "example", {
      digest,
      revision: pageRevision,
      reviewer: { provider: "openai", model: "", effort: "   " },
    });
    const minimalBody = request.mock.calls[2][1]?.json as Record<string, unknown>;
    expect(minimalBody).toEqual({
      digest,
      page_revision: pageRevision,
      reviewer: { provider: "openai" },
    });
    expect(Object.keys(minimalBody.reviewer as Record<string, unknown>)).toEqual(["provider"]);

    const emptyOptionsStatus = await client.getStatus("fixture-web", "example");
    expect(emptyOptionsStatus.review_options).toBeUndefined();
    expect(serializeReviewerSelection({ provider: "   " })).toBeUndefined();
    expect(isInvalidWebBundleReviewerError(new hub.ApiError(400, "invalid", { code: "web_bundle_invalid_reviewer" }))).toBe(true);
    expect(isInvalidWebBundleReviewerError(new hub.ApiError(400, "other", { code: "web_bundle_stale" }))).toBe(false);
    expect(isInvalidWebBundleReviewerError(new hub.ApiError(500, "err", { code: "web_bundle_invalid_reviewer" }))).toBe(false);
  });
});

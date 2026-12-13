import { api, ApiError, enc } from "./api";
import { t } from "../i18n";
import { stampedHeaders } from "./manager-choice";
import { ACTION_BYTES_MOST } from "./html-runtime/limits";
import type { ActionPayload, ActionResult, BundleResources } from "./html-runtime/protocol";

export const WEB_BUNDLE_GRANT_REVOKED = "extensions.web_bundle_grant_revoked";

/** Server-derived 3-state authorization model for custom extension Web pages (PR 3). */
export type WebBundleAuthState = "unreviewed" | "reviewed_pending_owner" | "enabled";
export type WebBundleProvenance = "official_signed" | "third_party_signed" | "unsigned";

/** Tier 1 static (offline QuickJS only, zero backend bridge) vs Tier 2 privileged (explicit allowed_actions allowlist). */
export type WebBundleTier = "static" | "privileged";

/** Verifiable verdict persisted only by the Hub's bound restricted review job completion event. */
export type WebBundleReviewVerdict = "PASS" | "HIGH_RISK" | "INCOMPLETE";

/** Live status of the restricted owner-Agent review job. */
export type WebBundleReviewJobStatus = "idle" | "queued" | "running" | "completed" | "failed" | "timed_out";

/** File change kind relative to the previously authorized snapshot on upgrade (PR 2). */
export type WebBundleFileDiffKind = "unchanged" | "added" | "modified" | "removed";

/** Deterministic static scan finding severity (PR 2). */
export type StaticScanSeverity = "info" | "warning" | "high" | "critical";

export interface WebBundleFileEntry {
  /** Normalized relative path inside web/static/<page_id>/ or web/privileged/<page_id>/. */
  path: string;
  /** Hex-encoded SHA-256 of the sealed immutable snapshot bytes. */
  sha256: string;
  /** Exact file size in bytes. */
  bytes: number;
  /** Verified media type (for example "text/html", "application/javascript", "image/png"). */
  media_type?: string;
  /** Upgrade diff kind compared against the previously authorized snapshot. */
  diff?: WebBundleFileDiffKind;
  /** Prior SHA-256 when `diff` is "modified" or "removed". */
  previous_sha256?: string;
}

export interface StaticScanFinding {
  id: string;
  code?: string;
  severity?: StaticScanSeverity;
  path?: string;
  line?: number;
  summary: string;
}

export interface WebBundlePublisher {
  /** True only when verified against the signed Persona market catalog. */
  verified: boolean;
  /** Verified publisher name, or local source label when unverified. */
  name?: string;
  market_id?: string;
}

export interface WebBundleReviewReceipt {
  receipt_id: string;
  /** Bound page digest D = sha256(owner, manager, install, extension_id, page_id, tier, entry, sorted files, contract[, backend_digest]). */
  digest: string;
  revision: string;
  verdict: WebBundleReviewVerdict;
  /** Plain-text risk report produced by the owner's restricted Agent. Rendered strictly as plain text, never HTML/Markdown. */
  report: string;
  /** Concise hard-block explanation when verdict is HIGH_RISK or INCOMPLETE. */
  block_reason?: string;
  review_session_id?: string;
  review_machine_id?: string;
  reviewed_at: string;
  /** Bound backend executable digest for Tier 2 privileged pages. */
  backend_artifact_digest?: string;
}

export interface WebBundleReviewerSelection {
  provider: string;
  model?: string;
  effort?: string;
}

export interface WebBundleReviewModel {
  id: string;
  name?: string;
  efforts?: string[];
  default_effort?: string;
  no_effort?: boolean;
  default?: boolean;
}

export interface WebBundleReviewOption extends WebBundleReviewerSelection {
  label: string;
  default?: boolean;
  agent?: string;
  direct?: boolean;
  machine_id?: string;
  models?: WebBundleReviewModel[];
}

export interface WebBundleReviewJob {
  job_id: string;
  status: WebBundleReviewJobStatus;
  digest: string;
  session_id?: string;
  machine_id?: string;
  message?: string;
  started_at?: string;
  updated_at?: string;
}

export interface WebBundlePageStatus {
  extension_id: string;
  extension_name: string;
  page_id: string;
  page_title: string;
  icon?: string;
  nav_icon_url?: string;
  publisher: WebBundlePublisher;
  provenance?: WebBundleProvenance;
  tier: WebBundleTier;
  entry: string;
  /** Server-derived 3-state status: unreviewed | reviewed_pending_owner | enabled. */
  state: WebBundleAuthState;
  digest: string;
  revision: string;
  activation_id?: string;
  grant_id?: string;
  backend_artifact_digest?: string;
  previous_digest?: string;
  upgraded?: boolean;
  /** Explicit allowlisted backend action names (empty for Tier 1 static pages). */
  allowed_actions: string[];
  confirm_actions?: string[];
  destructive_actions?: string[];
  /** Declarative fallback UI page id in the same extension, when declared. */
  fallback_ui?: string;
  files: WebBundleFileEntry[];
  static_findings: StaticScanFinding[];
  receipt?: WebBundleReviewReceipt;
  review_job?: WebBundleReviewJob;
  review_options?: WebBundleReviewOption[];
  authorized_at?: string;
}

export interface WebBundlePayload {
  digest: string;
  revision: string;
  entry: string;
  /** Entry HTML bytes decoded as UTF-8. */
  html: string;
  /** Host-served allowlisted local image assets: normalized relative path -> data:image/(png|webp|jpeg);base64,... */
  assets: Record<string, string>;
  /** Local executable and style text from the same seal, passed as data to QuickJS. */
  resources?: BundleResources;
}

export function webBundlePublisherLabel({ provenance, publisher }: WebBundlePageStatus): string {
  if (provenance === "official_signed" || provenance === "third_party_signed") {
    const label = t(provenance === "official_signed" ? "extensions-webbundle.publisher_official" : "extensions-webbundle.publisher_third_party");
    return [label, publisher.name].filter(Boolean).join(" · ");
  }
  if (!publisher.verified) return t("extensions-webbundle.publisher_unsigned");
  return publisher.name ? t("extensions-webbundle.publisher_verified", { name: publisher.name }) : t("extensions-webbundle.publisher_verified_default");
}

export type RiskGateViewState =
  | "unreviewed"
  | "reviewing"
  | "high_risk_blocked"
  | "incomplete_blocked"
  | "reviewed_pending_owner"
  | "enabled";

/** Returns the receipt only when it is cryptographically bound to the current page digest and revision. */
export function matchingReceipt(status: WebBundlePageStatus): WebBundleReviewReceipt | undefined {
  const r = status.receipt;
  if (!r) return undefined;
  if (!status.digest || r.digest !== status.digest || r.revision !== status.revision) return undefined;
  return r;
}

/** True only when a matching PASS receipt exists for the exact current digest and revision. */
export function hasValidPassReceipt(status: WebBundlePageStatus): boolean {
  const r = matchingReceipt(status);
  return !!r && r.verdict === "PASS";
}

/** True when a restricted review job is actively queued or running for the current digest. */
export function hasActiveReviewJob(status: WebBundlePageStatus): boolean {
  const j = status.review_job;
  if (!j) return false;
  if (j.digest && status.digest && j.digest !== status.digest) return false;
  return j.status === "queued" || j.status === "running";
}

export function deriveRiskGateState(status: WebBundlePageStatus): RiskGateViewState {
  if (status.state === "enabled") return status.grant_id && status.authorized_at ? "enabled" : "unreviewed";
  if (hasActiveReviewJob(status)) return "reviewing";
  if (canOwnerAuthorize(status)) return "reviewed_pending_owner";
  const receipt = matchingReceipt(status);
  if (receipt?.verdict === "HIGH_RISK") return "high_risk_blocked";
  if (receipt?.verdict === "INCOMPLETE") return "incomplete_blocked";
  return "unreviewed";
}

export function canOwnerAuthorize(status: WebBundlePageStatus): boolean {
  return status.state === "reviewed_pending_owner";
}

/** Summarizes per-file upgrade diff counts and total byte size. */
export function summarizeBundleFiles(files: readonly WebBundleFileEntry[]): {
  totalFiles: number;
  totalBytes: number;
  added: number;
  modified: number;
  removed: number;
} {
  let totalBytes = 0;
  let added = 0;
  let modified = 0;
  let removed = 0;
  for (const f of files) {
    if (f.diff !== "removed") totalBytes += Math.max(0, f.bytes || 0);
    if (f.diff === "added") added++;
    else if (f.diff === "modified") modified++;
    else if (f.diff === "removed") removed++;
  }
  return { totalFiles: files.filter((f) => f.diff !== "removed").length, totalBytes, added, modified, removed };
}

const SEVERITY_RANK: Record<StaticScanSeverity, number> = { critical: 4, high: 3, warning: 2, info: 1 };

/** Returns the highest severity present in deterministic static scan findings, or null when clean. */
export function highestFindingSeverity(findings: readonly StaticScanFinding[]): StaticScanSeverity | null {
  let best: StaticScanSeverity | null = null;
  for (const f of findings) {
    if (f.severity && (!best || SEVERITY_RANK[f.severity] > SEVERITY_RANK[best])) best = f.severity;
  }
  return best;
}

/** Formats a SHA-256 digest compactly for badges while keeping the full value inspectable. */
export function shortDigest(digest: string, keep = 12): string {
  const clean = digest.replace(/^sha256:/i, "");
  return clean.length > keep ? clean.slice(0, keep) : clean;
}

/** Formats byte counts into readable B / KB / MB strings. */
export function formatByteSize(bytes: number): string {
  const n = Math.max(0, Math.round(bytes));
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(n < 10 * 1024 ? 1 : 0)} KB`;
  return `${(n / (1024 * 1024)).toFixed(2)} MB`;
}

/** Stable identity key for matching a selected reviewer across status refreshes. */
export function reviewOptionKey(selection: WebBundleReviewerSelection): string {
  return JSON.stringify([selection.provider, selection.model ?? "", selection.effort ?? ""]);
}

/** Strips display metadata (`label`, `default`) and omits empty optional fields for strict Hub JSON decoding. */
export function serializeReviewerSelection(
  reviewer?: WebBundleReviewerSelection | null,
): WebBundleReviewerSelection | undefined {
  if (!reviewer) return undefined;
  const provider = text(reviewer.provider);
  if (!provider || !provider.trim()) return undefined;
  const model = text(reviewer.model)?.trim() ? reviewer.model : undefined;
  const effort = text(reviewer.effort)?.trim() ? reviewer.effort : undefined;
  return {
    provider,
    ...(model ? { model } : {}),
    ...(effort ? { effort } : {}),
  };
}

/** Extracts the bare local launcher name from a non-direct option (`launcher.<name>` -> `<name>`). */
export function reviewOptionLauncher(
  option?: Pick<WebBundleReviewOption, "provider" | "direct" | "machine_id"> | null,
): string | undefined {
  if (!option || option.direct || !option.machine_id?.trim()) return undefined;
  const provider = option.provider.trim();
  if (!provider.startsWith("launcher.")) return undefined;
  const launcher = provider.slice("launcher.".length).trim();
  return launcher || undefined;
}

/** Picks the server-marked default review option, falling back to the first option when none is marked default. */
export function defaultReviewOption(options?: readonly WebBundleReviewOption[]): WebBundleReviewOption | undefined {
  if (!options?.length) return undefined;
  return options.find((opt) => opt.default) ?? options[0];
}

/** True when `selection` matches the server's default reviewer option (provider, model, and effort). */
export function isDefaultReviewerSelection(
  options?: readonly WebBundleReviewOption[],
  selection?: WebBundleReviewerSelection | null,
): boolean {
  const def = defaultReviewOption(options);
  if (!def) return true;
  const clean = serializeReviewerSelection(selection);
  if (!clean) return true;
  return reviewOptionKey(clean) === reviewOptionKey(def);
}

/**
 * Keeps an explicit `(provider, model, effort)` selection while its provider remains offered in `options`;
 * otherwise falls back to the server's current default reviewer selection.
 */
export function reconcileReviewerSelection(
  options?: readonly WebBundleReviewOption[],
  current?: WebBundleReviewerSelection | null,
): WebBundleReviewerSelection | undefined {
  if (!options?.length) return undefined;
  const clean = serializeReviewerSelection(current);
  if (clean && options.some((opt) => opt.provider === clean.provider)) return clean;
  return serializeReviewerSelection(defaultReviewOption(options));
}

// ── Mockable Hub API Client Adapter ──

type OwnerDecision = Pick<WebBundlePageStatus, "digest" | "revision"> & { manager?: string };

export type StartWebBundleReviewOptions = OwnerDecision & { reviewer?: WebBundleReviewerSelection };

export interface WebBundleActionBinding {
  digest: string;
  page_revision: string;
  activation_id: string;
  grant_id: string;
  backend_artifact_digest: string;
}

type InvokeAction = WebBundleActionBinding & {
  payload: ActionPayload;
  confirmed: boolean;
  signal: AbortSignal;
  manager?: string;
};

export interface ExtensionWebBundleClient {
  getStatus(extensionId: string, pageId: string, manager?: string): Promise<WebBundlePageStatus>;
  startReview(extensionId: string, pageId: string, opts: StartWebBundleReviewOptions): Promise<WebBundlePageStatus>;
  authorize(extensionId: string, pageId: string, opts: OwnerDecision): Promise<WebBundlePageStatus>;
  revoke(extensionId: string, pageId: string, opts: OwnerDecision): Promise<WebBundlePageStatus>;
  loadBundle(extensionId: string, pageId: string, opts: { digest: string; manager?: string; signal?: AbortSignal }): Promise<WebBundlePayload>;
  invokeAction(extensionId: string, pageId: string, action: string, opts: InvokeAction): Promise<ActionResult>;
}

export const webBundleRoot = (extensionId: string, pageId: string) =>
  `/extensions/${enc(extensionId)}/-/web-bundles/${enc(pageId)}`;

const runtimeRoot = (extensionId: string, pageId: string) =>
  `/extensions/${enc(extensionId)}/web-bundles/${enc(pageId)}`;

export function actionBinding(status: WebBundlePageStatus): WebBundleActionBinding | undefined {
  const { digest, revision, activation_id, grant_id, backend_artifact_digest } = status;
  if (status.tier === "privileged" && activation_id && grant_id && backend_artifact_digest) {
    return { digest, page_revision: revision, activation_id, grant_id, backend_artifact_digest };
  }
}

export function isWebBundleUseRejected(error: unknown): boolean {
  return error instanceof ApiError && [403, 404, 409].includes(error.status) &&
    ["web_bundle_stale", "web_bundle_needs_pass", "web_bundle_not_found", "web_bundle_owner_required"].includes(error.code ?? "");
}

export function isInvalidWebBundleReviewerError(error: unknown): boolean {
  return error instanceof ApiError && error.status === 400 && error.code === "web_bundle_invalid_reviewer";
}

function fields(value: unknown): Record<string, unknown> {
  return value && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : {};
}

function list(value: unknown): readonly unknown[] {
  return Array.isArray(value) ? value : [];
}

function names(value: unknown): string[] {
  return list(value).filter((item): item is string => typeof item === "string");
}

function text(value: unknown): string | undefined {
  return typeof value === "string" && value ? value : undefined;
}

function parseReviewModels(value: unknown): WebBundleReviewModel[] | undefined {
  const seenIds = new Set<string>();
  const models = list(value).map(fields).flatMap((item): WebBundleReviewModel[] => {
    const id = text(item.id)?.trim();
    if (!id || seenIds.has(id)) return [];
    seenIds.add(id);
    const name = text(item.name)?.trim() || undefined;
    const rawEfforts = list(item.efforts)
      .filter((entry): entry is string => typeof entry === "string")
      .map((entry) => entry.trim())
      .filter(Boolean);
    const efforts = rawEfforts.length > 0 ? Array.from(new Set(rawEfforts)) : undefined;
    const defaultEffort = text(item.default_effort)?.trim() || undefined;
    const noEffort = item.no_effort === true ? true : undefined;
    const isDefault = item.default === true ? true : undefined;
    return [{
      id,
      ...(name ? { name } : {}),
      ...(efforts ? { efforts } : {}),
      ...(defaultEffort ? { default_effort: defaultEffort } : {}),
      ...(noEffort ? { no_effort: true } : {}),
      ...(isDefault ? { default: true } : {}),
    }];
  });
  return models.length > 0 ? models : undefined;
}

function parseReviewOptions(value: unknown): WebBundleReviewOption[] | undefined {
  let seenDefault = false;
  const seenProviders = new Set<string>();
  const options = list(value).map(fields).flatMap((item): WebBundleReviewOption[] => {
    const provider = text(item.provider);
    const label = text(item.label);
    if (!provider || !provider.trim() || !label || !label.trim()) return [];
    if (seenProviders.has(provider)) return [];
    seenProviders.add(provider);
    const model = text(item.model)?.trim() ? text(item.model) : undefined;
    const effort = text(item.effort)?.trim() ? text(item.effort) : undefined;
    const selection: WebBundleReviewerSelection = {
      provider,
      ...(model ? { model } : {}),
      ...(effort ? { effort } : {}),
    };
    const isDefault = item.default === true && !seenDefault;
    if (isDefault) seenDefault = true;
    const agent = text(item.agent)?.trim() || undefined;
    const direct = item.direct === true ? true : undefined;
    const machineId = text(item.machine_id)?.trim() || undefined;
    const models = parseReviewModels(item.models);
    return [{
      ...selection,
      label,
      ...(isDefault ? { default: true } : {}),
      ...(agent ? { agent } : {}),
      ...(direct ? { direct: true } : {}),
      ...(machineId ? { machine_id: machineId } : {}),
      ...(models ? { models } : {}),
    }];
  });
  return options.length > 0 ? options : undefined;
}

function bundleFiles(raw: Record<string, unknown>): WebBundleFileEntry[] {
  const changes = new Map<string, { before?: string; after?: string }>();
  for (const change of list(raw.upgrade_diff).map(fields)) {
    const path = text(change.path);
    if (path) changes.set(path, { before: text(change.before), after: text(change.after) });
  }
  const files = list(raw.files).map(fields).flatMap((file): WebBundleFileEntry[] => {
    const path = text(file.path);
    const sha256 = text(file.sha256);
    if (!path || !sha256 || typeof file.bytes !== "number") return [];
    const change = changes.get(path);
    return [{
      path, sha256, bytes: file.bytes, previous_sha256: change?.before,
      diff: !change ? "unchanged" : change.before ? "modified" : "added",
    }];
  });
  for (const [path, change] of changes) {
    if (change.before && !change.after) {
      files.push({ path, sha256: change.before, previous_sha256: change.before, bytes: 0, diff: "removed" });
    }
  }
  return files;
}

function projectHubStatus(value: unknown, extensionId: string, pageId: string): WebBundlePageStatus {
  const raw = fields(value);
  const identity = fields(raw.identity);
  const digest = text(raw.digest);
  const revision = text(raw.page_revision);
  const activation = text(raw.activation_id);
  const entry = text(raw.entry);
  const { state, tier } = raw;
  if (identity.extension_id !== extensionId || identity.page_id !== pageId || !digest || !revision || !activation || !entry ||
      (state !== "unreviewed" && state !== "reviewed_pending_owner" && state !== "enabled") ||
      (tier !== "static" && tier !== "privileged")) {
    throw new Error(t("extensions-webbundle.runtime_crash"));
  }
  const report = text(raw.risk_report) ?? "";
  const recorded = fields(raw.receipt);
  const id = text(recorded.id);
  const at = text(recorded.created_at);
  const verdict = recorded.verdict;
  const receipt: WebBundleReviewReceipt | undefined = id && at && recorded.activation_id === activation && recorded.digest === digest &&
    (verdict === "PASS" || verdict === "HIGH_RISK" || verdict === "INCOMPLETE")
    ? { receipt_id: id, digest, revision, verdict, report, reviewed_at: at, backend_artifact_digest: text(raw.backend_artifact_digest),
      review_session_id: text(recorded.session_id), review_machine_id: text(recorded.machine_id) }
    : undefined;
  const grant = fields(raw.grant);
  const grantId = text(grant.id);
  const authorizedAt = state === "enabled" && grantId &&
    grant.digest === digest && grant.page_revision === revision ? text(grant.granted_at) : undefined;
  const provenance = raw.provenance === "official_signed" || raw.provenance === "third_party_signed" || raw.provenance === "unsigned"
    ? raw.provenance : undefined;
  const publisher = text(raw.publisher);
  const job = text(raw.review_job_id);
  const reviewOptions = parseReviewOptions(raw.review_options);
  const files = bundleFiles(raw);
  const contract = fields(raw.action_contract);
  return {
    extension_id: extensionId,
    extension_name: text(raw.extension_name) ?? extensionId,
    page_id: pageId,
    page_title: text(raw.page_title) ?? pageId,
    provenance,
    publisher: provenance === "official_signed" || provenance === "third_party_signed"
      ? { verified: true, name: publisher === "unsigned" ? undefined : publisher } : { verified: false },
    tier,
    entry,
    state: state === "enabled" && !authorizedAt ? "unreviewed" : state,
    digest,
    revision,
    activation_id: activation,
    grant_id: authorizedAt ? grantId : undefined,
    backend_artifact_digest: text(raw.backend_artifact_digest),
    allowed_actions: Array.isArray(raw.action_contract) ? names(raw.action_contract) : names(contract.allowed_actions),
    confirm_actions: names(contract.confirm_actions),
    destructive_actions: names(contract.destructive_actions),
    files,
    upgraded: files.some((file) => file.previous_sha256),
    static_findings: list(fields(raw.static_scan_summary).findings).flatMap((finding, index) =>
      typeof finding === "string" ? [{ id: String(index), summary: finding }] : []),
    receipt,
    review_job: job ? { job_id: job, status: "running", digest, message: report } : undefined,
    ...(reviewOptions ? { review_options: reviewOptions } : {}),
    authorized_at: authorizedAt,
  };
}

/** Default Hub HTTP adapter wired to PR 2/3 extension Web bundle endpoints. */
export function createHubWebBundleClient(): ExtensionWebBundleClient {
  async function decide(
    extensionId: string,
    pageId: string,
    action: "review" | "authorize" | "revoke",
    opts: OwnerDecision,
    extra?: Record<string, unknown>,
  ) {
    const response = await api<unknown>(`${webBundleRoot(extensionId, pageId)}/${action}`, {
      method: "POST",
      json: { digest: opts.digest, page_revision: opts.revision, ...extra },
      headers: stampedHeaders(opts.manager),
    });
    return projectHubStatus(response, extensionId, pageId);
  }
  return {
    async getStatus(extensionId, pageId, manager) {
      const response = await api<unknown>(webBundleRoot(extensionId, pageId), {
        headers: stampedHeaders(manager),
        dedupe: false,
      });
      return projectHubStatus(response, extensionId, pageId);
    },
    startReview(extensionId, pageId, opts) {
      const reviewer = serializeReviewerSelection(opts.reviewer);
      return decide(extensionId, pageId, "review", opts, reviewer ? { reviewer } : undefined);
    },
    authorize(extensionId, pageId, opts) {
      return decide(extensionId, pageId, "authorize", opts);
    },
    revoke(extensionId, pageId, opts) {
      return decide(extensionId, pageId, "revoke", opts);
    },
    loadBundle(extensionId, pageId, opts) {
      const q = new URLSearchParams({ digest: opts.digest });
      return api<WebBundlePayload>(`${runtimeRoot(extensionId, pageId)}/payload?${q}`, {
        headers: stampedHeaders(opts.manager),
        signal: opts.signal,
        dedupe: false,
      });
    },
    async invokeAction(extensionId, pageId, action, { manager, signal, ...intent }) {
      const json = { ...intent, user_gesture: true };
      if (new TextEncoder().encode(JSON.stringify(json)).length > ACTION_BYTES_MOST) {
        throw new Error(t("extensions-webbundle.action_too_large"));
      }
      return api<ActionResult>(`${runtimeRoot(extensionId, pageId)}/actions/${enc(action)}`, {
        method: "POST", json, headers: stampedHeaders(manager), signal,
      });
    },
  };
}

export const defaultWebBundleClient: ExtensionWebBundleClient = createHubWebBundleClient();

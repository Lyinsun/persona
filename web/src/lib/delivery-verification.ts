// Pure helpers for reading structured task delivery_verification checks and Hub GitHub auth status.
// Imported only by lazy task detail, Needs-you decisions, and settings chunks so FIRST_SCREEN_BUDGET is untouched.
import type { GitHubAuthStatus } from "./types";

export type DeliveryCheckKind = "pr" | "gate" | "commit" | (string & {});
export type DeliveryCheckStatus = "verified" | "mismatch" | "unverified" | (string & {});

/** One observed delivery fact attached by the Hub (server/internal/assistantwire/delivery_verification.go). */
export interface DeliveryCheck {
  kind: DeliveryCheckKind;
  status: DeliveryCheckStatus;
  reason?: string;
  summary: string;
  subject?: string;
  repository?: string;
  url?: string;
  source?: string;
  pr_state?: string;
  gate_state?: string;
  claim?: string;
  commit?: string;
  full_sha?: string;
  head_sha?: string;
  merge_commit?: string;
  output?: string;
  observed_at?: string;
}

/** Structured review-time delivery evidence attached to a task check or supervision review. */
export interface DeliveryVerification {
  schema_version?: number;
  checked_at?: string;
  binding?: string;
  checks?: DeliveryCheck[];
}

export interface PRAuthReadFailure {
  checks: DeliveryCheck[];
  urls: string[];
  summary?: string;
  checkedAt?: string;
}

export type NormalizedGitHubAuthState = GitHubAuthStatus["state"];

export interface NormalizedGitHubAuthStatus {
  state: NormalizedGitHubAuthState;
  reason?: string;
  checked_at?: string;
}

export interface DeliveryVerificationTaskLike {
  done_at?: string | null;
  cancelled_at?: string | null;
  phase?: string;
  check?: { verdict?: string; at?: string; delivery_verification?: DeliveryVerification | null } | null;
  supervision?: {
    check?: { verdict?: string; at?: string; delivery_verification?: DeliveryVerification | null } | null;
    reviews?: readonly { at?: string; verdict?: string; delivery_verification?: DeliveryVerification | null }[];
  } | null;
}

const GITHUB_AUTH_MISSING_SUMMARY =
  /github\b.{0,32}(?:auth(?:entication)?|token|credential|unconfigured|not\s+configured|sign[- ]?in|login)|(?:missing|no|without|unavailable|lack(?:s|ing)?)\b.{0,24}github\b.{0,24}(?:auth(?:entication)?|token|credential)|github\s*(?:认证|鉴权|授权|令牌)|(?:缺少|未配置|无可用).{0,12}github/i;

const record = (value: unknown): Record<string, unknown> | null =>
  value && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : null;

const cleanString = (value: unknown): string | undefined => {
  if (typeof value !== "string") return undefined;
  const trimmed = value.trim();
  return trimmed || undefined;
};

function parseTimestamp(at: string | undefined): number {
  if (!at) return Number.NaN;
  return Date.parse(at);
}

/** Validates an untrusted wire payload into a DeliveryVerification object, or returns undefined if absent/invalid. */
export function parseDeliveryVerification(raw: unknown): DeliveryVerification | undefined {
  const obj = record(raw);
  if (!obj || !Array.isArray(obj.checks)) return undefined;
  const checks: DeliveryCheck[] = [];
  for (const item of obj.checks) {
    const c = record(item);
    if (!c) continue;
    const status = cleanString(c.status);
    if (!status) continue;
    const kind = cleanString(c.kind) ?? "pr";
    const summary = typeof c.summary === "string" ? c.summary.trim() : "";
    const reason = cleanString(c.reason);
    const subject = cleanString(c.subject);
    const repository = cleanString(c.repository);
    const url = cleanString(c.url);
    const source = cleanString(c.source);
    const prState = cleanString(c.pr_state);
    const gateState = cleanString(c.gate_state);
    const observedAt = cleanString(c.observed_at);
    checks.push({
      kind,
      status,
      summary,
      ...(reason ? { reason } : {}),
      ...(subject ? { subject } : {}),
      ...(repository ? { repository } : {}),
      ...(url ? { url } : {}),
      ...(source ? { source } : {}),
      ...(prState ? { pr_state: prState } : {}),
      ...(gateState ? { gate_state: gateState } : {}),
      ...(observedAt ? { observed_at: observedAt } : {}),
    });
  }
  const checkedAt = cleanString(obj.checked_at);
  const binding = cleanString(obj.binding);
  return {
    ...(typeof obj.schema_version === "number" ? { schema_version: obj.schema_version } : {}),
    ...(checkedAt ? { checked_at: checkedAt } : {}),
    ...(binding ? { binding } : {}),
    checks,
  };
}

/** Selects the active DeliveryVerification report from supervision.check, task.check, or the latest supervision review. */
export function taskDeliveryVerification(task: DeliveryVerificationTaskLike | null | undefined): DeliveryVerification | undefined {
  if (!task) return undefined;
  const candidates = [
    task.supervision?.check?.delivery_verification ?? undefined,
    task.check?.delivery_verification ?? undefined,
    task.supervision?.reviews?.at(-1)?.delivery_verification ?? undefined,
  ].filter((report): report is DeliveryVerification => Boolean(report && Array.isArray(report.checks) && report.checks.length > 0));
  if (candidates.length === 0) return undefined;
  let best = candidates[0];
  let bestTime = parseTimestamp(best.checked_at);
  for (let i = 1; i < candidates.length; i += 1) {
    const next = candidates[i];
    const nextTime = parseTimestamp(next.checked_at);
    if (!Number.isNaN(nextTime) && (Number.isNaN(bestTime) || nextTime > bestTime)) {
      best = next;
      bestTime = nextTime;
    }
  }
  return best;
}

/** True only when a PR delivery check is unverified due to pr_read_failed or explicit GitHub authentication loss. */
export function isPRAuthMissingCheck(check: DeliveryCheck | null | undefined): boolean {
  if (!check) return false;
  if (check.status !== "unverified") return false;
  const kind = (check.kind ?? "").trim().toLowerCase();
  if (kind && kind !== "pr") return false;
  if (check.reason?.trim() === "pr_read_failed") return true;
  return Boolean(check.summary && GITHUB_AUTH_MISSING_SUMMARY.test(check.summary));
}

/** Extracts an active PR read/GitHub authentication failure for an open task, or null when absent or already closed. */
export function findPRAuthReadFailure(task: DeliveryVerificationTaskLike | null | undefined): PRAuthReadFailure | null {
  if (!task) return null;
  if (task.done_at || task.cancelled_at || task.phase === "done" || task.phase === "cancelled") return null;
  const report = taskDeliveryVerification(task);
  if (!report?.checks?.length) return null;
  const failed = report.checks.filter(isPRAuthMissingCheck);
  if (failed.length === 0) return null;
  const urls: string[] = [];
  for (const check of failed) {
    const ref = cleanString(check.url) ?? cleanString(check.subject);
    if (ref && !urls.includes(ref)) urls.push(ref);
  }
  const summary = cleanString(failed[0].summary);
  const checkedAt = cleanString(report.checked_at);
  return {
    checks: failed,
    urls,
    ...(summary ? { summary } : {}),
    ...(checkedAt ? { checkedAt } : {}),
  };
}

/** Normalizes optional Hub github_auth_status; returns null for absent or unknown values so older Hubs degrade cleanly. */
export function parseGitHubAuthStatus(raw: unknown): NormalizedGitHubAuthStatus | null {
  const obj = record(raw);
  if (!obj) return null;
  const state = obj.state;
  if (state !== "ready" && state !== "missing" && state !== "error") return null;
  const reason = cleanString(obj.reason);
  const checkedAt = cleanString(obj.checked_at);
  return {
    state,
    ...(reason ? { reason } : {}),
    ...(checkedAt ? { checked_at: checkedAt } : {}),
  };
}

/** Direct Settings route for Automation › When a code task can close (`#delivery-gate`). */
export function deliveryGateSettingsHref(manager?: string): string {
  const q = new URLSearchParams({ tab: "automation" });
  const scoped = cleanString(manager);
  if (scoped) q.set("manager", scoped);
  return `/settings?${q.toString()}#delivery-gate`;
}

/** Direct Settings route for Repositories (`tab=repositories`). */
export function repositoriesSettingsHref(manager?: string): string {
  const q = new URLSearchParams({ tab: "repositories" });
  const scoped = cleanString(manager);
  if (scoped) q.set("manager", scoped);
  return `/settings?${q.toString()}`;
}

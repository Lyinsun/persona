/// <reference types="node" />
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { describe, expect, it } from "vitest";
import {
  deliveryGateSettingsHref,
  findPRAuthReadFailure,
  isPRAuthMissingCheck,
  parseDeliveryVerification,
  parseGitHubAuthStatus,
  repositoriesSettingsHref,
  taskDeliveryVerification,
  type DeliveryCheck,
} from "./delivery-verification";

const AT_OLD = "2026-12-16T09:00:00Z";
const AT_NEW = "2026-12-16T10:00:00Z";
const PR_URL = "https://github.com/org/app/pull/42";

describe("delivery-verification helpers", () => {
  it("recognizes unverified pr_read_failed and GitHub auth missing summaries", () => {
    const byReason: DeliveryCheck = {
      kind: "pr",
      status: "unverified",
      reason: "pr_read_failed",
      summary: "PR status was not checked: GitHub authentication unavailable",
      url: PR_URL,
      subject: PR_URL,
    };
    const byReasonOnly: DeliveryCheck = {
      kind: "pr",
      status: "unverified",
      reason: "pr_read_failed",
      summary: "PR status was not checked.",
      url: PR_URL,
    };
    const bySummaryOnly: DeliveryCheck = {
      kind: "pr",
      status: "unverified",
      reason: "host_not_connected",
      summary: "PR status was not checked: no github authentication",
      url: PR_URL,
    };

    expect(isPRAuthMissingCheck(byReason)).toBe(true);
    expect(isPRAuthMissingCheck(byReasonOnly)).toBe(true);
    expect(isPRAuthMissingCheck(bySummaryOnly)).toBe(true);
  });

  it("distinguishes unmerged PR mismatches and non-auth unverified checks from GitHub auth failure", () => {
    const cases: DeliveryCheck[] = [
      { kind: "pr", status: "mismatch", reason: "pr_not_merged", summary: "The closeout says merged=yes, but the PR is open.", url: PR_URL },
      { kind: "pr", status: "mismatch", reason: "pr_closed_unmerged", summary: "The PR is closed without being observed as merged.", url: PR_URL },
      { kind: "pr", status: "verified", reason: "pr_observed", pr_state: "open", summary: "PR observed as open. It is not merged.", url: PR_URL },
      { kind: "pr", status: "verified", reason: "pr_observed", pr_state: "merged", summary: "PR observed as merged.", url: PR_URL },
      { kind: "pr", status: "unverified", reason: "no_linked_pr", summary: "No pull request was linked to this result." },
      { kind: "pr", status: "unverified", reason: "pr_state_unknown", summary: "The code host returned no usable PR state.", url: PR_URL },
      { kind: "pr", status: "unverified", reason: "host_not_connected", summary: "This code platform was not verified.", url: "https://git.example.com/org/app/-/merge_requests/9" },
      { kind: "pr", status: "unverified", reason: "no_code_host", summary: "PR status was not checked: no code-host reader is available.", url: PR_URL },
      { kind: "gate", status: "unverified", reason: "no_node", summary: "Gate was not run." },
      { kind: "commit", status: "unverified", reason: "commit_pr_read_failed", summary: "Commit could not be compared." },
    ];

    for (const check of cases) {
      expect(isPRAuthMissingCheck(check), JSON.stringify(check)).toBe(false);
    }
  });

  it("reads delivery_verification from supervision.check, task.check, and latest review", () => {
    const failedReport = {
      schema_version: 1,
      checked_at: AT_NEW,
      checks: [
        { kind: "pr", status: "unverified", reason: "pr_read_failed", summary: "GitHub authentication unavailable", url: PR_URL },
      ],
    };
    const verifiedReport = {
      schema_version: 1,
      checked_at: AT_NEW,
      checks: [
        { kind: "pr", status: "verified", reason: "pr_observed", pr_state: "merged", summary: "PR observed as merged.", url: PR_URL },
      ],
    };

    expect(findPRAuthReadFailure({ supervision: { check: { delivery_verification: failedReport } } })?.urls).toEqual([PR_URL]);
    expect(findPRAuthReadFailure({ check: { verdict: "undelivered", at: AT_NEW, delivery_verification: failedReport } })?.urls).toEqual([PR_URL]);
    expect(findPRAuthReadFailure({
      supervision: { reviews: [{ at: AT_NEW, verdict: "needs_user", delivery_verification: failedReport }] },
    })?.urls).toEqual([PR_URL]);

    // Newer verified review supersedes an older failed check.
    expect(findPRAuthReadFailure({
      check: { verdict: "undelivered", at: AT_OLD, delivery_verification: { ...failedReport, checked_at: AT_OLD } },
      supervision: { reviews: [{ at: AT_NEW, verdict: "accepted", delivery_verification: verifiedReport }] },
    })).toBeNull();

    // Closed or cancelled tasks do not emit active pr_read_failed warnings.
    expect(findPRAuthReadFailure({
      done_at: AT_NEW,
      check: { verdict: "done", at: AT_NEW, delivery_verification: failedReport },
    })).toBeNull();
    expect(findPRAuthReadFailure({
      phase: "done",
      supervision: { check: { delivery_verification: failedReport } },
    })).toBeNull();

    expect(taskDeliveryVerification(null)).toBeUndefined();
  });

  it("normalizes github_auth_status across ready, missing, error, and absent/unknown shapes", () => {
    expect(parseGitHubAuthStatus(undefined)).toBeNull();
    expect(parseGitHubAuthStatus(null)).toBeNull();
    expect(parseGitHubAuthStatus({})).toBeNull();
    expect(parseGitHubAuthStatus({ state: "future_state" })).toBeNull();

    expect(parseGitHubAuthStatus({ state: "ready", checked_at: AT_NEW })).toEqual({
      state: "ready",
      checked_at: AT_NEW,
    });
    expect(parseGitHubAuthStatus({ state: "missing", reason: "no token" })).toEqual({
      state: "missing",
      reason: "no token",
    });
    expect(parseGitHubAuthStatus({ state: "error", reason: "401 bad credentials", checked_at: AT_NEW })).toEqual({
      state: "error",
      reason: "401 bad credentials",
      checked_at: AT_NEW,
    });
  });

  it("parses untrusted delivery_verification payloads safely", () => {
    expect(parseDeliveryVerification(null)).toBeUndefined();
    expect(parseDeliveryVerification({ checks: "bad" })).toBeUndefined();
    expect(parseDeliveryVerification({
      schema_version: 1,
      checked_at: AT_NEW,
      checks: [
        { kind: "pr", status: "unverified", reason: "pr_read_failed", summary: "GitHub authentication unavailable", url: PR_URL },
        null,
      ],
    })).toEqual({
      schema_version: 1,
      checked_at: AT_NEW,
      checks: [
        { kind: "pr", status: "unverified", reason: "pr_read_failed", summary: "GitHub authentication unavailable", url: PR_URL },
      ],
    });
  });

  it("builds direct settings URLs for Automation (#delivery-gate) and Repositories", () => {
    expect(deliveryGateSettingsHref()).toBe("/settings?tab=automation#delivery-gate");
    expect(deliveryGateSettingsHref("m2")).toBe("/settings?tab=automation&manager=m2#delivery-gate");
    expect(repositoriesSettingsHref()).toBe("/settings?tab=repositories");
    expect(repositoriesSettingsHref("m2")).toBe("/settings?tab=repositories&manager=m2");
  });

  it("keeps new UI-2 copy keys strictly outside startup and early i18n namespaces", () => {
    const startup = JSON.parse(readFileSync(resolve(__dirname, "../i18n/startup-namespaces.json"), "utf8")) as string[];
    const early = JSON.parse(readFileSync(resolve(__dirname, "../i18n/early-namespaces.json"), "utf8")) as string[];
    const preload = [...startup, ...early];
    const newKeys = [
      "tasks-core.delivery_pr_auth_badge",
      "tasks-core.delivery_pr_auth_title",
      "tasks-core.delivery_pr_auth_body",
      "tasks-core.delivery_pr_auth_open_automation",
      "tasks-core.delivery_pr_auth_open_repositories",
      "todos.pr_auth_missing_badge",
      "todos.pr_auth_missing_hint",
      "settings-assistantsettings.delivery_gate_github_auth_missing",
      "settings-assistantsettings.delivery_gate_github_auth_error",
      "settings-assistantsettings.delivery_gate_github_auth_workaround",
      "settings-assistantsettings.delivery_gate_github_auth_open_repositories",
      "settings-assistantsettings.delivery_gate_github_auth_ready",
    ];
    for (const key of newKeys) {
      const matched = preload.some((entry) => entry === key || entry === key.split(".")[0] || (entry.endsWith("_") && key.startsWith(entry)));
      expect(matched, `${key} must stay lazy`).toBe(false);
    }
  });
});

// Native Risk & Authorization Card for custom extension Web pages (#22675):
//
// Security invariants preserved in the UI:
// - Always renders the Agent's risk report as plain text (never parsed as HTML or Markdown);
// - Displays an explicit anti-phishing notice, deterministic static scan findings, exact per-file SHA-256 manifest
//   (highlighting upgrade diffs), and tier/allowed_actions summary;
// - Always offers a clear link to the declarative `fallback_ui` when declared so normal usage is never blocked.
import { useCallback, useEffect, useId, useMemo, useState } from "react";
import { formatDate, t } from "../../i18n";
import {
  canOwnerAuthorize,
  defaultReviewOption,
  deriveRiskGateState,
  formatByteSize,
  highestFindingSeverity,
  matchingReceipt,
  reconcileReviewerSelection,
  reviewOptionLauncher,
  serializeReviewerSelection,
  shortDigest,
  summarizeBundleFiles,
  webBundlePublisherLabel,
  type RiskGateViewState,
  type StaticScanSeverity,
  type WebBundleFileDiffKind,
  type WebBundlePageStatus,
  type WebBundleReviewerSelection,
} from "../../lib/extension-web-bundle";
import { modelList, readModels, useModelLists } from "../../lib/session-models";
import { webBundleReviewPill } from "../../lib/web-bundle-review-pill";
import { Button, Collapse, cx, Pill, Spinner } from "../../ui/atoms";
import { Icon } from "../../ui/icons";
import { ModelPill } from "../chat/ModelPill";
import { lazyOverlay } from "../LazyOverlay";
import { nameBesideTitle, navIcon } from "./ExtensionSlots";
import { NavPageIcon } from "./NavPageIcon";

const WebBundleReviewModelPanel = lazyOverlay(() =>
  import("./WebBundleReviewModelPanel").then((m) => m.WebBundleReviewModelPanel),
);

export interface ExtensionWebRiskCardProps {
  status: WebBundlePageStatus;
  /** Currently running mutation initiated by the user. */
  busyAction?: "review" | "authorize" | null;
  /** Inline action error, when a review or authorize request failed. */
  error?: string | null;
  manager?: string;
  /** Controlled reviewer selection; when omitted, internal state tracks `status.review_options`. */
  selectedReviewer?: WebBundleReviewerSelection;
  onSelectReviewer?: (reviewer: WebBundleReviewerSelection) => void;
  onResetReviewer?: () => void;
  onStartReview: (reviewer?: WebBundleReviewerSelection) => void | Promise<void>;
  onAuthorize: () => void | Promise<void>;
  onSwitchToFallback?: () => void;
  onOpenReviewSession?: (sessionId: string, machineId?: string) => void;
}

const SEVERITY_TONE: Record<StaticScanSeverity, "red" | "orange" | undefined> = {
  critical: "red",
  high: "red",
  warning: "orange",
  info: undefined,
};

const SEVERITY_KEY: Record<StaticScanSeverity, string> = {
  critical: "extensions-webbundle.severity_critical",
  high: "extensions-webbundle.severity_high",
  warning: "extensions-webbundle.severity_warning",
  info: "extensions-webbundle.severity_info",
};

const DIFF_TONE: Record<Exclude<WebBundleFileDiffKind, "unchanged">, "green" | "orange" | "red"> = {
  added: "green",
  modified: "orange",
  removed: "red",
};

const DIFF_KEY: Record<Exclude<WebBundleFileDiffKind, "unchanged">, string> = {
  added: "extensions-webbundle.diff_added",
  modified: "extensions-webbundle.diff_modified",
  removed: "extensions-webbundle.diff_removed",
};

function statePillProps(state: RiskGateViewState): { label: string; tone?: "green" | "orange" | "red" | "accent" } {
  switch (state) {
    case "enabled":
      return { label: t("extensions-webbundle.state_enabled"), tone: "green" };
    case "reviewed_pending_owner":
      return { label: t("extensions-webbundle.state_pending_owner"), tone: "green" };
    case "reviewing":
      return { label: t("extensions-webbundle.state_reviewing"), tone: "accent" };
    case "high_risk_blocked":
      return { label: t("extensions-webbundle.state_high_risk"), tone: "red" };
    case "incomplete_blocked":
      return { label: t("extensions-webbundle.state_incomplete"), tone: "orange" };
    case "unreviewed":
    default:
      return { label: t("extensions-webbundle.state_unreviewed"), tone: "orange" };
  }
}

export function ExtensionWebRiskCard({
  status,
  busyAction = null,
  error = null,
  manager,
  selectedReviewer,
  onSelectReviewer,
  onResetReviewer,
  onStartReview,
  onAuthorize,
  onSwitchToFallback,
  onOpenReviewSession,
}: ExtensionWebRiskCardProps) {
  const catalogVersion = useModelLists();
  const gateState = deriveRiskGateState(status);
  const authorizeUnlocked = canOwnerAuthorize(status);
  const receipt = matchingReceipt(status);
  const fileSummary = useMemo(() => summarizeBundleFiles(status.files), [status.files]);
  const maxSeverity = useMemo(() => highestFindingSeverity(status.static_findings), [status.static_findings]);

  // Progressive disclosure: expand static findings automatically only when high/critical issues exist,
  // and expand file list automatically on upgrade when files changed; otherwise keep clean and expandable on click.
  const [scanOpen, setScanOpen] = useState(() => maxSeverity === "critical" || maxSeverity === "high");
  const [filesOpen, setFilesOpen] = useState(false);
  const [pickerAnchor, setPickerAnchor] = useState<HTMLElement | null>(null);
  const scanPanelId = useId();
  const filesPanelId = useId();

  const reviewOptions = status.review_options;
  const pageKey = `${status.extension_id}\0${status.page_id}\0${status.digest}`;
  const [localPick, setLocalPick] = useState<{ pageKey: string; selection: WebBundleReviewerSelection } | null>(null);
  const manualPick = onSelectReviewer
    ? selectedReviewer
    : localPick && localPick.pageKey === pageKey
      ? localPick.selection
      : undefined;
  const activeReviewer = useMemo(
    () => reconcileReviewerSelection(reviewOptions, manualPick),
    [reviewOptions, manualPick],
  );

  const handleSelectReviewer = useCallback((next: WebBundleReviewerSelection) => {
    const selection = serializeReviewerSelection(next);
    if (!selection) return;
    if (onSelectReviewer) onSelectReviewer(selection);
    else setLocalPick({ pageKey, selection });
  }, [onSelectReviewer, pageKey]);

  const handleResetReviewer = useCallback(() => {
    if (onResetReviewer) {
      onResetReviewer();
      return;
    }
    if (onSelectReviewer) {
      const def = serializeReviewerSelection(defaultReviewOption(reviewOptions));
      if (def) onSelectReviewer(def);
    } else {
      setLocalPick(null);
    }
  }, [onResetReviewer, onSelectReviewer, reviewOptions]);

  const listOf = useCallback(
    (machineId: string, launcher: string) => modelList(machineId, launcher, "assistant"),
    [],
  );
  const reviewPillView = useMemo(
    () => webBundleReviewPill(reviewOptions, activeReviewer, listOf),
    // eslint-disable-next-line react-hooks/exhaustive-deps -- `catalogVersion` tracks live `modelList` updates
    [reviewOptions, activeReviewer, listOf, catalogVersion],
  );
  const preloadPicker = useCallback(() => {
    void WebBundleReviewModelPanel.preload();
    if (!reviewOptions?.length) return;
    for (const opt of reviewOptions) {
      const launcher = reviewOptionLauncher(opt);
      if (launcher && opt.machine_id) {
        void readModels(opt.machine_id, launcher, {
          purpose: "assistant",
          first: opt.provider === activeReviewer?.provider,
        });
      }
    }
  }, [reviewOptions, activeReviewer?.provider]);
  const closePicker = useCallback(() => setPickerAnchor(null), []);

  const subtitle = nameBesideTitle(status.extension_name, status.page_title);
  const pill = statePillProps(gateState);
  const publisherLabel = webBundlePublisherLabel(status);

  const reviewBusy = busyAction === "review" || gateState === "reviewing";
  const authorizeBusy = busyAction === "authorize";
  const pickerDisabled = reviewBusy || busyAction !== null;

  useEffect(() => {
    if (pickerDisabled || !reviewOptions?.length) setPickerAnchor(null);
  }, [pickerDisabled, reviewOptions?.length]);
  const reviewCtaLabel = reviewBusy
    ? t("extensions-webbundle.review_cta_running")
    : gateState === "incomplete_blocked"
      ? t("extensions-webbundle.review_cta_retry")
      : receipt
        ? t("extensions-webbundle.review_cta_rerun")
        : t("extensions-webbundle.review_cta_start");
  const reviewCtaTone = gateState === "reviewed_pending_owner" || gateState === "high_risk_blocked" ? "secondary" : "primary";
  const reviewCtaIcon = !receipt || reviewBusy ? "shield" : "retry";

  const activeSessionId = status.review_job?.session_id ?? receipt?.review_session_id;
  const activeMachineId = status.review_job?.machine_id ?? receipt?.review_machine_id;

  return (
    <section
      className="mx-auto w-full max-w-[760px] overflow-hidden rounded-card bg-surface shadow-card"
      data-extension-web-risk-card=""
      data-risk-state={gateState}
      data-extension-id={status.extension_id}
      data-page-id={status.page_id}
    >
      {/* Native identity header */}
      <div className="flex flex-wrap items-center gap-2.5 border-b border-line px-4 py-3.5 sm:px-5">
        <span className="flex size-8 shrink-0 items-center justify-center rounded-control bg-field text-ink-2">
          <NavPageIcon
            icon={navIcon(status.icon)}
            navIconUrl={status.nav_icon_url}
            manager={manager}
            size={15}
            templateSize={16}
          />
        </span>
        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center gap-2">
            <h2 className="min-w-0 truncate text-card-title font-semibold text-ink">{status.page_title}</h2>
            {subtitle && <span className="truncate text-label text-ink-3">{subtitle}</span>}
          </div>
          <div className="mt-1 flex flex-wrap items-center gap-1.5">
            <Pill tone={status.publisher.verified ? "green" : "orange"} wrap>
              <span className="inline-flex items-center gap-1" data-publisher-verified={status.publisher.verified ? "true" : "false"}>
                <Icon name={status.publisher.verified ? "check" : "warning"} size={11} stroke={2.2} className="shrink-0" />
                <span>{publisherLabel}</span>
              </span>
            </Pill>
            <Pill wrap>
              <span className="inline-flex items-center gap-1">
                <Icon name="lock" size={10.5} stroke={2.1} className="shrink-0" />
                <span>{t(status.tier === "static" ? "extensions-webbundle.sandbox_badge" : "extensions-webbundle.sandbox_badge_privileged")}</span>
              </span>
            </Pill>
          </div>
        </div>
        <Pill tone={pill.tone}>{pill.label}</Pill>
      </div>

      {/* Anti-phishing notice */}
      <div
        className="flex items-start gap-2.5 border-b border-line bg-inset px-4 py-2.5 text-label leading-relaxed text-ink-2 sm:px-5"
        role="note"
        data-anti-phishing-notice=""
      >
        <Icon name="shieldAlert" size={14} stroke={2} className="mt-0.5 shrink-0 text-orange" />
        <p className="min-w-0 flex-1">{t("extensions-webbundle.anti_phishing_notice")}</p>
      </div>

      <div className="flex flex-col gap-4 px-4 py-4 sm:px-5">
        {/* Upgrade suspension banner */}
        {status.upgraded && (
          <div className="rounded-control border border-line bg-orange-tint px-3.5 py-2.5 text-tree-row leading-relaxed text-ink" data-upgrade-banner="">
            <div className="flex items-center gap-1.5 font-medium text-orange">
              <Icon name="warning" size={13.5} stroke={2.1} className="shrink-0" />
              <span>{t("extensions-webbundle.upgrade_suspended_title")}</span>
            </div>
            <p className="mt-1 text-ink-2">{t("extensions-webbundle.upgrade_suspended_body")}</p>
          </div>
        )}

        {/* Primary state panel */}
        {gateState === "unreviewed" && (
          <p className="text-meta leading-relaxed text-ink-2" data-state-message="unreviewed">
            {t("extensions-webbundle.unreviewed_body")}
          </p>
        )}

        {gateState === "reviewing" && (
          <div className="rounded-control bg-inset px-3.5 py-3 shadow-hairline" role="status" data-state-message="reviewing">
            <div className="flex items-center gap-2 text-meta font-medium text-ink">
              <Spinner size={13} />
              <span>{t("extensions-webbundle.reviewing_title")}</span>
            </div>
            <p className="mt-1 text-label leading-relaxed text-ink-2">
              {status.review_job?.message || t("extensions-webbundle.reviewing_body")}
            </p>
            {activeSessionId && onOpenReviewSession && (
              <div className="mt-2.5">
                <Button
                  tone="quiet"
                  size="sm"
                  icon="arrowUpRight"
                  onClick={() => onOpenReviewSession(activeSessionId, activeMachineId)}
                >
                  <span className="truncate">{t("extensions-webbundle.inspect_review_session")}</span>
                </Button>
              </div>
            )}
          </div>
        )}

        {gateState === "high_risk_blocked" && (
          <div className="rounded-control border border-line bg-red-tint px-3.5 py-3" role="alert" data-state-message="high_risk_blocked">
            <div className="flex items-center gap-1.5 text-meta font-semibold text-red">
              <Icon name="shieldAlert" size={14} stroke={2.1} className="shrink-0" />
              <span>{t("extensions-webbundle.high_risk_title")}</span>
            </div>
            <p className="mt-1 text-tree-row leading-relaxed text-ink-2">
              {receipt?.block_reason || t("extensions-webbundle.high_risk_body")}
            </p>
            {receipt?.report && (
              <pre
                className="mt-2.5 max-h-56 overflow-auto rounded-control bg-surface px-3 py-2.5 font-sans text-label leading-relaxed whitespace-pre-wrap break-words text-ink shadow-hairline select-text"
                data-agent-risk-report=""
              >
                {receipt.report}
              </pre>
            )}
          </div>
        )}

        {gateState === "incomplete_blocked" && (
          <div className="rounded-control border border-line bg-orange-tint px-3.5 py-3" role="status" data-state-message="incomplete_blocked">
            <div className="flex items-center gap-1.5 text-meta font-semibold text-orange">
              <Icon name="warning" size={14} stroke={2.1} className="shrink-0" />
              <span>{t("extensions-webbundle.incomplete_title")}</span>
            </div>
            <p className="mt-1 text-tree-row leading-relaxed text-ink-2">
              {receipt?.block_reason || t("extensions-webbundle.incomplete_body")}
            </p>
            {receipt?.report && (
              <pre
                className="mt-2.5 max-h-48 overflow-auto rounded-control bg-surface px-3 py-2.5 font-sans text-label leading-relaxed whitespace-pre-wrap break-words text-ink shadow-hairline select-text"
                data-agent-risk-report=""
              >
                {receipt.report}
              </pre>
            )}
          </div>
        )}

        {gateState === "reviewed_pending_owner" && receipt && receipt.verdict !== "PASS" && (
          <div className="rounded-control border border-line bg-inset px-3.5 py-3" role="alert">
            <p className="text-meta font-semibold text-orange">{t(receipt.verdict === "HIGH_RISK" ? "extensions-webbundle.risk_warning" : "extensions-webbundle.incomplete_title")}</p>
            <p className="mt-1 text-tree-row whitespace-pre-wrap break-words text-ink" data-agent-risk-report="">{receipt.report}</p>
          </div>
        )}

        {gateState === "reviewed_pending_owner" && receipt?.verdict === "PASS" && (
          <div className="rounded-control border border-line bg-inset px-3.5 py-3" data-state-message="reviewed_pending_owner">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="flex items-center gap-1.5 text-meta font-semibold text-green">
                <Icon name="check" size={14} stroke={2.3} className="shrink-0" />
                <span>{t("extensions-webbundle.pass_report_title")}</span>
              </div>
              <span className="font-mono text-submeta text-ink-3" title={receipt.digest}>
                {t("extensions-webbundle.pass_report_meta", { digest: shortDigest(receipt.digest), revision: shortDigest(receipt.revision) })}
                {receipt.reviewed_at ? ` · ${formatDate(receipt.reviewed_at, { dateStyle: "medium", timeStyle: "short" })}` : ""}
              </span>
            </div>
            {/* Strictly plain-text rendering: never parse Agent review text as HTML or Markdown. */}
            <pre
              className="mt-2.5 max-h-60 overflow-auto rounded-control bg-surface px-3 py-2.5 font-sans text-tree-row leading-relaxed whitespace-pre-wrap break-words text-ink shadow-hairline select-text"
              data-agent-risk-report=""
            >
              {receipt.report}
            </pre>
            {activeSessionId && onOpenReviewSession && (
              <div className="mt-2">
                <Button
                  tone="quiet"
                  size="sm"
                  icon="arrowUpRight"
                  onClick={() => onOpenReviewSession(activeSessionId, activeMachineId)}
                >
                  <span className="truncate">{t("extensions-webbundle.inspect_review_session")}</span>
                </Button>
              </div>
            )}
          </div>
        )}

        {/* Primary CTA & strict Authorize gate */}
        <div className="flex flex-col gap-2.5">
          {reviewOptions && reviewOptions.length > 0 && reviewPillView && (
            <div
              className="flex flex-wrap items-center gap-2"
              data-review-model-row=""
              data-testid="ext-web-review-model-picker"
            >
              <span className="shrink-0 text-label font-medium text-ink-2">
                {t("extensions-webbundle.review_model_label")}
              </span>
              <ModelPill
                current={reviewPillView}
                loading={reviewPillView.loading}
                failed={reviewPillView.failed}
                disabled={pickerDisabled}
                open={Boolean(pickerAnchor) && !pickerDisabled}
                onOpen={(el) => setPickerAnchor((prev) => (prev ? null : el))}
                onPreload={preloadPicker}
              />
              {pickerAnchor && !pickerDisabled && (
                <WebBundleReviewModelPanel
                  anchor={pickerAnchor}
                  options={reviewOptions}
                  selection={activeReviewer}
                  onSelect={handleSelectReviewer}
                  onResetToDefault={handleResetReviewer}
                  onClose={closePicker}
                />
              )}
            </div>
          )}

          <div className="flex flex-wrap items-center gap-2">
            <Button
              tone={reviewCtaTone}
              icon={reviewCtaIcon}
              busy={reviewBusy}
              disabled={busyAction !== null || gateState === "reviewing"}
              testId="ext-web-review-btn"
              onClick={() => {
                const chosen = serializeReviewerSelection(activeReviewer);
                void (chosen ? onStartReview(chosen) : onStartReview());
              }}
            >
              <span className="truncate">{reviewCtaLabel}</span>
            </Button>

            <Button
              tone={authorizeUnlocked ? "primary" : "secondary"}
              icon={authorizeUnlocked ? "check" : "lock"}
              busy={authorizeBusy}
              disabled={!authorizeUnlocked || busyAction !== null}
              testId="ext-web-authorize-btn"
              onClick={() => {
                if (authorizeUnlocked) void onAuthorize();
              }}
            >
              <span className="truncate">
                {authorizeBusy ? t("extensions-webbundle.authorizing_cta") : t("extensions-webbundle.authorize_cta")}
              </span>
            </Button>

            {status.fallback_ui && onSwitchToFallback && (
              <Button
                tone="quiet"
                icon="arrowRight"
                testId="ext-web-fallback-btn"
                onClick={onSwitchToFallback}
                className="sm:ml-auto"
              >
                <span className="truncate">{t("extensions-webbundle.open_standard_view")}</span>
              </Button>
            )}
          </div>

          {!authorizeUnlocked && (
            <p className="text-submeta leading-relaxed text-ink-3" data-authorize-lock-hint="">
              {gateState === "high_risk_blocked"
                ? t("extensions-webbundle.authorize_high_risk_hint")
                : t("extensions-webbundle.authorize_locked_hint")}
            </p>
          )}
        </div>

        {error && (
          <p className="rounded-control bg-red-tint px-3 py-2 text-label text-red shadow-hairline" role="alert">
            {error}
          </p>
        )}

        {/* Tier, allowed actions, and bound digest metadata */}
        <dl className="grid grid-cols-1 gap-2 rounded-control bg-inset px-3.5 py-2.5 text-label shadow-hairline sm:grid-cols-3">
          <div className="min-w-0">
            <dt className="text-submeta text-ink-3">{t("extensions-webbundle.tier_label")}</dt>
            <dd className="mt-0.5 font-medium text-ink" data-bundle-tier={status.tier}>
              {status.tier === "privileged" ? t("extensions-webbundle.tier_privileged") : t("extensions-webbundle.tier_static")}
            </dd>
          </div>
          <div className="min-w-0">
            <dt className="text-submeta text-ink-3">{t("extensions-webbundle.allowed_actions_label")}</dt>
            <dd className="mt-0.5 flex flex-wrap gap-1" data-allowed-actions="">
              {status.allowed_actions.length > 0 ? (
                status.allowed_actions.map((action) => (
                  <Pill key={action} size="sm">
                    <span className="font-mono text-submeta">{action}</span>
                  </Pill>
                ))
              ) : (
                <span className="text-ink-2">{t("extensions-webbundle.allowed_actions_none")}</span>
              )}
            </dd>
          </div>
          <div className="min-w-0">
            <dt className="text-submeta text-ink-3">{t("extensions-webbundle.digest_label")}</dt>
            <dd className="mt-0.5 truncate font-mono text-submeta text-ink-2 select-text" title={status.digest} data-bound-digest={status.digest}>
              {shortDigest(status.digest, 16)} · r{shortDigest(status.revision)}
            </dd>
          </div>
        </dl>

        {/* Expandable deterministic static scan findings (PR 2) */}
        <div className="rounded-control border border-line">
          <button
            type="button"
            aria-expanded={scanOpen}
            aria-controls={scanPanelId}
            data-testid="ext-web-scan-toggle"
            onClick={() => setScanOpen((o) => !o)}
            className="flex w-full items-center gap-2 px-3.5 py-2.5 text-left text-tree-row font-medium text-ink transition-colors hover:bg-hover"
          >
            <Icon
              name="chevron"
              size={13}
              stroke={2.1}
              className={cx("shrink-0 text-ink-3 transition-transform duration-150", !scanOpen && "-rotate-90")}
            />
            <span className="min-w-0 flex-1 truncate">{t("extensions-webbundle.static_scan_title")}</span>
            {status.static_findings.length === 0 ? (
              <Pill tone="green">{t("extensions-webbundle.static_scan_clean")}</Pill>
            ) : (
              <Pill tone={maxSeverity ? SEVERITY_TONE[maxSeverity] : undefined}>
                {t("extensions-webbundle.static_scan_count", { count: status.static_findings.length })}
              </Pill>
            )}
          </button>
          <Collapse open={scanOpen}>
            <div id={scanPanelId} className="border-t border-line px-3.5 py-2.5" data-static-scan-panel="">
              {status.static_findings.length === 0 ? (
                <p className="text-label text-ink-3">{t("extensions-webbundle.static_scan_empty")}</p>
              ) : (
                <ul className="flex flex-col gap-2">
                  {status.static_findings.map((finding) => (
                    <li
                      key={finding.id}
                      className="flex flex-col gap-1 rounded-control bg-inset px-3 py-2 text-label shadow-hairline"
                      data-scan-finding={finding.code}
                    >
                      {(finding.severity || finding.code || finding.path) && <div className="flex flex-wrap items-center gap-1.5">
                        {finding.severity && <Pill tone={SEVERITY_TONE[finding.severity]}>{t(SEVERITY_KEY[finding.severity])}</Pill>}
                        {finding.code && <code className="font-mono text-submeta text-ink-2">{finding.code}</code>}
                        {finding.path && (
                          <span className="min-w-0 truncate font-mono text-submeta text-ink-3">
                            {finding.path}{finding.line ? `:${finding.line}` : ""}
                          </span>
                        )}
                      </div>}
                      <p className="leading-relaxed text-ink-2">{finding.summary}</p>
                    </li>
                  ))}
                </ul>
              )}
            </div>
          </Collapse>
        </div>

        {/* Expandable exact per-file SHA-256 manifest & upgrade diff */}
        <div className="rounded-control border border-line">
          <button
            type="button"
            aria-expanded={filesOpen}
            aria-controls={filesPanelId}
            data-testid="ext-web-files-toggle"
            onClick={() => setFilesOpen((o) => !o)}
            className="flex w-full flex-wrap items-center gap-2 px-3.5 py-2.5 text-left text-tree-row font-medium text-ink transition-colors hover:bg-hover"
          >
            <Icon
              name="chevron"
              size={13}
              stroke={2.1}
              className={cx("shrink-0 text-ink-3 transition-transform duration-150", !filesOpen && "-rotate-90")}
            />
            <span className="min-w-0 flex-1 truncate">{t("extensions-webbundle.files_title")}</span>
            {fileSummary.added > 0 && <Pill tone="green">{t("extensions-webbundle.diff_summary_added", { count: fileSummary.added })}</Pill>}
            {fileSummary.modified > 0 && <Pill tone="orange">{t("extensions-webbundle.diff_summary_modified", { count: fileSummary.modified })}</Pill>}
            {fileSummary.removed > 0 && <Pill tone="red">{t("extensions-webbundle.diff_summary_removed", { count: fileSummary.removed })}</Pill>}
            <span className="text-submeta font-normal text-ink-3 tabular-nums">
              {t("extensions-webbundle.files_summary", { count: fileSummary.totalFiles, size: formatByteSize(fileSummary.totalBytes) })}
            </span>
          </button>
          <Collapse open={filesOpen}>
            <div id={filesPanelId} className="border-t border-line px-3.5 py-2.5" data-bundle-files-panel="">
              {status.files.length === 0 ? (
                <p className="text-label text-ink-3">{t("extensions-webbundle.files_empty")}</p>
              ) : (
                <ul className="flex flex-col gap-1.5">
                  {status.files.map((file) => {
                    const diffKind = file.diff && file.diff !== "unchanged" ? file.diff : null;
                    return (
                      <li
                        key={`${file.path}:${file.diff ?? "unchanged"}`}
                        className="flex flex-col gap-0.5 rounded-control bg-inset px-3 py-2 text-submeta shadow-hairline"
                        data-file-entry={file.path}
                        data-file-diff={file.diff ?? "unchanged"}
                      >
                        <div className="flex flex-wrap items-center gap-1.5">
                          <code className={cx("min-w-0 flex-1 truncate font-mono text-label text-ink", diffKind === "removed" && "line-through text-ink-3")}>
                            {file.path}
                          </code>
                          {diffKind && <Pill tone={DIFF_TONE[diffKind]}>{t(DIFF_KEY[diffKind])}</Pill>}
                          <span className="text-ink-3 tabular-nums">{formatByteSize(file.bytes)}</span>
                        </div>
                        <div className="font-mono text-submeta break-all text-ink-3 select-text">
                          {file.sha256}
                        </div>
                        {file.previous_sha256 && (
                          <div className="font-mono text-submeta break-all text-ink-3 select-text">
                            {t("extensions-webbundle.previous_sha", { sha: file.previous_sha256 })}
                          </div>
                        )}
                      </li>
                    );
                  })}
                </ul>
              )}
            </div>
          </Collapse>
        </div>
      </div>
    </section>
  );
}

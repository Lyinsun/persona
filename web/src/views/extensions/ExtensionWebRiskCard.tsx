import { useId, useMemo, useState } from "react";
import { t } from "../../i18n";
import {
  formatByteSize,
  highestFindingSeverity,
  summarizeBundleFiles,
  webBundlePublisherLabel,
  type StaticScanSeverity,
  type WebBundleFileDiffKind,
  type WebBundlePageStatus,
} from "../../lib/extension-web-bundle";
import { Button, Collapse, cx, Pill } from "../../ui/atoms";
import { Icon } from "../../ui/icons";
import { nameBesideTitle, navIcon } from "./ExtensionSlots";
import { NavPageIcon } from "./NavPageIcon";

export interface ExtensionWebRiskCardProps {
  status: WebBundlePageStatus;
  authorizing?: boolean;
  revoking?: boolean;
  error?: string | null;
  manager?: string;
  onAuthorize: () => void | Promise<void>;
  onSwitchToFallback?: () => void;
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

export function ExtensionWebRiskCard({
  status,
  authorizing = false,
  revoking = false,
  error = null,
  manager,
  onAuthorize,
  onSwitchToFallback,
}: ExtensionWebRiskCardProps) {
  const fileSummary = useMemo(() => summarizeBundleFiles(status.files), [status.files]);
  const maxSeverity = useMemo(() => highestFindingSeverity(status.static_findings), [status.static_findings]);

  const [scanOpen, setScanOpen] = useState(() => maxSeverity === "critical" || maxSeverity === "high");
  const [filesOpen, setFilesOpen] = useState(false);
  const scanPanelId = useId();
  const filesPanelId = useId();

  const subtitle = nameBesideTitle(status.extension_name, status.page_title);
  const publisherLabel = webBundlePublisherLabel(status);

  return (
    <section
      className="mx-auto w-full max-w-[760px] overflow-hidden rounded-card bg-surface shadow-card"
      data-extension-web-risk-card=""
      data-risk-state={status.state}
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
        {status.revoked && <Pill tone="orange">{t("extensions-webbundle.state_disabled")}</Pill>}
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
        {status.upgraded && !status.revoked && (
          <div className="rounded-control border border-line bg-orange-tint px-3.5 py-2.5 text-tree-row leading-relaxed text-ink" data-upgrade-banner="">
            <div className="flex items-center gap-1.5 font-medium text-orange">
              <Icon name="warning" size={13.5} stroke={2.1} className="shrink-0" />
              <span>{t("extensions-webbundle.upgrade_suspended_title")}</span>
            </div>
            <p className="mt-1 text-ink-2">{t("extensions-webbundle.upgrade_suspended_body")}</p>
          </div>
        )}

        <dl className="grid grid-cols-1 gap-3 rounded-control bg-inset px-3.5 py-3 text-label shadow-hairline sm:grid-cols-2">
          <div>
            <dt className="text-ink-2">{t("extensions-webbundle.tier_label")}</dt>
            <dd className="mt-0.5 font-medium text-ink" data-bundle-tier={status.tier}>
              {t(status.tier === "privileged" ? "extensions-webbundle.tier_privileged" : "extensions-webbundle.tier_static")}
            </dd>
          </div>
          <div className="min-w-0">
            <dt className="text-ink-2">{t("extensions-webbundle.allowed_actions_label")}</dt>
            <dd className="mt-0.5 wrap-anywhere font-medium text-ink" data-allowed-actions="">
              {status.allowed_actions.join(", ") || t("extensions-webbundle.allowed_actions_none")}
            </dd>
          </div>
          {status.confirm_actions?.length ? (
            <div className="min-w-0">
              <dt className="text-ink-2">{t("extensions-webbundle.confirm_actions_label")}</dt>
              <dd className="mt-0.5 wrap-anywhere font-medium text-ink">{status.confirm_actions.join(", ")}</dd>
            </div>
          ) : null}
          {status.destructive_actions?.length ? (
            <div className="min-w-0">
              <dt className="text-ink-2">{t("extensions-webbundle.destructive_actions_label")}</dt>
              <dd className="mt-0.5 wrap-anywhere font-medium text-red">{status.destructive_actions.join(", ")}</dd>
            </div>
          ) : null}
        </dl>

        <div className="flex flex-wrap items-center gap-2">
          <Button
            tone="primary"
            icon="check"
            className="min-h-11"
            busy={authorizing || revoking}
            disabled={status.state !== "reviewed_pending_owner" || authorizing || revoking}
            testId="ext-web-authorize-btn"
            onClick={onAuthorize}
          >
            {revoking ? t("extensions-webbundle.revoking") : authorizing ? t("extensions-webbundle.authorizing_cta")
              : t(status.revoked ? "extensions-webbundle.reenable_cta" : "extensions-webbundle.authorize_cta")}
          </Button>
          {status.fallback_ui && onSwitchToFallback && (
            <Button tone="quiet" icon="arrowRight" testId="ext-web-fallback-btn" onClick={onSwitchToFallback} className="min-h-11 sm:ml-auto">
              {t("extensions-webbundle.open_standard_view")}
            </Button>
          )}
        </div>

        {error && (
          <p className="rounded-control bg-red-tint px-3 py-2 text-label text-red shadow-hairline" role="alert">
            {error}
          </p>
        )}

        <div className="rounded-control border border-line">
          <button
            type="button"
            aria-expanded={scanOpen}
            aria-controls={scanPanelId}
            data-testid="ext-web-scan-toggle"
            onClick={() => setScanOpen((o) => !o)}
            className="flex min-h-11 w-full flex-wrap items-center gap-2 px-3.5 py-2.5 text-left text-tree-row font-medium text-ink transition-colors hover:bg-hover"
          >
            <Icon
              name="chevron"
              size={13}
              stroke={2.1}
              className={cx("shrink-0 text-ink-3 transition-transform duration-150", !scanOpen && "-rotate-90")}
            />
            <span className="flex-auto">{t("extensions-webbundle.static_scan_title")}</span>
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
            <span className="flex-auto">{t("extensions-webbundle.files_title")}</span>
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

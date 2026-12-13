// Unforgeable native host chrome and QuickJS sandbox for extension Web bundles (#22675):
//
// - Renders an unforgeable Persona identity header strip OUTSIDE the sandbox display frame showing the extension's
//   icon & name, verified market publisher badge (or prominent amber "Unsigned / Local" badge),
//   "Sandboxed Web View · Offline" indicator, optional fallback switch, and one-click "Disable / Revoke" control;
// - Runs the extension bundle strictly inside Persona's verified QuickJS Worker + fixed nonce srcdoc display frame
//   (lib/html-runtime/, sandbox="allow-scripts", zero external egress, zero cookies/tokens);
// - Clicking "Disable / Revoke" (or receiving an external state/digest change) immediately terminates the QuickJS
//   worker and tears down the display frame before the network round-trip completes;
// - Keeps the sandbox frame in its own isolated stacking context (`isolate overflow-hidden z-0`) so custom content
//   can never overlap app navigation, header chrome, or native confirmation dialogs.
import { useCallback, useEffect, useId, useLayoutEffect, useMemo, useRef, useState } from "react";
import { flushSync } from "react-dom";
import { currentLanguage, t } from "../../i18n";
import { errorText } from "../../lib/api";
import {
  actionBinding,
  canOwnerAuthorize,
  defaultWebBundleClient,
  deriveRiskGateState,
  isInvalidWebBundleReviewerError,
  isWebBundleUseRejected,
  reconcileReviewerSelection,
  serializeReviewerSelection,
  webBundlePublisherLabel,
  WEB_BUNDLE_GRANT_REVOKED,
  type ExtensionWebBundleClient,
  type WebBundlePageStatus,
  type WebBundlePayload,
  type WebBundleReviewerSelection,
} from "../../lib/extension-web-bundle";
import { runCard } from "../../lib/html-runtime/host";
import type { ActionPayload, ActionResult, StopReason } from "../../lib/html-runtime/protocol";
import { FRAME_SANDBOX } from "../../lib/html-runtime/sanitize";
import { defaultManager, messageManager } from "../../lib/manager-choice";
import { isResumed } from "../../lib/reconnect";
import { onHubEvent } from "../../lib/store";
import { Button, cx, Dialog, Loading, Pill, Spinner, toast } from "../../ui/atoms";
import { Icon } from "../../ui/icons";
import { nameBesideTitle, navIcon } from "./ExtensionSlots";
import { ExtensionWebRiskCard } from "./ExtensionWebRiskCard";
import { NavPageIcon } from "./NavPageIcon";

type SandboxPhase =
  | { kind: "loading" }
  | { kind: "running" }
  | { kind: "stopped"; reason: StopReason | "user" | "revoked" | "digest_mismatch" };

const STOP_REASON_KEY: Record<StopReason | "user" | "revoked" | "digest_mismatch", string> = {
  user: "extensions-webbundle.runtime_stopped_user",
  revoked: "extensions-webbundle.runtime_stopped_revoked",
  time: "extensions-webbundle.runtime_limit_time",
  memory: "extensions-webbundle.runtime_limit_memory",
  size: "extensions-webbundle.runtime_limit_size",
  crash: "extensions-webbundle.runtime_crash",
  digest_mismatch: "extensions-webbundle.payload_digest_mismatch",
};

export interface ExtensionWebBundleHostProps {
  status: WebBundlePageStatus;
  payload: WebBundlePayload;
  manager?: string;
  revoking?: boolean;
  /** Called immediately after tearing down the sandbox worker and display frame. */
  onRevoke: () => void | Promise<void>;
  onSwitchToFallback?: () => void;
  onUseRejected?: (grantId: string) => void;
  client?: ExtensionWebBundleClient;
  /** Optional custom worker factory for tests. */
  worker?: () => Worker;
  /** Optional height class override for embedded layouts (defaults to full flexible container). */
  className?: string;
}

export function ExtensionWebBundleHost({
  status,
  payload,
  manager,
  revoking = false,
  onRevoke,
  onSwitchToFallback,
  onUseRejected,
  client = defaultWebBundleClient,
  worker,
  className,
}: ExtensionWebBundleHostProps) {
  const frame = useRef<HTMLIFrameElement | null>(null);
  const [frameEl, setFrameEl] = useState<HTMLIFrameElement | null>(null);
  const setFrameRef = useCallback((el: HTMLIFrameElement | null) => {
    frame.current = el;
    setFrameEl(el);
  }, []);
  const run = useRef<{ stop: () => void; disarm: () => void } | null>(null);
  const mounted = useRef(true);

  const authorized = deriveRiskGateState(status) === "enabled";
  const digestMatches = Boolean(status.digest && payload.digest === status.digest && payload.revision === status.revision);

  const [phase, setPhase] = useState<SandboxPhase>(() => {
    if (!authorized) return { kind: "stopped", reason: "revoked" };
    if (!digestMatches) return { kind: "stopped", reason: "digest_mismatch" };
    return { kind: "loading" };
  });
  const [hasScriptError, setHasScriptError] = useState(false);
  const [runEpoch, setRunEpoch] = useState(0);
  const [confirmation, setConfirmation] = useState<{ action: string; destructive: boolean; finish: (accepted: boolean) => void }>();
  const confirmationDetails = useId();

  const handleAction = useCallback(async (action: string, payload: ActionPayload, signal: AbortSignal): Promise<ActionResult | false> => {
    const binding = actionBinding(status);
    if (!binding || signal.aborted || !status.allowed_actions.includes(action)) return false;
    const destructive = status.destructive_actions?.includes(action) ?? false;
    const requiresConfirmation = destructive || status.confirm_actions?.includes(action) === true;
    if (requiresConfirmation) {
      const confirmed = await new Promise<boolean>((resolve) => {
        const cancel = () => finish(false);
        const finish = (accepted: boolean) => {
          signal.removeEventListener("abort", cancel);
          setConfirmation(undefined);
          resolve(accepted);
        };
        signal.addEventListener("abort", cancel, { once: true });
        setConfirmation({ action, destructive, finish });
      });
      if (!confirmed || signal.aborted) return false;
    }
    try {
      return await client.invokeAction(status.extension_id, status.page_id, action, {
        ...binding, payload, confirmed: requiresConfirmation, signal, manager,
      });
    } catch (error) {
      if (!signal.aborted) {
        if (isWebBundleUseRejected(error)) onUseRejected?.(binding.grant_id);
        toast(errorText(error), "error");
      }
      return false;
    }
  }, [status, manager, client, onUseRejected]);
  const bridgeAction = actionBinding(status) ? handleAction : undefined;

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);

  const teardown = useCallback((reason: StopReason | "user" | "revoked" | "digest_mismatch") => {
    const active = run.current;
    run.current = null;
    if (active) {
      active.disarm();
      active.stop();
    }
    if (frame.current) {
      // Clear the display frame immediately so revoked content cannot linger visually.
      frame.current.srcdoc = "";
    }
    if (mounted.current) setPhase({ kind: "stopped", reason });
  }, []);

  const live = authorized && digestMatches && (phase.kind === "loading" || phase.kind === "running");

  // Re-evaluate sandbox eligibility whenever authorization, digest match, payload, or retry epoch changes.
  // Moving back to "loading" remounts the iframe so the runner effect below can restart QuickJS cleanly.
  useEffect(() => {
    if (!authorized) {
      teardown("revoked");
      return;
    }
    if (!digestMatches) {
      teardown("digest_mismatch");
      return;
    }
    setHasScriptError(false);
    setPhase((prev) => (prev.kind === "loading" ? prev : { kind: "loading" }));
  }, [authorized, digestMatches, payload.html, payload.assets, payload.digest, payload.revision, runEpoch, worker, teardown]);

  // Mount & start the QuickJS Worker runtime only when authorized, digest-verified, and the iframe is mounted.
  useLayoutEffect(() => {
    if (!live || !frameEl) return;

    let effectActive = true;
    const disarm = () => {
      effectActive = false;
    };
    const card = runCard({
      frame: frameEl,
      html: payload.html,
      profile: "extension_web",
      bundleAssets: payload.assets,
      bundleEntry: payload.entry,
      bundleResources: payload.resources,
      info: {
        width: Math.round(frameEl.clientWidth) || 720,
        height: Math.round(frameEl.clientHeight) || 520,
        dpr: typeof window !== "undefined" ? window.devicePixelRatio || 1 : 1,
        lang: currentLanguage(),
        dark: typeof document !== "undefined" && document.documentElement.classList.contains("dark"),
        profile: "extension_web",
        bridge: bridgeAction ? "extension_action" : "none",
      },
      onBridge: async () => false,
      onAction: bridgeAction,
      onState: (s) => {
        if (!effectActive) return;
        if (s.kind === "running") setPhase({ kind: "running" });
        else if (s.kind === "stopped") {
          run.current = null;
          setPhase({ kind: "stopped", reason: s.reason });
        }
      },
      onError: () => {
        if (effectActive) setHasScriptError(true);
      },
      ...(worker ? { worker } : {}),
    });
    let stopped = false;
    const stopOnce = () => {
      if (stopped) return;
      stopped = true;
      card.stop();
    };
    if (effectActive) {
      run.current = { stop: stopOnce, disarm };
    }

    return () => {
      effectActive = false;
      if (run.current?.stop === stopOnce) run.current = null;
      stopOnce();
      frameEl.srcdoc = "";
    };
  }, [live, frameEl, payload, runEpoch, worker, bridgeAction]);

  const handleRevoke = useCallback(() => {
    // Immediate local teardown before any network call: worker terminated and frame cleared at once.
    teardown("revoked");
    void onRevoke();
  }, [teardown, onRevoke]);

  const dark = typeof document !== "undefined" && document.documentElement.classList.contains("dark");
  const subtitle = nameBesideTitle(status.extension_name, status.page_title);
  const publisherLabel = webBundlePublisherLabel(status);
  const frameTitle = t("extensions-webbundle.frame_title", {
    extension: status.extension_name || status.extension_id,
    page: status.page_title || status.page_id,
  });

  return (
    <div
      className={cx("flex min-h-0 flex-1 flex-col overflow-hidden rounded-card bg-surface shadow-card", className)}
      data-extension-web-host=""
      data-sandbox-state={phase.kind}
      data-sandbox-reason={phase.kind === "stopped" ? phase.reason : undefined}
      data-extension-id={status.extension_id}
      data-page-id={status.page_id}
    >
      {/* Unforgeable native Persona identity bar strictly outside the sandbox frame */}
      <div
        className="relative z-10 flex shrink-0 flex-wrap items-center gap-x-2 gap-y-1.5 border-b border-line bg-surface px-3 py-1.5 sm:px-3.5"
        data-extension-web-chrome=""
      >
        <span className="flex size-6 shrink-0 items-center justify-center rounded-chip bg-field text-ink-2">
          <NavPageIcon
            icon={navIcon(status.icon)}
            navIconUrl={status.nav_icon_url}
            manager={manager}
            size={13}
            templateSize={14}
          />
        </span>

        <div className="flex min-w-0 items-center gap-1.5">
          <span className="truncate text-meta font-semibold text-ink" data-chrome-extension-name="">
            {status.extension_name}
          </span>
          {subtitle && (
            <span className="hidden truncate text-label text-ink-3 sm:inline">
              · {status.page_title}
            </span>
          )}
        </div>

        <Pill tone={status.publisher.verified ? "green" : "orange"}>
          <span className="inline-flex items-center gap-1" data-chrome-publisher-verified={status.publisher.verified ? "true" : "false"}>
            <Icon name={status.publisher.verified ? "check" : "warning"} size={10.5} stroke={2.2} className="shrink-0" />
            <span>{publisherLabel}</span>
          </span>
        </Pill>

        <Pill>
          <span className="inline-flex items-center gap-1" data-chrome-sandbox-badge="">
            <Icon name="lock" size={10.5} stroke={2.1} className="shrink-0" />
            <span>{t(status.tier === "static" ? "extensions-webbundle.sandbox_badge" : "extensions-webbundle.sandbox_badge_privileged")}</span>
          </span>
        </Pill>

        <span className="flex-1" />

        {status.fallback_ui && onSwitchToFallback && (
          <Button
            tone="quiet"
            size="sm"
            icon="arrowRight"
            testId="ext-web-chrome-fallback-btn"
            onClick={onSwitchToFallback}
          >
            <span className="truncate">{t("extensions-webbundle.standard_view")}</span>
          </Button>
        )}

        <Button
          tone="danger"
          size="sm"
          icon="shieldAlert"
          busy={revoking}
          disabled={revoking || (phase.kind === "stopped" && phase.reason === "revoked")}
          testId="ext-web-revoke-btn"
          onClick={handleRevoke}
        >
          <span className="truncate">
            {revoking ? t("extensions-webbundle.revoking") : t("extensions-webbundle.revoke_button")}
          </span>
        </Button>
      </div>

      {/* Strictly isolated sandbox viewport: cannot escape or stack above Persona chrome/dialogs */}
      <div className="relative isolate z-0 flex min-h-[300px] flex-1 flex-col overflow-hidden bg-page" data-extension-web-sandbox="">
        {live ? (
          <>
            {phase.kind === "loading" && (
              <div className="pointer-events-none absolute inset-0 z-10 flex items-center justify-center gap-2 bg-page/80 text-tree-row text-ink-3" role="status">
                <Spinner size={13} />
                <span>{t("extensions-webbundle.runtime_loading")}</span>
              </div>
            )}
            <iframe
              ref={setFrameRef}
              sandbox={FRAME_SANDBOX}
              referrerPolicy="no-referrer"
              title={frameTitle}
              style={{ colorScheme: dark ? "dark" : "light" }}
              className="block size-full min-h-0 flex-1 border-0 bg-transparent"
            />
          </>
        ) : (
          <div className="flex flex-1 flex-col items-center justify-center gap-3 px-6 py-10 text-center" role="status">
            <span className="flex size-10 items-center justify-center rounded-full bg-inset text-ink-3 shadow-hairline">
              <Icon name={phase.kind === "stopped" && phase.reason === "revoked" ? "lock" : "shieldAlert"} size={18} />
            </span>
            <p className="max-w-md text-meta leading-relaxed text-ink-2">
              {t(STOP_REASON_KEY[phase.kind === "stopped" ? phase.reason : !authorized ? "revoked" : "digest_mismatch"])}
            </p>
            <div className="flex flex-wrap items-center justify-center gap-2">
              {phase.kind === "stopped" && phase.reason !== "revoked" && phase.reason !== "digest_mismatch" && (
                <Button tone="secondary" size="sm" icon="retry" testId="ext-web-retry-btn" onClick={() => setRunEpoch((n) => n + 1)}>
                  <span className="truncate">{t("extensions-webbundle.runtime_retry")}</span>
                </Button>
              )}
              {status.fallback_ui && onSwitchToFallback && (
                <Button tone="quiet" size="sm" icon="arrowRight" onClick={onSwitchToFallback}>
                  <span className="truncate">{t("extensions-webbundle.open_standard_view")}</span>
                </Button>
              )}
            </div>
          </div>
        )}
      </div>

      {hasScriptError && live && (
        <p className="relative z-10 shrink-0 border-t border-line bg-surface px-4 py-1.5 text-submeta text-ink-3" role="status">
          {t("extensions-webbundle.runtime_error_line")}
        </p>
      )}
      <Dialog
        open={!!confirmation}
        onClose={() => confirmation?.finish(false)}
        title={t("extensions-webbundle.action_confirm_title")}
        describedBy={confirmationDetails}
        footer={<>
          <Button tone="secondary" className="min-h-11" onClick={() => confirmation?.finish(false)}>{t("common.cancel")}</Button>
          <Button tone={confirmation?.destructive ? "danger" : "primary"} className="min-h-11" onClick={() => confirmation?.finish(true)} testId="ext-web-confirm-action">
            {t("extensions-webbundle.action_confirm_button")}
          </Button>
        </>}
      >
        <p id={confirmationDetails} className="wrap-anywhere text-meta text-ink">
          {t("extensions-webbundle.action_confirm_body", { extension: status.extension_name, action: confirmation?.action ?? "" })}
        </p>
        {confirmation?.destructive && <p className="mt-2 text-meta text-ink-2">{t("extensions-webbundle.action_destructive")}</p>}
      </Dialog>
    </div>
  );
}

const REVIEW_POLL_MS = 2000;

export interface ExtensionWebBundleViewProps {
  extensionId: string;
  pageId: string;
  manager?: string;
  /** Optional pre-loaded status (skips initial fetch when provided). */
  initialStatus?: WebBundlePageStatus;
  /** Mockable API client adapter matching PR 2/3 endpoints. */
  client?: ExtensionWebBundleClient;
  fallbackUi?: string;
  icon?: string;
  navIconUrl?: string;
  onSwitchToFallback?: (fallbackUi: string) => void;
  onOpenReviewSession?: (sessionId: string, machineId?: string) => void;
  /** Signals whether the authorized sandbox host is actively mounted and should fill the available viewport. */
  onFullViewport?: (active: boolean) => void;
  worker?: () => Worker;
}

function withoutGrant(status: WebBundlePageStatus): WebBundlePageStatus {
  return { ...status, state: "reviewed_pending_owner",
    grant_id: undefined, authorized_at: undefined };
}

/** POST mutations omit `review_options` (populated on GET); preserve the last fetched options for the same page. */
function preserveReviewOptions(prev: WebBundlePageStatus | null, next: WebBundlePageStatus): WebBundlePageStatus {
  if (next.review_options !== undefined || !prev?.review_options) return next;
  if (prev.extension_id !== next.extension_id || prev.page_id !== next.page_id) return next;
  return { ...next, review_options: prev.review_options };
}

/**
 * Full stateful controller for a custom extension Web page:
 * fetches authoritative status, drives the 3-state Risk & Authorization Card until `enabled`,
 * loads the digest-bound bundle payload, mounts `ExtensionWebBundleHost`, and tears down immediately on revoke.
 */
export function ExtensionWebBundleView({
  extensionId,
  pageId,
  manager,
  initialStatus,
  client = defaultWebBundleClient,
  fallbackUi,
  icon,
  navIconUrl,
  onSwitchToFallback,
  onOpenReviewSession,
  onFullViewport,
  worker,
}: ExtensionWebBundleViewProps) {
  const [snapshot, setStatus] = useState<WebBundlePageStatus | null>(initialStatus ?? null);
  const [payload, setPayload] = useState<WebBundlePayload | null>(null);
  const [loading, setLoading] = useState(!initialStatus);
  const [busyAction, setBusyAction] = useState<"review" | "authorize" | null>(null);
  const [revoking, setRevoking] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [reload, setReload] = useState(0);
  const [revoked, setRevoked] = useState<ReadonlySet<string>>(() => new Set());
  const [pickedReviewer, setPickedReviewer] = useState<{
    pageKey: string;
    selection: WebBundleReviewerSelection;
  } | null>(null);
  const status = snapshot?.grant_id && revoked.has(snapshot.grant_id) ? withoutGrant(snapshot) : snapshot;
  const current = useRef(status);
  useLayoutEffect(() => { current.current = status; }, [status]);
  const targetRef = useRef({ active: true, key: `${extensionId}\0${pageId}\0${manager ?? ""}` });
  useEffect(() => {
    targetRef.current = { active: true, key: `${extensionId}\0${pageId}\0${manager ?? ""}` };
    return () => { targetRef.current.active = false; };
  }, [extensionId, pageId, manager]);

  const pageKey = status ? `${status.extension_id}\0${status.page_id}\0${status.digest}` : "";
  const selectedReviewer = useMemo(() => {
    const manual = pickedReviewer && pickedReviewer.pageKey === pageKey ? pickedReviewer.selection : undefined;
    return reconcileReviewerSelection(status?.review_options, manual);
  }, [status?.review_options, pickedReviewer, pageKey]);

  // Drop stale manual picks when the page/digest changes or the server removes the chosen provider.
  useEffect(() => {
    if (!pickedReviewer) return;
    const options = status?.review_options;
    const stillValid =
      pickedReviewer.pageKey === pageKey &&
      Boolean(options?.some((opt) => opt.provider === pickedReviewer.selection.provider));
    if (!stillValid) setPickedReviewer(null);
  }, [pickedReviewer, pageKey, status?.review_options]);

  const handleSelectReviewer = useCallback((reviewer: WebBundleReviewerSelection) => {
    if (!pageKey) return;
    const selection = serializeReviewerSelection(reviewer);
    if (!selection) return;
    setPickedReviewer({ pageKey, selection });
  }, [pageKey]);

  const handleResetReviewer = useCallback(() => {
    setPickedReviewer(null);
  }, []);

  const rememberRevocation = useCallback((grantId: string) => {
    setRevoked((seen) => seen.has(grantId) ? seen : new Set(seen).add(grantId));
  }, []);

  const pause = useCallback((grantId: string) => {
    const active = current.current;
    // Layout cleanup terminates the worker, aborts any confirmation and clears
    // the frame in the same delivery turn. A queued status also sees the revocation at render time.
    flushSync(() => {
      rememberRevocation(grantId);
      if (active?.grant_id !== grantId) return;
      setPayload(null);
      setReload((n) => n + 1);
    });
  }, [rememberRevocation]);

  useLayoutEffect(() => {
    const offRevoke = onHubEvent(WEB_BUNDLE_GRANT_REVOKED, (msg) => {
      if (messageManager(msg) === (manager ?? defaultManager()) && typeof msg.grant_id === "string") pause(msg.grant_id);
    });
    const offHello = onHubEvent("hello", (msg) => {
      if (isResumed(msg)) return;
      // The Hub may have missed sending a revocation while the socket was away.
      flushSync(() => {
        setPayload(null);
        setLoading(true);
        setReload((n) => n + 1);
      });
    });
    return () => { offRevoke(); offHello(); };
  }, [manager, pause]);

  const retry = () => {
    setLoading(true);
    setError(null);
    setReload((n) => n + 1);
  };

  // Load status on mount or target change.
  useEffect(() => {
    if (initialStatus && reload === 0) {
      setStatus(initialStatus);
      setLoading(false);
      return;
    }
    let cancelled = false;
    client
      .getStatus(extensionId, pageId, manager)
      .then((next) => {
        if (!cancelled) {
          setStatus(next);
          setError(null);
          setLoading(false);
        }
      })
      .catch((e: unknown) => {
        if (!cancelled) {
          setError(errorText(e));
          setLoading(false);
        }
      });
    return () => {
      cancelled = true;
    };
  }, [extensionId, pageId, manager, initialStatus, client, reload]);

  const gateState = status ? deriveRiskGateState(status) : null;

  // Poll server status while a restricted Agent review job is in flight.
  useEffect(() => {
    if (!status || gateState !== "reviewing") return;
    let cancelled = false;
    const timer = setInterval(() => {
      client
        .getStatus(extensionId, pageId, manager)
        .then((next) => {
          if (!cancelled) setStatus(next);
        })
        .catch(() => {
          /* keep polling cleanly until resolved or unmounted */
        });
    }, REVIEW_POLL_MS);
    return () => {
      cancelled = true;
      clearInterval(timer);
    };
  }, [gateState, extensionId, pageId, manager, client]);

  useEffect(() => {
    if (loading || revoking || !status || gateState !== "enabled") return;
    const controller = new AbortController();
    setError(null);
    client
      .loadBundle(extensionId, pageId, { digest: status.digest, manager, signal: controller.signal })
      .then((next) => {
        if (controller.signal.aborted) return;
        if (next.digest === status.digest && next.revision === status.revision) setPayload(next);
        else setError(t("extensions-webbundle.payload_digest_mismatch"));
      })
      .catch((e: unknown) => {
        if (controller.signal.aborted) return;
        if (status.grant_id && isWebBundleUseRejected(e)) pause(status.grant_id);
        setError(errorText(e));
      });
    return () => controller.abort();
  }, [status, gateState, extensionId, pageId, manager, client, revoking, loading, pause]);

  const handleStartReview = useCallback(async (reviewer?: WebBundleReviewerSelection) => {
    if (!status) return;
    const targetKey = `${extensionId}\0${pageId}\0${manager ?? ""}`;
    const chosen = serializeReviewerSelection(reviewer ?? selectedReviewer);
    setBusyAction("review");
    setError(null);
    try {
      const next = await client.startReview(extensionId, pageId, {
        digest: status.digest,
        revision: status.revision,
        manager,
        ...(chosen ? { reviewer: chosen } : {}),
      });
      setStatus((prev) => prev === snapshot ? preserveReviewOptions(prev, next) : prev);
    } catch (e: unknown) {
      if (isInvalidWebBundleReviewerError(e)) {
        setPickedReviewer(null);
        setError(t("extensions-webbundle.invalid_reviewer_error"));
        try {
          const refreshed = await client.getStatus(extensionId, pageId, manager);
          if (targetRef.current.active && targetRef.current.key === targetKey) {
            setStatus((prev) => prev === snapshot ? refreshed : prev);
          }
        } catch {
          // Keep the localized invalid-reviewer error visible even if the refresh fails.
        }
      } else {
        setError(errorText(e));
      }
    } finally {
      setBusyAction(null);
    }
  }, [status, snapshot, selectedReviewer, client, extensionId, pageId, manager]);

  const handleAuthorize = useCallback(async () => {
    if (!status || !canOwnerAuthorize(status)) return;
    setBusyAction("authorize");
    setError(null);
    try {
      const next = await client.authorize(extensionId, pageId, {
        digest: status.digest,
        revision: status.revision,
        manager,
      });
      setStatus((prev) => prev === snapshot ? preserveReviewOptions(prev, next) : prev);
    } catch (e: unknown) {
      setError(errorText(e));
    } finally {
      setBusyAction(null);
    }
  }, [status, snapshot, client, extensionId, pageId, manager]);

  const handleRevoke = useCallback(async () => {
    if (!status) return;
    setRevoking(true);
    setError(null);
    setPayload(null);
    setStatus(withoutGrant(status));
    try {
      const next = await client.revoke(extensionId, pageId, { digest: status.digest, revision: status.revision, manager });
      if (status.grant_id) rememberRevocation(status.grant_id);
      setStatus((prev) =>
        prev?.digest === status.digest && (!prev.grant_id || prev.grant_id === status.grant_id)
          ? preserveReviewOptions(prev, next)
          : prev,
      );
    } catch (e: unknown) {
      setError(errorText(e));
    } finally {
      setRevoking(false);
    }
  }, [status, client, extensionId, pageId, manager, rememberRevocation]);

  const fallback = fallbackUi ?? status?.fallback_ui;
  const switchToFallback = fallback && onSwitchToFallback ? () => onSwitchToFallback(fallback) : undefined;
  const presentation = useMemo(() => status ? {
    ...status, fallback_ui: fallback, icon: icon ?? status.icon, nav_icon_url: navIconUrl ?? status.nav_icon_url,
  } : null, [status, fallback, icon, navIconUrl]);
  const errorNotice = error && <>
    <p className="text-meta text-red" role="alert">{error}</p>
    <Button tone="secondary" size="sm" onClick={retry}>{t("extensions-webbundle.retry_status")}</Button>
  </>;
  const fallbackButton = switchToFallback && (
    <Button tone="quiet" size="sm" onClick={switchToFallback}>{t("extensions-webbundle.standard_view")}</Button>
  );
  const activeHost = Boolean(
    !loading &&
    presentation &&
    gateState === "enabled" &&
    !revoking &&
    payload &&
    payload.digest === presentation.digest &&
    payload.revision === presentation.revision,
  );
  useLayoutEffect(() => {
    onFullViewport?.(activeHost);
  }, [activeHost, onFullViewport]);
  useLayoutEffect(() => () => onFullViewport?.(false), [onFullViewport]);

  if (loading) {
    return (
      <div className="flex items-center justify-center py-12">
        <Loading label={t("extensions-webbundle.loading_status")} />
      </div>
    );
  }

  if (!presentation) {
    return (
      <div className="flex flex-col items-center justify-center gap-3 py-12">
        {errorNotice}
        {fallbackButton}
      </div>
    );
  }

  if (gateState === "enabled" && !revoking) {
    if (!payload || payload.digest !== presentation.digest || payload.revision !== presentation.revision) {
      return (
        <div className="flex flex-col items-center justify-center gap-3 py-12">
          {errorNotice || <Loading label={t("extensions-webbundle.runtime_loading")} />}
          {fallbackButton}
        </div>
      );
    }
    return (
      <ExtensionWebBundleHost
        key={presentation.grant_id}
        status={presentation}
        payload={payload}
        manager={manager}
        client={client}
        onUseRejected={pause}
        onRevoke={handleRevoke}
        onSwitchToFallback={switchToFallback}
        worker={worker}
      />
    );
  }

  return (
    <>
      <ExtensionWebRiskCard
        status={presentation}
        busyAction={revoking ? "authorize" : busyAction}
        error={error}
        manager={manager}
        selectedReviewer={selectedReviewer}
        onSelectReviewer={handleSelectReviewer}
        onResetReviewer={handleResetReviewer}
        onStartReview={handleStartReview}
        onAuthorize={handleAuthorize}
        onSwitchToFallback={switchToFallback}
        onOpenReviewSession={onOpenReviewSession}
      />
      {error && <Button tone="secondary" size="sm" onClick={retry}>{t("extensions-webbundle.retry_status")}</Button>}
    </>
  );
}

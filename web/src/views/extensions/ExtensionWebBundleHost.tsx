// Unforgeable native host chrome and QuickJS sandbox for extension Web bundles (#22675, #31301):
//
// - Renders an unforgeable Persona identity header strip OUTSIDE the sandbox display frame with a restrained three-tier
//   trust hierarchy (low-noise inline verification + icon disable for official signed bundles, distinct publisher badge
//   for third-party signed bundles, and prominent amber "Unsigned / Local" badge for unverified/local bundles),
//   subtle sandbox indicator, optional fallback switch, and one-click disable/revoke control;
// - Injects all 25 semantic `--p-*` Design Tokens on startup and observes live light/dark, tone, accent, extension
//   theme, and text-size changes via `observePageThemeTokens` -> `card.updateTheme` without reloading the worker or frame;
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
  defaultWebBundleClient,
  isWebBundleEnabled,
  isWebBundleUseRejected,
  webBundlePublisherLabel,
  WEB_BUNDLE_GRANT_REVOKED,
  type ExtensionWebBundleClient,
  type WebBundlePageStatus,
  type WebBundlePayload,
} from "../../lib/extension-web-bundle";
import { runCard } from "../../lib/html-runtime/host";
import type { ActionPayload, ActionResult, StopReason } from "../../lib/html-runtime/protocol";
import { FRAME_SANDBOX } from "../../lib/html-runtime/sanitize";
import { observePageThemeTokens, readPageThemeTokens } from "../../lib/html-runtime/theme-tokens";
import { defaultManager, messageManager } from "../../lib/manager-choice";
import { isResumed } from "../../lib/reconnect";
import { onHubEvent } from "../../lib/store";
import { Button, cx, Dialog, IconButton, Loading, Pill, Spinner, toast } from "../../ui/atoms";
import { Icon } from "../../ui/icons";
import { nameBesideTitle, navIcon } from "./ExtensionSlots";
import { ExtensionWebRiskCard } from "./ExtensionWebRiskCard";
import { NavPageIcon } from "./NavPageIcon";

type SandboxPhase =
  | { kind: "loading" }
  | { kind: "running" }
  | { kind: "stopped"; reason: StopReason | "user" | "revoked" | "digest_mismatch" };

type ChromeTrustTier = "official" | "third_party" | "unsigned";

function resolveChromeTrustTier(status: WebBundlePageStatus): ChromeTrustTier {
  if (status.provenance === "official_signed") return "official";
  if (status.provenance === "third_party_signed") return "third_party";
  if (status.provenance === "unsigned" || !status.publisher.verified) return "unsigned";
  return "official";
}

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

  const authorized = isWebBundleEnabled(status);
  const digestMatches = Boolean(status.digest && payload.digest === status.digest && payload.revision === status.revision);

  const [phase, setPhase] = useState<SandboxPhase>(() => {
    if (!authorized) return { kind: "stopped", reason: "revoked" };
    if (!digestMatches) return { kind: "stopped", reason: "digest_mismatch" };
    return { kind: "loading" };
  });
  const [hasScriptError, setHasScriptError] = useState(false);
  const [runEpoch, setRunEpoch] = useState(0);
  const [dark, setDark] = useState(() => readPageThemeTokens().dark);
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
    const initialTheme = readPageThemeTokens();
    setDark(initialTheme.dark);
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
        dark: initialTheme.dark,
        profile: "extension_web",
        bridge: bridgeAction ? "extension_action" : "none",
      },
      themeVars: initialTheme.vars,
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
    let initialEmit = true;
    const stopTheme = observePageThemeTokens((snap) => {
      if (!effectActive) return;
      if (initialEmit) {
        initialEmit = false;
        return;
      }
      setDark(snap.dark);
      card.updateTheme?.(snap.dark, snap.vars);
    });
    let stopped = false;
    const stopOnce = () => {
      if (stopped) return;
      stopped = true;
      stopTheme();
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

  const subtitle = nameBesideTitle(status.extension_name, status.page_title);
  const publisherLabel = webBundlePublisherLabel(status);
  const trustTier = resolveChromeTrustTier(status);
  const isOfficial = trustTier === "official";
  const isUnsigned = trustTier === "unsigned";
  const sandboxBadgeLabel = t(status.tier === "static" ? "extensions-webbundle.sandbox_badge" : "extensions-webbundle.sandbox_badge_privileged");
  const revokeLabel = revoking ? t("extensions-webbundle.revoking") : t("extensions-webbundle.revoke_button");
  const disableShortLabel = revoking ? t("extensions-webbundle.revoking") : t("extensions-webbundle.disable_button");
  const revokeDisabled = revoking || (phase.kind === "stopped" && phase.reason === "revoked");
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
        className={cx(
          "relative z-10 flex min-h-10 shrink-0 items-center gap-2 border-b border-line px-3 py-1.5 sm:px-3.5",
          isUnsigned ? "bg-inset" : "bg-surface",
        )}
        data-extension-web-chrome=""
        data-chrome-trust={trustTier}
      >
        <div className="flex min-w-0 flex-1 items-center gap-2">
          <span className="flex size-6 shrink-0 items-center justify-center rounded-chip bg-field text-ink-2">
            <NavPageIcon
              icon={navIcon(status.icon)}
              navIconUrl={status.nav_icon_url}
              manager={manager}
              size={13}
              templateSize={14}
            />
          </span>

          <div className="flex min-w-0 max-w-36 shrink-0 items-baseline gap-1.5 sm:max-w-none sm:shrink">
            <span className="truncate text-tree-row font-semibold text-ink" data-chrome-extension-name="">
              {status.extension_name}
            </span>
            {subtitle && (
              <span className="hidden truncate text-label text-ink-3 md:inline">
                · {status.page_title}
              </span>
            )}
          </div>

          {isOfficial ? (
            <span
              className="inline-flex min-w-0 items-center gap-1 text-submeta text-ink-3"
              title={publisherLabel}
              data-chrome-publisher-verified="true"
            >
              <Icon name="check" size={11.5} stroke={2.4} className="shrink-0 text-green" />
              <span className="truncate">{publisherLabel}</span>
            </span>
          ) : isUnsigned ? (
            <Pill tone="orange" className="min-w-0 max-w-full" title={publisherLabel}>
              <span className="inline-flex min-w-0 items-center gap-1" data-chrome-publisher-verified="false">
                <Icon name="warning" size={10.5} stroke={2.2} className="shrink-0" />
                <span className="truncate">{publisherLabel}</span>
              </span>
            </Pill>
          ) : (
            <Pill tone="outline" className="min-w-0 max-w-full bg-inset text-ink-2" title={publisherLabel}>
              <span className="inline-flex min-w-0 items-center gap-1" data-chrome-publisher-verified="true">
                <Icon name="shield" size={10.5} stroke={2.1} className="shrink-0 text-ink-3" />
                <span className="truncate">{publisherLabel}</span>
              </span>
            </Pill>
          )}

          <span
            className="sr-only shrink-0 items-center gap-1 text-submeta text-ink-3 sm:not-sr-only sm:inline-flex"
            title={sandboxBadgeLabel}
            data-chrome-sandbox-badge=""
          >
            <span aria-hidden="true" className="hidden text-line-strong lg:inline">|</span>
            <Icon name="lock" size={11} stroke={2.1} className="shrink-0" />
            <span className="sr-only lg:not-sr-only">{sandboxBadgeLabel}</span>
          </span>
        </div>

        <div className="flex shrink-0 items-center gap-1">
          {status.fallback_ui && onSwitchToFallback && (
            <Button
              tone="quiet"
              size="sm"
              icon="arrowRight"
              testId="ext-web-chrome-fallback-btn"
              aria-label={t("extensions-webbundle.standard_view")}
              title={t("extensions-webbundle.standard_view")}
              className="touch-hit px-2 text-ink-2 sm:px-2.5"
              onClick={onSwitchToFallback}
            >
              <span className="sr-only sm:not-sr-only sm:truncate">{t("extensions-webbundle.standard_view")}</span>
            </Button>
          )}

          {isOfficial ? (
            revoking ? (
              <Button
                tone="quiet"
                size="sm"
                busy
                disabled
                testId="ext-web-revoke-btn"
                aria-label={revokeLabel}
                title={revokeLabel}
                className="touch-hit w-7 px-0"
              >
                <span className="sr-only">{revokeLabel}</span>
              </Button>
            ) : (
              <IconButton
                icon="power"
                label={revokeLabel}
                title={revokeLabel}
                size={28}
                iconSize={14}
                disabled={revokeDisabled}
                testId="ext-web-revoke-btn"
                className="enabled:hover:bg-danger-wash enabled:hover:text-red"
                onClick={handleRevoke}
              />
            )
          ) : (
            <Button
              tone={isUnsigned ? "secondary" : "quiet"}
              size="sm"
              icon="power"
              busy={revoking}
              disabled={revokeDisabled}
              testId="ext-web-revoke-btn"
              aria-label={revokeLabel}
              title={revokeLabel}
              className={cx(
                "touch-hit px-2 sm:px-2.5",
                isUnsigned
                  ? "text-red enabled:hover:bg-danger-wash"
                  : "text-ink-2 enabled:hover:bg-danger-wash enabled:hover:text-red",
              )}
              onClick={handleRevoke}
            >
              <span className="truncate">{disableShortLabel}</span>
            </Button>
          )}
        </div>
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

export interface ExtensionWebBundleViewProps {
  extensionId: string;
  pageId: string;
  manager?: string;
  /** Optional pre-loaded status (skips initial fetch when provided). */
  initialStatus?: WebBundlePageStatus;
  client?: ExtensionWebBundleClient;
  fallbackUi?: string;
  icon?: string;
  navIconUrl?: string;
  onSwitchToFallback?: (fallbackUi: string) => void;
  /** Signals whether the authorized sandbox host is actively mounted and should fill the available viewport. */
  onFullViewport?: (active: boolean) => void;
  worker?: () => Worker;
}

function withoutGrant(status: WebBundlePageStatus): WebBundlePageStatus {
  return { ...status, state: "reviewed_pending_owner", revoked: true,
    grant_id: undefined, authorized_at: undefined };
}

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
  onFullViewport,
  worker,
}: ExtensionWebBundleViewProps) {
  const [snapshot, setStatus] = useState<WebBundlePageStatus | null>(initialStatus ?? null);
  const [payload, setPayload] = useState<WebBundlePayload | null>(null);
  const [loading, setLoading] = useState(!initialStatus);
  const [authorizing, setAuthorizing] = useState(false);
  const [revoking, setRevoking] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [reload, setReload] = useState(0);
  const [revoked, setRevoked] = useState<ReadonlySet<string>>(() => new Set());
  const status = snapshot?.grant_id && revoked.has(snapshot.grant_id) ? withoutGrant(snapshot) : snapshot;
  const current = useRef(status);
  useLayoutEffect(() => { current.current = status; }, [status]);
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

  const enabled = status && isWebBundleEnabled(status);

  useEffect(() => {
    if (loading || revoking || !status || !enabled) return;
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
  }, [status, enabled, extensionId, pageId, manager, client, revoking, loading, pause]);

  const handleAuthorize = useCallback(async () => {
    if (status?.state !== "reviewed_pending_owner") return;
    setAuthorizing(true);
    setError(null);
    try {
      const next = await client.authorize(extensionId, pageId, {
        digest: status.digest,
        revision: status.revision,
        manager,
      });
      setStatus((prev) => prev === snapshot ? next : prev);
    } catch (e: unknown) {
      setError(errorText(e));
    } finally {
      setAuthorizing(false);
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
          ? next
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
    enabled &&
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

  if (enabled && !revoking) {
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
        authorizing={authorizing}
        revoking={revoking}
        error={error}
        manager={manager}
        onAuthorize={handleAuthorize}
        onSwitchToFallback={switchToFallback}
      />
      {error && <Button tone="secondary" size="sm" onClick={retry}>{t("extensions-webbundle.retry_status")}</Button>}
    </>
  );
}

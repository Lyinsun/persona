// Emergency / urgent call settings rows (Settings › Notifications):
// master switch (default off), ring computers too, per-trigger switches (Feishu oncall built now;
// structured as an extensible list so future triggers like agent_stuck plug in cleanly),
// trusted oncall bot source selection (pre-filled from recently observed P0/P1 bots),
// push-before-calling window (2-5 min, default 3), oncall P0 quiet-hours override (default off),
// daily cap (1-10, default 3), call quiet hours (default unset), and auto-tightening notices with per-record Undo.
import { useEffect, useRef, useState } from "react";
import { t } from "../../i18n";
import { api } from "../../lib/api";
import { Button, cx } from "../../ui/atoms";
import { Group, Row, settingsFieldClass, Switch } from "./SettingsParts";

export type UrgentTriggerID = "oncall";

export interface UrgentTriggerConfig {
  enabled: boolean;
  push_window_minutes?: number;
  min_severity?: "P0" | "P1";
  trusted_senders?: string[];
  trusted_chats?: string[];
}

export interface OncallSourceCandidate {
  sender_app: string;
  sender_name?: string;
  chat_id?: string;
  chat_name?: string;
}

export interface UrgentAutoTightenRecord {
  id?: string;
  rule_id: string;
  change:
    | "severity_p0_only"
    | "push_window_extended"
    | "quiet_override_off"
    | "trigger_disabled"
    | "rule_disabled";
  applied_at: string;
  previous_min_severity?: string;
  current_min_severity?: string;
  previous_push_window_minutes?: number;
  current_push_window_minutes?: number;
}

export interface UrgentCallSettingsData extends Record<string, unknown> {
  enabled?: boolean;
  ring_computers?: boolean;
  daily_cap?: number;
  quiet?: { start: string; end: string } | null;
  retry_minutes?: number;
  triggers?: Partial<Record<UrgentTriggerID, UrgentTriggerConfig>>;
  oncall_p0_break_quiet?: boolean;
  auto_tightenings?: UrgentAutoTightenRecord[];
}

interface UrgentCallSettingsResponse {
  settings?: UrgentCallSettingsData;
  today?: number;
  can_write?: boolean;
  oncall_candidates?: OncallSourceCandidate[];
}

const DEFAULT_CALL_QUIET = { start: "23:00", end: "07:00" };
const PUSH_WINDOW_OPTIONS = [2, 3, 4, 5] as const;

/** Structured trigger registry so additional triggers (such as agent_stuck) can be added without reworking the UI. */
const CALL_TRIGGERS: readonly {
  id: UrgentTriggerID;
  labelKey: string;
  hintKey: string;
}[] = [
  {
    id: "oncall",
    labelKey: "settings-notifications.urgent_trigger_oncall",
    hintKey: "settings-notifications.urgent_trigger_oncall_hint",
  },
];

function tightenDescription(rec: UrgentAutoTightenRecord): string {
  switch (rec.change) {
    case "severity_p0_only":
      return t("settings-notifications.urgent_tighten_severity_p0_only");
    case "push_window_extended":
      return t("settings-notifications.urgent_tighten_push_window_extended", {
        minutes: rec.current_push_window_minutes ?? 4,
      });
    case "quiet_override_off":
      return t("settings-notifications.urgent_tighten_quiet_override_off");
    case "trigger_disabled":
      return t("settings-notifications.urgent_tighten_trigger_disabled");
    default:
      return t("settings-notifications.urgent_tighten_rule_disabled");
  }
}

function validUrgentSettings(v: unknown): v is UrgentCallSettingsData {
  if (!v || typeof v !== "object" || Array.isArray(v)) return false;
  const s = v as UrgentCallSettingsData;
  return typeof s.ring_computers === "boolean" || typeof s.enabled === "boolean";
}

export function UrgentCallSettingsRows({ compactHint, wrapGroup }: { compactHint?: boolean; wrapGroup?: boolean }) {
  const [data, setData] = useState<{
    settings: UrgentCallSettingsData;
    today: number;
    candidates: OncallSourceCandidate[];
  } | null>(null);
  const [saving, setSaving] = useState(false);
  const [customSource, setCustomSource] = useState("");
  const mountedRef = useRef(true);
  const savingRef = useRef(false);

  useEffect(() => {
    mountedRef.current = true;
    let live = true;
    api<UrgentCallSettingsResponse>("/assistant/urgent-call").then(
      (r) => {
        if (!live || !r || typeof r !== "object" || r.can_write === false || !validUrgentSettings(r.settings)) {
          return;
        }
        setData({
          settings: r.settings,
          today: typeof r.today === "number" ? r.today : 0,
          candidates: Array.isArray(r.oncall_candidates) ? r.oncall_candidates : [],
        });
      },
      () => {},
    );
    return () => {
      live = false;
      mountedRef.current = false;
    };
  }, []);

  if (!data) return null;
  const { settings, today, candidates } = data;
  const hasFullSettings = typeof settings.enabled === "boolean";
  const masterOn = settings.enabled === true;
  const oncallCfg: UrgentTriggerConfig = {
    enabled: settings.triggers?.oncall?.enabled === true,
    push_window_minutes: settings.triggers?.oncall?.push_window_minutes ?? 3,
    min_severity: settings.triggers?.oncall?.min_severity ?? "P1",
    trusted_senders: settings.triggers?.oncall?.trusted_senders ?? [],
    trusted_chats: settings.triggers?.oncall?.trusted_chats ?? [],
  };
  const trustedSenders = oncallCfg.trusted_senders ?? [];
  const quiet = settings.quiet ?? null;
  const dailyCap = settings.daily_cap ?? 3;
  const tightenings = settings.auto_tightenings ?? [];

  // Deduplicated selectable bot list: observed P0/P1 bot candidates plus any already-trusted IDs.
  const sourceOptions: { id: string; label: string }[] = [];
  const seenSources = new Set<string>();
  for (const c of candidates) {
    const id = c.sender_app?.trim();
    if (!id || seenSources.has(id)) continue;
    seenSources.add(id);
    const label = c.sender_name ? `${c.sender_name} (${id})` : id;
    sourceOptions.push({ id, label });
  }
  for (const id of trustedSenders) {
    const trimmed = id.trim();
    if (!trimmed || seenSources.has(trimmed)) continue;
    seenSources.add(trimmed);
    sourceOptions.push({ id: trimmed, label: trimmed });
  }

  const put = async (next: UrgentCallSettingsData) => {
    if (savingRef.current) return;
    savingRef.current = true;
    setSaving(true);
    try {
      const r = await api<UrgentCallSettingsResponse>("/assistant/urgent-call", {
        method: "PUT",
        json: next,
      });
      if (!mountedRef.current) return;
      if (r && typeof r === "object" && validUrgentSettings(r.settings)) {
        setData({
          settings: r.settings,
          today: typeof r.today === "number" ? r.today : today,
          candidates: Array.isArray(r.oncall_candidates) ? r.oncall_candidates : candidates,
        });
      }
    } catch {
      // Keep the saved state displayed.
    } finally {
      savingRef.current = false;
      if (mountedRef.current) setSaving(false);
    }
  };

  const undoTighten = async (rec: UrgentAutoTightenRecord) => {
    if (savingRef.current) return;
    savingRef.current = true;
    setSaving(true);
    try {
      const r = await api<UrgentCallSettingsResponse>("/assistant/urgent-call/undo-tighten", {
        method: "POST",
        json: { ...(rec.id ? { id: rec.id } : {}), rule_id: rec.rule_id },
      });
      if (!mountedRef.current) return;
      if (r && typeof r === "object" && validUrgentSettings(r.settings)) {
        setData({
          settings: r.settings,
          today: typeof r.today === "number" ? r.today : today,
          candidates: Array.isArray(r.oncall_candidates) ? r.oncall_candidates : candidates,
        });
      }
    } catch {
      // Keep current state on transient failure.
    } finally {
      savingRef.current = false;
      if (mountedRef.current) setSaving(false);
    }
  };

  const updateTrigger = (id: UrgentTriggerID, patch: Partial<UrgentTriggerConfig>) => {
    const base = id === "oncall" ? oncallCfg : { enabled: false };
    void put({
      ...settings,
      triggers: {
        ...(settings.triggers ?? {}),
        [id]: { ...base, ...patch },
      },
    });
  };

  const toggleTrustedSender = (senderID: string, checked: boolean) => {
    const next = checked
      ? Array.from(new Set([...trustedSenders, senderID]))
      : trustedSenders.filter((x) => x !== senderID);
    updateTrigger("oncall", { trusted_senders: next });
  };

  const addCustomSender = () => {
    const trimmed = customSource.trim();
    if (!trimmed) return;
    setCustomSource("");
    toggleTrustedSender(trimmed, true);
  };

  const rows = (
    <>
      {hasFullSettings && (
        <Row
          icon="call"
          anchor="notify-urgent-enabled"
          label={t("settings-notifications.urgent_master")}
          hint={t("settings-notifications.urgent_master_hint")}
          wrapHint
        >
          <Switch
            on={masterOn}
            onChange={(enabled) => void put({ ...settings, enabled })}
            disabled={saving}
            label={t("settings-notifications.urgent_master")}
          />
        </Row>
      )}

      {typeof settings.ring_computers === "boolean" && (
        <Row
          icon="call"
          anchor="notify-urgent-computers"
          label={t("settings-notifications.urgent_computers")}
          hint={compactHint ? t("settings-v2.notify_urgent_hint") : undefined}
          wrapHint={compactHint}
        >
          <Switch
            on={settings.ring_computers === true}
            onChange={(on) => void put({ ...settings, ring_computers: on })}
            disabled={saving}
            label={t("settings-notifications.urgent_computers")}
          />
        </Row>
      )}

      {hasFullSettings && masterOn && (
        <>
          {CALL_TRIGGERS.map((trigger) => {
            const cfg = trigger.id === "oncall" ? oncallCfg : { enabled: false };
            return (
              <Row
                key={trigger.id}
                icon="bell"
                anchor={`notify-urgent-trigger-${trigger.id}`}
                label={t(trigger.labelKey)}
                hint={t(trigger.hintKey)}
                wrapHint
              >
                <Switch
                  on={cfg.enabled}
                  onChange={(enabled) => updateTrigger(trigger.id, { enabled })}
                  disabled={saving}
                  label={t(trigger.labelKey)}
                />
              </Row>
            );
          })}

          {oncallCfg.enabled && (
            <>
              <div
                data-row=""
                data-settings-row="notify-urgent-oncall-sources"
                className="flex flex-col gap-2 px-4 py-2.5"
              >
                <div className="min-w-0">
                  <div data-row-label="" className="text-meta text-ink">
                    {t("settings-notifications.urgent_oncall_sources")}
                  </div>
                  <div data-row-hint="" className="mt-0.5 text-submeta text-ink-3">
                    {t("settings-notifications.urgent_oncall_sources_hint")}
                  </div>
                </div>
                {trustedSenders.length === 0 && (
                  <div data-testid="urgent-oncall-sources-empty" className="text-submeta text-orange">
                    {t("settings-notifications.urgent_oncall_sources_empty")}
                  </div>
                )}
                {sourceOptions.length > 0 && (
                  <div className="flex flex-col gap-1.5">
                    {sourceOptions.map((opt) => {
                      const checked = trustedSenders.includes(opt.id);
                      return (
                        <label key={opt.id} className="flex items-center gap-2 text-meta text-ink">
                          <input
                            type="checkbox"
                            checked={checked}
                            disabled={saving}
                            data-testid={`urgent-oncall-source-${opt.id}`}
                            onChange={(e) => toggleTrustedSender(opt.id, e.target.checked)}
                          />
                          <span className="truncate">{opt.label}</span>
                        </label>
                      );
                    })}
                  </div>
                )}
                <div className="flex items-center gap-2">
                  <input
                    type="text"
                    value={customSource}
                    disabled={saving}
                    onChange={(e) => setCustomSource(e.target.value)}
                    onKeyDown={(e) => {
                      if (e.key === "Enter") addCustomSender();
                    }}
                    placeholder={t("settings-notifications.urgent_oncall_source_placeholder")}
                    aria-label={t("settings-notifications.urgent_oncall_source_placeholder")}
                    data-testid="urgent-oncall-source-input"
                    className={cx(settingsFieldClass, "flex-1")}
                  />
                  <Button
                    tone="secondary"
                    size="sm"
                    disabled={saving || !customSource.trim()}
                    testId="urgent-oncall-source-add"
                    onClick={addCustomSender}
                  >
                    {t("settings-notifications.urgent_oncall_source_add")}
                  </Button>
                </div>
              </div>

              <Row
                anchor="notify-urgent-oncall-window"
                label={t("settings-notifications.urgent_oncall_window")}
                hint={t("settings-notifications.urgent_oncall_window_hint")}
                wrapHint
              >
                <select
                  aria-label={t("settings-notifications.urgent_oncall_window")}
                  className={settingsFieldClass}
                  value={oncallCfg.push_window_minutes ?? 3}
                  disabled={saving}
                  onChange={(e) => updateTrigger("oncall", { push_window_minutes: Number(e.target.value) })}
                >
                  {PUSH_WINDOW_OPTIONS.map((m) => (
                    <option key={m} value={m}>
                      {t("settings-notifications.minutes", { count: m })}
                    </option>
                  ))}
                </select>
              </Row>

              <Row
                anchor="notify-urgent-oncall-severity"
                label={t("settings-notifications.urgent_oncall_severity")}
              >
                <select
                  aria-label={t("settings-notifications.urgent_oncall_severity")}
                  className={settingsFieldClass}
                  value={oncallCfg.min_severity ?? "P1"}
                  disabled={saving}
                  onChange={(e) =>
                    updateTrigger("oncall", { min_severity: e.target.value === "P0" ? "P0" : "P1" })
                  }
                >
                  <option value="P1">{t("settings-notifications.urgent_oncall_severity_p1")}</option>
                  <option value="P0">{t("settings-notifications.urgent_oncall_severity_p0")}</option>
                </select>
              </Row>

              <Row
                icon="moon"
                anchor="notify-urgent-oncall-p0-quiet"
                label={t("settings-notifications.urgent_oncall_p0_quiet")}
                hint={t("settings-notifications.urgent_oncall_p0_quiet_hint")}
                wrapHint
              >
                <Switch
                  on={settings.oncall_p0_break_quiet === true}
                  onChange={(on) => void put({ ...settings, oncall_p0_break_quiet: on })}
                  disabled={saving}
                  label={t("settings-notifications.urgent_oncall_p0_quiet")}
                />
              </Row>
            </>
          )}

          <Row
            anchor="notify-urgent-daily-cap"
            label={t("settings-notifications.urgent_daily_cap")}
            hint={t("settings-notifications.urgent_daily_cap_hint", { cap: dailyCap, today })}
            wrapHint
          >
            <select
              aria-label={t("settings-notifications.urgent_daily_cap")}
              className={settingsFieldClass}
              value={dailyCap}
              disabled={saving}
              onChange={(e) => void put({ ...settings, daily_cap: Number(e.target.value) })}
            >
              {[1, 2, 3, 4, 5, 6, 7, 8, 9, 10].map((n) => (
                <option key={n} value={n}>
                  {n}
                </option>
              ))}
            </select>
          </Row>

          <Row
            icon="moon"
            anchor="notify-urgent-quiet"
            label={t("settings-notifications.urgent_quiet")}
            hint={t("settings-notifications.urgent_quiet_hint")}
            wrapHint
          >
            <Switch
              on={quiet !== null}
              onChange={(on) => void put({ ...settings, quiet: on ? DEFAULT_CALL_QUIET : null })}
              disabled={saving}
              label={t("settings-notifications.urgent_quiet")}
            />
          </Row>

          {quiet !== null && (
            <>
              <Row label={t("settings-notifications.quiet_start")} anchor="notify-urgent-quiet-start">
                <input
                  type="time"
                  className={cx(settingsFieldClass, "sv2-time-field")}
                  aria-label={`${t("settings-notifications.urgent_quiet")} ${t("settings-notifications.quiet_start")}`}
                  value={quiet.start}
                  disabled={saving}
                  onChange={(e) =>
                    e.target.value &&
                    void put({ ...settings, quiet: { ...quiet, start: e.target.value.slice(0, 5) } })
                  }
                />
              </Row>
              <Row label={t("settings-notifications.quiet_end")} anchor="notify-urgent-quiet-end">
                <input
                  type="time"
                  className={cx(settingsFieldClass, "sv2-time-field")}
                  aria-label={`${t("settings-notifications.urgent_quiet")} ${t("settings-notifications.quiet_end")}`}
                  value={quiet.end}
                  disabled={saving}
                  onChange={(e) =>
                    e.target.value &&
                    void put({ ...settings, quiet: { ...quiet, end: e.target.value.slice(0, 5) } })
                  }
                />
              </Row>
            </>
          )}

          {tightenings.map((rec, idx) => {
            const key = rec.id || `${rec.rule_id}-${idx}`;
            return (
              <Row
                key={`${key}-${rec.applied_at}`}
                anchor={`notify-urgent-tighten-${key}`}
                label={t("settings-notifications.urgent_auto_tightened", { detail: tightenDescription(rec) })}
              >
                <Button
                  tone="secondary"
                  size="sm"
                  disabled={saving}
                  testId={`urgent-undo-tighten-${rec.id || rec.rule_id}`}
                  onClick={() => void undoTighten(rec)}
                >
                  {t("settings-notifications.urgent_undo")}
                </Button>
              </Row>
            );
          })}
        </>
      )}
    </>
  );
  if (wrapGroup) {
    return (
      <Group title={t("settings-notifications.urgent_title")} anchor="urgent">
        {rows}
      </Group>
    );
  }
  return rows;
}

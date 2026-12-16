// Settings › Labs (#9877, docs/web/web.md "Labs") admits a temporary trial or a stable/new implementation choice.
// Start with the stable default, and keep a lossless rollback for at least one stable release after the default flips.
// Link a tracking issue with a plan to graduate or remove the trial.
// Put permanent module switches in General and other lasting preferences in their owning category. Keep irreversible
// changes, internal debug controls and placeholder demos out of Labs. ConfigurationForm draws each trial's source.
import { lazy, Suspense, useEffect, useLayoutEffect, useState, useSyncExternalStore } from "react";
import { t } from "../../i18n";
import { BASE } from "../../lib/base";
import { navigate } from "../../lib/router";
import type { ConfigurationDocument, ConfigurationGroup, ConfigurationSource } from "../../lib/configuration/contract";
import { ConfigurationController, type FormState } from "../../lib/configuration/controller";
import type { ConfigurationGuidance } from "../../lib/configuration/guidance";
import { ASSISTANT_LABS, TERMINAL_LABS_ID, TERMINAL_LOCAL_OUTPUT_LABS_ID, unseenLabs, visibleLabs, type LabId } from "../../lib/labs-catalog";
import { labsProfileMatches, useLabsInputs } from "../../lib/labs-seen";
import { markLabsSeen } from "../../lib/labs-seen-write";
import { agentsHighlightsLabsSource } from "../../lib/labs-agents-highlights";
import { KB_TOPIC_TREE_ID, kbTopicTreeLabsSource } from "../../lib/labs-kb-topic-tree";
import { collaborationRolesSettingsHref, collaborationWorkspaceLabsSource } from "../../lib/labs-collaboration-workspace";
import { coveredByTaskLabsSource } from "../../lib/labs-covered-by-task";
import { sidebarKeepPlaceLabsSource } from "../../lib/labs-sidebar-keep-place";
import { codeProjectsLabsSource } from "../../lib/labs-code-projects";
import { SIDEBAR_DERIVED_NAV_ID, sidebarDerivedNavLabsSource } from "../../lib/labs-sidebar-derived-nav";
import { verifyDrawerLabsSource } from "../../lib/labs-verify-drawer";
import { uiLabSource } from "../../lib/ui-lab-source";
import { todoDetailLayoutLabsSource } from "../../lib/labs-todo-detail-layout";
import { reviewReportLabsSource } from "../../lib/labs-review-report";
import { sessionInsightsLabsSource } from "../../lib/labs-session-insights";
import { GRAPH_NARROW_ID, graphNarrowLabsSource } from "../../lib/labs-graph-narrow";
import { readableWorkRowsLabsSource } from "../../lib/labs-readable-work-rows";
import { timelineHighlightsLabsSource } from "../../lib/labs-timeline-highlights";
import { mainContextMenuLabsSource } from "../../lib/labs-main-context-menu";
import { normalizeVisualAnswersDensity, visualAnswersLabsSource } from "../../lib/labs-visual-answers";
import { healthStrengthAtlasLabsSource } from "../../lib/labs-health-strength-atlas";
import { useChosenManager, useKnownDefault, useShownManager, sameManager } from "../../lib/manager-choice";
import { MODEL_ROLES_FEATURE } from "../../lib/model-profiles";
import { useStore } from "../../lib/store";
import { WORKSPACE_LABS_ID, workspaceLabsSource } from "../../lib/labs-workspace";
import { SELECTION_MENU_LABS_ID, selectionMenuLabsSource } from "../../lib/labs-selection-menu";
import { TERMINAL_LABS_FIELD, TERMINAL_LOCAL_OUTPUT_FIELD, terminalLabsSource, terminalLocalOutputLabsSource } from "../../lib/labs-terminal";
import { Icon } from "../../ui/icons";
import { Button, Dialog, Loading } from "../../ui/atoms";
import { ConfigurationForm, ConfigurationFormView } from "./configuration/ConfigurationForm";
import { CollaborationWorkspacePreview, type CollaborationWorkspacePreviewField } from "./CollaborationWorkspacePreviews";
import { VisualCardStylePreview, VisualDensityPreview } from "./VisualAnswerPreviews";
import { HEALTH_DASHBOARD_ID, healthDashboardLabsSource } from "../../lib/labs-health-dashboard";
import { HealthDashboardPreview } from "./HealthDashboardPreview";
import { HealthWorkspaceLab } from "./HealthWorkspaceLab";
import { GraphNarrowPreview } from "./GraphNarrowPreview";
import { Group, Pill, SettingsHint } from "./SettingsParts";

export interface LabsModule {
  source: ConfigurationSource;
  guidance?: ConfigurationGuidance;
}

const terminal = terminalLabsSource();
const terminalLocalOutput = terminalLocalOutputLabsSource();
const kbTopicTree = kbTopicTreeLabsSource();
const sideWorkspace = workspaceLabsSource();
const sessionInsights = sessionInsightsLabsSource();
const graphNarrow = graphNarrowLabsSource();
const selectionMenu = selectionMenuLabsSource();
const assistantSources = {
  timeline_highlights: timelineHighlightsLabsSource,
  agents_highlights: agentsHighlightsLabsSource,
  collaboration_workspace: collaborationWorkspaceLabsSource,
};

function labTocTitle(doc: ConfigurationDocument, group: ConfigurationGroup): string | undefined {
  if (group.title && group.title !== t("settings-labs.trial")) return group.title;
  if (group.fields.length === 1 && group.fields[0].title) return group.fields[0].title;
  return group.title || doc.title || undefined;
}

function VisualAnswersLab({ manager }: { manager: string }) {
  const [ctl, setCtl] = useState<ConfigurationController | null>(null);
  useEffect(() => {
    const controller = new ConfigurationController(visualAnswersLabsSource(manager));
    setCtl(controller);
    controller.start();
    return () => controller.dispose();
  }, [manager]);

  if (!ctl) return <Group><div className="px-4 py-3"><Loading /></div></Group>;

  return (
    <ConfigurationFormView
      ctl={ctl}
      tocTitle={labTocTitle}
      fieldExtra={(field, _ctl, state) => {
        const value = state.fields[field.id]?.pending ?? state.doc?.values[field.id];
        if (field.id === "visual_answers_density") {
          const density = normalizeVisualAnswersDensity(value);
          return <VisualDensityPreview key={density} density={density} />;
        }
        if (field.id === "intelligent_ui_v1") return <VisualCardStylePreview frameless={value === true} />;
      }}
    />
  );
}

/** The graph-card lab with its live Before / After miniature (docs/design/PRINCIPLES.md, "Visual and layout switches"),
 *  following the pending choice before it is saved. */
function GraphNarrowLab() {
  const [ctl, setCtl] = useState<ConfigurationController | null>(null);
  useEffect(() => {
    const controller = new ConfigurationController(graphNarrow);
    setCtl(controller);
    controller.start();
    return () => controller.dispose();
  }, []);
  if (!ctl) return <Group><div className="px-4 py-3"><Loading /></div></Group>;
  return (
    <ConfigurationFormView
      ctl={ctl}
      tocTitle={labTocTitle}
      fieldExtra={(field, _ctl, state) => {
        if (field.id !== "graph_narrow") return undefined;
        return <GraphNarrowPreview on={(state.fields[field.id]?.pending ?? state.doc?.values[field.id]) === true} />;
      }}
    />
  );
}

function FocusedDirectionsLab({ manager, fresh }: { manager: string; fresh: boolean }) {
  const [controller, setController] = useState<ConfigurationController | null>(null);
  useEffect(() => {
    const ctl = new ConfigurationController(uiLabSource(manager, "focused_directions"));
    setController(ctl);
    ctl.start();
    return () => ctl.dispose();
  }, [manager]);
  if (!controller) return <Loading />;
  return (
    <ConfigurationFormView
      ctl={controller}
      tocTitle={labTocTitle}
      fieldBadge={fresh ? { id: "focused_directions", content: <Pill tone="accent">{t("settings-labs.new_badge")}</Pill> } : undefined}
      fieldExtra={(field, _, state) => {
        const on = (state.fields[field.id]?.pending ?? state.doc?.values[field.id]) === true;
        const active = t("settings-labs.focused_directions_sample");
        const loose = t("settings-labs.focused_directions_uncategorized");
        const past = t("settings-labs.focused_directions_past");
        return (
          <div className="mt-2 grid grid-cols-2 gap-2 text-submeta text-ink-2" data-settings-preview={field.id}>
            {[false, true].map((after) => (
              <div key={String(after)} aria-current={on === after} className="min-w-0 rounded-control bg-inset p-2 aria-current:ring-1 aria-current:ring-accent">
                <div className="mb-1 font-medium text-ink">{t(after ? "settings-labs.graph_preview_after" : "settings-labs.graph_preview_before")}</div>
                {(after ? [active, loose, past] : [loose, past, active]).map((name) => (
                  <div className="flex items-center gap-1" key={name}>
                    <Icon name={after && name !== active ? "chevronRight" : "chevron"} size={10} />
                    <span className="truncate">{name}</span>
                  </div>
                ))}
                <div className="mt-1 flex items-center gap-1 overflow-hidden whitespace-nowrap border-t border-line pt-1">
                  {t("settings-labs.focused_directions_overview")}
                  {after ? <span className="ml-auto truncate">{t("settings-labs.focused_directions_more")}</span>
                    : (["checklist", "warning", "merge", "sliders"] as const).map((name) => <Icon name={name} key={name} size={11} />)}
                </div>
              </div>
            ))}
          </div>
        );
      }}
    />
  );
}

function TaskTabsPreview({ on }: { on: boolean }) {
  const notes = t("tasks-core.section_notes");
  const progress = t("tasks-core.tab_progress");
  const criteria = t("tasks-core.brief_criteria");
  return (
    <div className="mt-2 grid grid-cols-2 gap-2 text-submeta text-ink-2" data-settings-preview="task-detail-tabs" data-preview-value={on ? "on" : "off"}>
      {[false, true].map((tabs) => (
        <div key={String(tabs)} aria-current={tabs === on || undefined}
          className={`flex min-w-0 flex-col gap-1.5 rounded-control bg-surface p-2 ${tabs === on ? "ring-1 ring-accent" : "border border-line"}`}>
          <strong>{t(tabs ? "settings-labs.graph_preview_after" : "settings-labs.graph_preview_before")}</strong>
          {tabs ? (
            <>
              <span className="rounded-chip border border-line bg-inset p-1">{notes}</span>
              <span className="flex flex-wrap gap-x-2 text-ink-3"><span className="border-b border-ink text-ink">{t("tasks-core.tab_overview")}</span>{progress}</span>
              <span>{criteria}</span>
            </>
          ) : <><span>{progress}</span><span>{criteria}</span><span>{notes}</span></>}
        </div>
      ))}
    </div>
  );
}

const RoleIconOverridesPanel = lazy(() => import("./RoleIconOverridesPanel"));

const WORKSPACE_FIELDS = ["collaboration_roles", "workspace_checkpoint_rewind", "worktree_build_cache"] as const;
type WorkspaceField = (typeof WORKSPACE_FIELDS)[number];

const NO_FORM_STATE: FormState = {
  phase: "loading", doc: null, writable: false, readError: null, busy: null, confirmation: null,
  refreshing: false, blocked: null, formError: null, fields: {},
};
const subscribeNothing = () => () => {};
const snapshotNothing = () => NO_FORM_STATE;

/** The one trial card for the concurrent orchestration plane: each switch keeps its own key, default and compare-and-swap
 *  write, while a summary and two quiet shortcuts make the group easy to see and to switch together. */
function CollaborationWorkspaceLab({ manager, fresh }: { manager: string; fresh: boolean }) {
  const [ctl, setCtl] = useState<ConfigurationController | null>(null);
  // A shortcut shows its target at once, before the one write answers; a failed write falls back to the document.
  const [optimistic, setOptimistic] = useState<Partial<Record<WorkspaceField, boolean>> | null>(null);
  useEffect(() => {
    const controller = new ConfigurationController(collaborationWorkspaceLabsSource(manager));
    setCtl(controller);
    controller.start();
    return () => controller.dispose();
  }, [manager]);
  const state = useSyncExternalStore(ctl?.subscribe ?? subscribeNothing, ctl?.snapshot ?? snapshotNothing, ctl?.snapshot ?? snapshotNothing);
  useEffect(() => {
    if (!state.busy && optimistic) setOptimistic(null);
  }, [state.busy, optimistic]);
  const doc = state.doc;
  // A pending choice counts at once; a field an older manager omits is not offered and never enters a write.
  const valueOf = (field: WorkspaceField): boolean | undefined => {
    if (optimistic && field in optimistic) return optimistic[field];
    if (!doc) return undefined;
    const known = doc.groups.flatMap((group) => group.fields).find((f) => f.id === field && f.kind === "toggle");
    if (!known) return undefined;
    return (state.fields[field]?.pending ?? doc.values[field]) === true;
  };
  const fields = doc?.groups.flatMap((group) => group.fields) ?? [];
  const supportedFields = WORKSPACE_FIELDS.filter((field) =>
    fields.some((f) => f.id === field && f.kind === "toggle" && !f.read_only && !f.disabled_reason));
  const on = supportedFields.filter((field) => valueOf(field) === true).length;
  const turn = (value: boolean) => WORKSPACE_FIELDS.filter((field) => !!ctl?.canWrite(field) && valueOf(field) !== value);
  const setAll = (value: boolean) => {
    if (!ctl) return;
    const changes: Record<string, boolean> = {};
    for (const field of turn(value)) changes[field] = value;
    if (!Object.keys(changes).length) return;
    setOptimistic(changes);
    ctl.chooseMany(changes);
  };
  const canEnable = turn(true);
  const canDisable = turn(false);
  const rolesOn = supportedFields.includes("collaboration_roles") && valueOf("collaboration_roles") === true;
  // The editor only draws when the hub offers model roles for the selected assistant (ModelConfiguration's gate).
  const rolesReachable = useStore(({ features, assistant }) =>
    features.includes(MODEL_ROLES_FEATURE)
    && assistant?.collaboration_roles === true
    && sameManager(assistant.manager, manager));
  const status = on === 0
    ? t("settings-labs.collaboration_workspace_status_off")
    : t("settings-labs.collaboration_workspace_status", { count: on, total: supportedFields.length });
  if (!ctl) return <Group><div className="px-4 py-3"><Loading /></div></Group>;
  return (
    <ConfigurationFormView
      ctl={ctl}
      tocTitle={labTocTitle}
      fieldBadge={fresh ? { id: "collaboration_roles", content: <Pill tone="accent">{t("settings-labs.new_badge")}</Pill> } : undefined}
      fieldExtra={(field) => WORKSPACE_FIELDS.includes(field.id as WorkspaceField)
        ? <CollaborationWorkspacePreview field={field.id as CollaborationWorkspacePreviewField} on={valueOf(field.id as WorkspaceField) === true} />
        : undefined}
      beforeFields={(
        <div data-collaboration-workspace-summary className="px-4 py-2.5">
          <p className="text-submeta leading-snug text-ink-3">{t("settings-labs.collaboration_workspace_intro")}</p>
          <div className="mt-2 flex flex-wrap items-center gap-x-3 gap-y-2">
            <span data-collaboration-workspace-status className="text-submeta font-medium tabular-nums text-ink-2">{status}</span>
            <Button size="sm" tone="quiet" className="pointer-coarse:min-h-11" disabled={!canEnable.length} data-collaboration-workspace-enable onClick={() => setAll(true)}>
              {t("settings-labs.collaboration_workspace_enable_all")}
            </Button>
            <Button size="sm" tone="quiet" className="pointer-coarse:min-h-11" disabled={!canDisable.length} data-collaboration-workspace-disable onClick={() => setAll(false)}>
              {t("settings-labs.collaboration_workspace_disable_all")}
            </Button>
          </div>
        </div>
      )}
      afterFields={rolesOn && rolesReachable ? <CollaborationRolesLink manager={manager} /> : null}
    />
  );
}

/** The standard way into the role catalog, which lives on Models & engines › By use. */
function CollaborationRolesLink({ manager }: { manager: string }) {
  const target = collaborationRolesSettingsHref(manager);
  return (
    <a
      data-collaboration-roles-link
      href={BASE + target}
      onClick={(e) => {
        if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || e.button !== 0) return;
        e.preventDefault();
        navigate(target);
      }}
      className="flex items-center justify-between gap-3 px-4 py-2.5 text-left transition-colors hover:bg-hover pointer-coarse:min-h-11"
    >
      <span className="min-w-0 flex-1">
        <span className="block truncate text-meta text-ink">{t("settings-labs.collaboration_workspace_manage_roles")}</span>
        <span className="mt-0.5 block text-submeta leading-snug text-ink-3">{t("settings-labs.collaboration_workspace_manage_roles_hint")}</span>
      </span>
      <Icon name="chevronRight" size={12} stroke={2} className="shrink-0 text-ink-3" />
    </a>
  );
}

function LabCards({ manager, newIds = [] }: { manager: string; newIds?: readonly LabId[] }) {
  const healthManager = useKnownDefault();
  const card = (id: LabId, source: ConfigurationSource, field: string = id, group?: string) => (
    <div key={source.key} data-settings-group={group} className="mb-6">
      <ConfigurationForm
        source={source}
        tocTitle={labTocTitle}
        fieldBadge={newIds.includes(id) ? {
          id: field,
          content: <Pill tone="accent">{t("settings-labs.new_badge")}</Pill>,
        } : undefined}
      />
    </div>
  );
  return (
    <>
      {manager ? (
        <>
          {ASSISTANT_LABS.map((id) => id === "collaboration_workspace"
            ? (
              <div key={`${id}:${manager}`} data-settings-group="collaboration-workspace-lab" className="mb-6">
                <CollaborationWorkspaceLab manager={manager} fresh={newIds.includes(id)} />
              </div>
            )
            : card(id, assistantSources[id](manager)))}
          <div key={`labs:covered-by-task:${manager}`} data-settings-group="covered-by-task-lab" className="mb-6">
            <ConfigurationForm source={coveredByTaskLabsSource(manager)} tocTitle={labTocTitle} />
          </div>
          <div key={`labs:focused-directions:${manager}`} className="mb-6">
            <FocusedDirectionsLab manager={manager} fresh={newIds.includes("focused_directions")} />
          </div>
          <div data-settings-group="task-detail-tabs-lab" className="mb-6">
            <ConfigurationForm source={uiLabSource(manager, "task_detail_tabs")} tocTitle={labTocTitle}
              fieldBadge={newIds.includes("task_detail_tabs") ? { id: "task_detail_tabs", content: <Pill tone="accent">{t("settings-labs.new_badge")}</Pill> } : undefined}
              fieldExtra={(field, _ctl, state) => <TaskTabsPreview on={(state.fields[field.id]?.pending ?? state.doc?.values[field.id]) === true} />}
            />
          </div>
          <div data-settings-group="rpg-role-icons-lab" className="mb-6">
            <ConfigurationForm source={uiLabSource(manager, "rpg_role_icons")} tocTitle={labTocTitle}
              fieldBadge={newIds.includes("rpg_role_icons") ? { id: "rpg_role_icons", content: <Pill tone="accent">{t("settings-labs.new_badge")}</Pill> } : undefined}
              fieldExtra={(field, _ctl, state) => state.doc?.values[field.id] === true
                ? <Suspense fallback={null}><RoleIconOverridesPanel /></Suspense> : null}
            />
          </div>
          <div key={`labs:assistant-visual-answers:${manager}`} className="mb-6">
            <VisualAnswersLab manager={manager} />
          </div>
          <div key={`labs:assistant-main-context-menu:${manager}`} data-settings-group="main-context-menu-lab" className="mb-6">
            <ConfigurationForm source={mainContextMenuLabsSource(manager)} tocTitle={labTocTitle}
              fieldBadge={newIds.includes("main_context_menu") ? { id: "main_context_menu", content: <Pill tone="accent">{t("settings-labs.new_badge")}</Pill> } : undefined}
            />
          </div>
          <div key={`labs:assistant-readable-work-rows:${manager}`} data-settings-group="readable-work-rows-lab" className="mb-6">
            <ConfigurationForm source={readableWorkRowsLabsSource(manager)} tocTitle={labTocTitle} />
          </div>
        </>
      ) : <Loading />}
      {healthManager && (
        <div key={`labs:assistant-health-strength-atlas:${healthManager}`} className="mb-6">
          <ConfigurationForm source={healthStrengthAtlasLabsSource(healthManager)} tocTitle={labTocTitle} />
        </div>
      )}
      {card("todo_detail_layout", todoDetailLayoutLabsSource(manager), "layout", "todo-detail-layout-lab")}
      <div data-settings-group="health-workspace-lab" className="mb-6"><HealthWorkspaceLab /></div>
      <div data-settings-group="health-dashboard-lab" className="mb-6 ml-3">
        <ConfigurationForm
          source={healthDashboardLabsSource}
          tocTitle={() => t("settings-labs.health_dashboard_title")}
          fieldExtra={(field, _ctl, state) => field.id === HEALTH_DASHBOARD_ID && (
            <HealthDashboardPreview on={(state.fields[field.id]?.pending ?? state.doc?.values[field.id]) === true} />
          )}
        />
      </div>
      {card(TERMINAL_LABS_ID, terminal, TERMINAL_LABS_FIELD)}
      {card(TERMINAL_LOCAL_OUTPUT_LABS_ID, terminalLocalOutput, TERMINAL_LOCAL_OUTPUT_FIELD)}
      {card("sidebar_keep_place", sidebarKeepPlaceLabsSource(manager), "keep_place")}
      <div key={KB_TOPIC_TREE_ID} className="mb-6"><ConfigurationForm source={kbTopicTree} tocTitle={labTocTitle} /></div>
      {card("code_projects", codeProjectsLabsSource(manager), "enabled")}
      <div key={`${SIDEBAR_DERIVED_NAV_ID}:${manager}`} className="mb-6"><ConfigurationForm source={sidebarDerivedNavLabsSource(manager)} tocTitle={labTocTitle} /></div>
      {card("verify_drawer", verifyDrawerLabsSource(manager), "enabled", "verify-drawer-lab")}
      <div key={WORKSPACE_LABS_ID} data-settings-group="side-workspace-lab" className="mb-6"><ConfigurationForm source={sideWorkspace} tocTitle={labTocTitle} /></div>
      {card("review_report", reviewReportLabsSource(manager), "review_report", "review-report-lab")}
      <div key={sessionInsights.key} data-settings-group="session-insights-lab" className="mb-6"><ConfigurationForm source={sessionInsights} tocTitle={labTocTitle} /></div>
      <div key={GRAPH_NARROW_ID} data-settings-group="graph-narrow-lab" className="mb-6"><GraphNarrowLab /></div>
      <div key={SELECTION_MENU_LABS_ID} data-settings-group="selection-menu-lab" className="mb-6"><ConfigurationForm source={selectionMenu} tocTitle={labTocTitle} /></div>
    </>
  );
}

const NO_LABS: readonly LabId[] = [];

function LabsVisit({ manager }: { manager: string }) {
  const shown = useShownManager();
  const confirmed = useStore(({ assistant, labsSeen }) => labsProfileMatches(assistant, shown) ? labsSeen : undefined);
  const { fallback, waiting, terminal } = useLabsInputs(shown, confirmed === null);
  const visible = useStore(({ assistant }) => labsProfileMatches(assistant, shown) ? visibleLabs(assistant) : NO_LABS);
  const unseen = useStore(({ assistant, labsSeen }) => labsSeen !== undefined && labsProfileMatches(assistant, shown)
    ? unseenLabs(assistant, terminal, labsSeen ?? fallback, waiting) : NO_LABS);
  const seen = confirmed ?? fallback;
  const [entry, setEntry] = useState<{ unseen: readonly LabId[]; remaining: LabId[]; synced: boolean } | null>(null);
  if (entry === null && manager && confirmed !== undefined) {
    setEntry({ unseen, remaining: visible.filter((id) => !seen.includes(id) && !waiting.includes(id)), synced: Array.isArray(confirmed) });
  }
  useLayoutEffect(() => {
    if (entry) void markLabsSeen(manager, entry.remaining, entry.synced);
  }, [entry, manager]);
  // What was new when the visit began stays marked until the visit ends.
  return <LabCards manager={manager} newIds={entry?.unseen} />;
}

export function LabsSettings({ modules, trackVisit = true }: { modules?: readonly LabsModule[]; trackVisit?: boolean } = {}) {
  const chosen = useChosenManager();
  const knownDefault = useKnownDefault();
  const manager = chosen ?? knownDefault;
  return (
    <>
      <Group anchor="labs" footer={t("settings-labs.scope_note")}>
        <SettingsHint>{t("settings-labs.intro")}</SettingsHint>
      </Group>
      {modules ? modules.map(({ source, guidance }) => (
        <div key={source.key} className="mb-6">
          <ConfigurationForm source={source} guidance={guidance} tocTitle={labTocTitle} />
        </div>
      )) : trackVisit ? <LabsVisit key={manager} manager={manager} /> : <LabCards manager={manager} />}
    </>
  );
}

/** Labs over the current page (a sheet on a phone), opened from a feature's own menu (Terminal settings › Renderer): the
 *  same page as Settings › Labs, without leaving, so nothing open behind it (a chat's draft) is unmounted. */
export function LabsDialog({ open, onClose, modules }: { open: boolean; onClose: () => void; modules?: readonly LabsModule[] }) {
  return (
    <Dialog open={open} onClose={onClose} title={t("settings-nav.tab_labs")} width={600}>
      <div data-labs-dialog className="-mb-6">
        <LabsSettings modules={modules} trackVisit={false} />
      </div>
    </Dialog>
  );
}

import { t } from "../i18n";
import { api, ApiError, credentialOwner } from "./api";
import { checkUpdate, CONFIGURATION_VERSION, ConfigurationError, type ConfigurationDocument, type ConfigurationSource } from "./configuration/contract";
import { localUILabChoice, type UILabId } from "./labs-catalog";
import { MANAGER_HEADER, sameManager, shownManager } from "./manager-choice";
import { getState, onHubEvent, patchAssistant } from "./store";
import type { AssistantInfo } from "./types";
import { subscribeLocalUILab, writeLocalUILab } from "./ui-lab-preferences";

type Profile = Pick<AssistantInfo, "manager" | "settings_revision" | UILabId>;

export function uiLabSource(manager: string, id: "focused_directions" | "task_detail_tabs" | "rpg_role_icons"): ConfigurationSource {
  return uiLabFormSource(manager, id, id, (enabled, revision, shared) => {
    const icons = id === "rpg_role_icons";
    const taskTabs = id === "task_detail_tabs";
    return {
      schema_version: CONFIGURATION_VERSION, id, revision,
      title: t(icons ? "settings-labs.area_sidebar" : taskTabs ? "tasks-core.title" : "settings-labs.todo_detail_area"),
      groups: [{ id, title: t("settings-labs.trial"), fields: [{
        id, kind: "toggle", default: false,
        title: t(icons ? "settings-labs.rpg_role_icons_title" : taskTabs ? "settings-labs.task_tabs_title" : "settings-labs.focused_directions_title"),
        description: t(icons ? "settings-labs.rpg_role_icons_hint" : taskTabs ? "settings-labs.task_tabs_hint" : "settings-labs.focused_directions_hint"),
        details: [
          { title: t("settings-labs.scope"), description: shared
            ? t(taskTabs || icons ? "settings-labs.task_tabs_scope" : "settings-labs.focused_directions_scope")
            : t("settings-labs.scope_browser") },
          { title: t("settings-labs.activation"), description: t(icons ? "settings-labs.rpg_role_icons_activation" : taskTabs ? "settings-labs.task_tabs_activation" : "settings-labs.focused_directions_activation") },
          { title: t("settings-labs.rollback"), description: t(icons ? "settings-labs.rpg_role_icons_rollback" : taskTabs ? "settings-labs.task_tabs_rollback" : "settings-labs.focused_directions_rollback") },
        ],
      }] }],
      values: { [id]: enabled },
    };
  });
}

export function uiLabFormSource(manager: string | undefined, id: UILabId, field: string,
  render: (enabled: boolean, revision: string, shared: boolean) => ConfigurationDocument,
  writeLocal = (on: boolean) => writeLocalUILab(id, on)): ConfigurationSource {
  const headers = manager ? { [MANAGER_HEADER]: manager } : undefined;
  function document(profile: Profile): ConfigurationDocument {
    if (manager && !sameManager(profile.manager, manager)) throw new ConfigurationError("configuration_unavailable");
    const raw = profile[id];
    const local = localUILabChoice(id);
    const enabled = raw ?? local ?? false;
    const revision = raw !== undefined ? `hub:${raw}` : String(id === "sidebar_keep_place" ? local : enabled);
    return render(enabled, revision, raw !== undefined);
  }
  const read = async (signal?: AbortSignal) => document(manager ? await api<Profile>("/assistant", { headers, signal }) : {});
  return {
    key: `labs:${id}${manager ? `:${manager}` : ""}`,
    read,
    subscribe(changed) {
      const local = subscribeLocalUILab(id, changed);
      if (!manager) return local;
      const hub = onHubEvent("assistant_settings", (event) => {
        if (event.manager === manager) changed();
      });
      return () => { local(); hub(); };
    },
    async update(update, signal) {
      const owner = credentialOwner();
      const shared = update.revision.startsWith("hub:");
      const expected = update.revision === "hub:null" ? null : update.revision === "hub:true";
      // Recheck local-only forms in case the manager has upgraded since the read.
      const refused = checkUpdate(shared ? document({ manager, [id]: expected }) : await read(signal), update);
      if (refused) throw refused;
      const reset = update.reset?.includes(field);
      const next = !reset && update.changes?.[field] === true;
      if (!shared) {
        const saved = reset && id === "sidebar_keep_place" ? writeLocalUILab(id, null) : writeLocal(next);
        if (!saved) throw new ConfigurationError("storage_failed", t("settings-labs.save_failed"));
        return document({ manager });
      }
      if (!manager) throw new ConfigurationError("configuration_unavailable");
      try {
        const profile = await api<Profile>("/assistant", {
          method: "PUT", headers, signal, json: { [id]: next, expected_ui_labs: { [id]: expected } },
        });
        if (profile[id] !== next) throw new ConfigurationError("configuration_unavailable");
        const result = document(profile);
        if (!signal?.aborted && owner === credentialOwner() && sameManager(manager, shownManager()) && sameManager(manager, getState().assistant?.manager)) {
          patchAssistant({ [id]: next, ...(profile.settings_revision && { settings_revision: profile.settings_revision }) });
        }
        return result;
      } catch (error) {
        if (error instanceof ApiError) throw ConfigurationError.fromBody(error.body, error.status);
        throw error;
      }
    },
  };
}

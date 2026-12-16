// Public to Web hosts and feature authors. The registry owns membership, the host owns rendering and defaults.
import type { PublicPlacements } from "../../lib/ui-placements-client";
import { effectiveUIPlacements } from "../../lib/ui-placements-effective";
import { webUIPlacementScope, type UIPlacementFormFactor } from "../../lib/ui-placements-projection";
import type { WebUIPlacementRegion, WebUIPlacementRegionID } from "../../lib/ui-placements-registry";
import type { UIPlacementBucket } from "../../lib/ui-placements-wire";

type Host<Role extends string, Region extends WebUIPlacementRegionID> = {
  [R in Region]: { readonly role: Role; readonly region: R };
}[Region];

export type ShellHost =
  | Host<"row-decoration", "core/navigation.sidebar-conversations">
  | Host<"conversation-frame", "core/conversation.header" | "core/conversation.header-actions" | "core/conversation.header-overflow">
  | Host<"banner", "core/conversation.chrome">
  | Host<"message-stream", "core/message.process-blocks" | "core/conversation.interactive-cards">
  | Host<"message-action", "core/message.footer" | "core/message.more" | "core/message.selection-toolbar">
  | Host<"display-mode", "core/message.process-blocks" | "core/message.footer">
  | Host<"composer", "core/composer.actions" | "core/composer.trailing-actions" | "core/composer.input-and-delivery">
  | Host<"status-bar", "core/composer.status-bar" | "core/conversation.activity-status">
  | Host<"root-overlay", "core/shell.side-panel" | "core/shell.split-stage" | "core/shell.assistant-tray"
    | "core/shell.usage-popover" | "core/shell.search-and-command-palette">;

export type ShellRegion = ShellHost["region"];

type EntryID<Entry> = Entry extends { id: infer ID } ? ID : Entry;
type Entries<R> = R extends { access: "editable"; entries: readonly (infer E)[] } ? EntryID<E> : never;
type BoundID = { [R in WebUIPlacementRegion as R["id"]]: Entries<R> };

// Distribute over hosts to keep each role paired with its own region and registered entries.
// Whole surfaces and protected paths belong to the host and offer no optional entries.
type Contribution<H extends ShellHost> = H extends ShellHost ? H & {
  readonly id: H["role"] extends "row-decoration" ? Extract<BoundID[H["region"]], `core/navigation.conversation-row-${string}`>
    : H["role"] extends "display-mode" ? Extract<BoundID[H["region"]], "core/message.turn-usage" | BoundID["core/message.process-blocks"]>
    : BoundID[H["region"]];
} : never;
export type ShellContribution = Contribution<ShellHost>;

type ReadonlyPlacement<T> = T extends string ? T : { readonly [K in keyof T]: ReadonlyPlacement<T[K]> };
export type ShellProjection = ReadonlyPlacement<UIPlacementBucket>;

/** Read the current Web scope without adopting entries or changing the host's fallback for missing data. */
export function shellProjection(
  placements: PublicPlacements | undefined, formFactor: UIPlacementFormFactor, region: ShellRegion,
): ShellProjection | undefined {
  return effectiveUIPlacements(placements, webUIPlacementScope(formFactor)).find((bucket) => bucket.region_id === region);
}

# Core UI governance

This guide serves developers and reviewers changing Persona clients
([#28869](https://github.com/nwverse/persona/issues/28869)). Name the people the change serves. Keep
Assistant approachable for everyday users and specialist workflows in Agents or advanced settings.
The [super rules](../SUPER_RULES.md) apply on every path, including older-hub fallbacks.

**A normal upgrade must preserve what people see and can reach with their existing choices.** Compare
the same person's data and preferences before and after the change. Moving Share from More to the toolbar
increases exposure even when the action ID stays the same.

## What to register

Every new optional Core entry is governed by default. This includes page and card actions, dialog tools,
conditional controls, system integrations and features available on a single client. Follow a feature through
its container, the builders that supply it and the final display or binding. Include caller props, menus,
attachments and fallback renderers. One filtered occurrence cannot authorize a second copy.

All production UI starts governed, including unclassified files in the Web, Apple, Android, HarmonyOS,
desktop and browser extension roots. Review optional entries in Settings, Labs and modules too. Keep
top-level Settings categories registered and check the route groups and recovery destination together.
[Module classification](../../schema/module-classification.txt) identifies owners for migrations and
launchers. It grants no exception.

In the Web layout workbench, selecting a sample in the chat preview edits an existing placement.
Check the selection handler, visibility gate, region and item ID together. A duplicate sample or
a button that runs another action still counts as a new control.

The following operations fall outside optional-entry review.

- Atomic confirmation, cancellation, dismissal, form input, expand or collapse, plain copy, Back and Retry.
  Check what the control actually does. A switch that chooses a different delivery mode is a feature.
- Copy, color, icon or accessibility edits and equivalent refactors that preserve reachability and targets.
- Required host paths for sending, necessary stopping and approvals, pairing, recovery and opening Settings.
  Keep these paths reachable. A shortcut to an individual setting has its own exposure decision.

### Auditing a standalone page

Only the isolated body of a standalone business page can appear in
[page-exemptions.json](../../spec/ui-governance/page-exemptions.json). The initial list is empty.
Ask the Core owners to check the entire file and explain what keeps it separate from shared UI. An
audit is a separate change to the manifest, after the production file exists. For example, an entry
in the `pages` array would look like this.

```json
{"client": "web", "path": "web/src/modules/audio/Editor.tsx", "rationale": "Standalone audio editor body. The launch button lives in the library."}
```

Use exactly these three nonempty fields. The client is the production root name (`web`, `apple`,
`android`, `harmony`, `desktop` or `browser-extension`). Use one canonical repository-relative path
per regular, nonempty page source. Duplicate keys or paths, patterns, traversal, tests, missing files
and symbolic links fail validation. A `modules/` or `settings/` directory and a `Page` suffix grant no exemption.
The exemption applies only to local controls in that file. It never passes to imported components,
siblings, subdirectories, launchers or callers supplying controls to a shell. Split shared components
into their own files before requesting an audit.

**ConversationContent stays governed permanently.** This includes ChatView, conversation timelines,
message streams and their shells. Navigation, root shells and every host in either slot catalog are
also ineligible. A new exemption takes effect only after merge. Removing it restores checking in the
same change. Reviewers must verify that an edited page still serves only its audited purpose.

## Upgrade decisions

New optional actions start hidden in **every** supported scope. More is visible. Check fresh installs,
upgrades, unadopted layouts, unsupported clients and older hubs. Preserve existing IDs, overrides and
native workflows. Keep Assistant and Agents reachable and preserve a way back from major changes.

Reuse the [Go placement catalog](../../server/internal/assistant/uiplacements/uiplacementshttp/), its
projections and existing client readers. Web navigation preferences own sidebar pages and Overview.
Apple, Android and HarmonyOS keep their native placement bindings. System menus, widgets, shortcuts and
extension commands use their host's existing registration and enablement mechanisms. When the host cannot
project a placement, require explicit enablement before exposing a new optional entry. Do not add a
parallel preferences store, protocol or client state machine.

### Apple system hosts

People who have already chosen a watch face, widget, shortcut or notification action should be able
to keep using it after an upgrade. Check both what the system offers and what a saved tap does.
A system registration can make an action discoverable even before anyone pins it.

| Host and source under `apple/` | What controls exposure |
| --- | --- |
| Watch home and face (`PersonaWatch/`, `PersonaWatchWidgets/`) | Keep Recordings and Stop reachable. The phone's recording allowance controls Start. A face offering only Recordings opens the page, even if the allowance changes after rendering. All-day recording still requires consent. |
| Spatial windows (`Vision/App/`) | The paired visionOS shell shows Needs You only for a positive waiting count. A separate chat window requires a chosen or restored session. Keep debug window opening out of release builds. |
| Widgets and controls (`PersonaWidgets/`, `PersonaVisionWidgets/`, `Shared/ExtensionSystemWidget.swift`) | Keep saved kinds and explicit WidgetKit registrations. Limit new choices to contributions supporting a family on that platform. Resolve saved IDs independently. Vision offers read-only widgets and no phone controls. |
| Live Activities (`LiveActivity/`, `PersonaWidgets/FleetLiveActivity.swift`) | Keep the existing activity preference. The lock screen offers decisions only with details enabled and a fresh request. A stored request ID alone is insufficient. |
| Persona Link (`PersonaLink/App/`, Core) | Keep connection status, pairing and recovery available. A link can prefill the window. Pairing still needs confirmation. Background update checks require a configured updater and do not request a pairing window. |
| Share and calls (`PersonaShare/`, `PersonaCallIntents/`) | The share sheet accepts supported content and requires Send. The Siri call extension requires `app.siri_calls`. It is separate from the existing Call App Shortcut. |
| App icon, Siri and notifications (`Persona/App/`, `Persona/Intents/`) | Publish Quick Actions explicitly, honoring recording and Inbox choices. Check the extracted App Shortcuts list. Preserve permission and plan decisions, authentication and tap-through for questions. |
| CarPlay and glasses (`project.yml`, `meta-wearables.yml`) | CarPlay voice requires its signed capability. Meta Wearables requires the build option, registration and camera permission for capture. Neither option is on in a fresh build. |

## Incremental enforcement

The [PR workflow](../../.github/workflows/ui-governance.yml) runs the first merge parent's trusted
[checker](../../scripts/ci/changed_ratchets.py) on the proposed merge tree. The merge hook and lightweight
review checks use the same comparison. There are **zero historical control exemptions**. Unchanged
existing entries incur no new finding. The separate [legacy exposure baseline](../../scripts/ci/ui_placement_baseline.json)
for older sidebar, Overview and manifest defaults can only decrease.

1. **Declared slots.** [slots.json](../../spec/ui-governance/slots.json) lists the shared hosts.
   The checker compares both trees under both catalogs. Removing a declaration fails, and a new supplier
   is checked on the PR that registers it. Compare stable IDs, operations, selector targets, display
   positions, visibility sources and multiplicity. Check for missing filters, unbound actions, direct
   pass branches and additions after ordering.
2. **Unregistered entries.** Use trusted ownership and inspect changed production sources across Web,
   Apple (including watchOS, visionOS, widgets and Persona Link), Android (including SpacePro), HarmonyOS,
   Electron and the browser extension. A registered file can contain uncovered siblings. Compare controls,
   mounts, links, functional badges, menu and filter collections, conditional appends and wider visibility.
   TypeScript syntax trees and native tokens describe local structure. Reviewers follow indirect dispatch
   and runtime conditions that static analysis cannot prove.

The `conversation-row` surface also covers marks without a click handler. Register each row renderer
as a binding. A Web container with a listbox contributes only its options. A Web mark can use the
registered row placement on the mark or its wrapper. Each renderer can mount it once. The native
check compares view calls and their visibility conditions inside the declared row, including SwiftUI
button labels. On Mac, also check the condition that selects the row symbol. Changing the artwork
alone preserves the entry.

The catalog requires a nonempty `slots` array. Each record must specify the client,
surface, adapter and binding. This example registers a watchOS supplier.

```json
{
  "slots": [{
    "client": "watchos",
    "surface": "quick-actions",
    "adapter": "swift",
    "binding": {
      "apple/PersonaWatch/Example.swift": {
        "containers": ["QuickBar"],
        "builders": ["menuItems"],
        "bindings": ["ActionRow"]
      }
    }
  }]
}
```

Keep the client, surface, adapter, path and role together. Use the existing Web graph as the binding
for the conversation header, including its named arrays, callers and renderers. The
[Web registry test](../../web/src/lib/ui-placements-registry.test.ts) compares declared host paths and
entry IDs directly with their bindings. Never ship governance metadata in the Web bundle or change the
[wire schema](../../schema/wire/ui-placements.schema.json) to carry it.

### Protecting the checker

The workflow checks a two-parent merge and verifies the second parent against the PR head. It extracts
the complete CI package, classification helpers and governance manifests from the first parent outside
the sparse checkout. The parent reads candidate sources and policy as Git data. It never imports or runs
candidate guards. A parent predating the page manifest grants zero exemptions.

The [change checker](../../scripts/ci/changed_ratchets.py) protects itself, the whole
[governance package](../../scripts/ci/ui_governance/), placement scripts and baseline, the two
manifests, classification readers, ratchet helper, CI and merge entry points, review guidance, verifier
and workflow. Guard edits trigger trusted placement parity. The manifests also have dedicated checks
for slot losses, host moves and page eligibility. Deleting, blanking or redirecting a guard fails.
The [integrity checks](../../scripts/ci/ui_governance/integrity.py) reject a smaller protection list,
missing enforcement calls and lost runner steps. These structural checks cannot prove arbitrary code
equivalent. Core owners review the behavior of the proposed checker and each new page audit.

### Moving a registered host

Move the production file and all its slot references together. For the example above, update the binding
to the new path and add a temporary `migrations` array alongside `slots`. This is one entry in that array.

```json
{"from": "apple/PersonaWatch/Example.swift", "to": "apple/PersonaWatch/Shell/Example.swift"}
```

Each path can occur in only one pair. The checker reads the original host from the parent and the new
file from the merge. It compares all roles, symbols and bindings under the same client, surface and
adapter. Keep the platform, ownership, actions, supported scopes, defaults and protections unchanged.
A copy, an existing destination or a missing source fails. A guard tied to a specific source path
must learn the new location before the host moves.

When a Web host changes filename, update caller imports in the same move. Both snapshots resolve
the supplied component through its import, including an alias. Preserve each caller's actions.

Remove the record in a later change. An inherited record grants no exemption. Keep product changes
separate from the move so reviewers can verify the same controls remain reachable.

## Maintaining a change

1. Identify the audience, owner, affected clients and surfaces. If claiming an exclusion, name the exact
   operation or audited page path. For a new optional entry, bind a stable ID to the existing authority,
   register the supplier and final renderer, and show how a user can enable it. Keep labels, icons and
   test selectors out of identity.
2. When a runtime adds a device scope, explicitly map it to its own declaration reader in
   [parity.py](../../scripts/ci/ui_governance/parity.py), include its source files and verify the public
   Go projections and [behavior fixtures](../../spec/fixtures/ui-placements/README.md). An unmapped scope
   must fail. A static-only host needs no invented Go scope.
3. Test a new action, a same-size replacement, a visibility bypass and a harmless edit in the same source.
   For an extraction, verify both the new file and the mount site. Exercise protected paths and existing
   choices directly. Include the evidence and any untested runtime paths in the PR.
4. Install the pinned TypeScript parser with `npm ci --ignore-scripts` in the trusted Web checkout. Run
   the affected host and parity tests and `python3 scripts/ci/changed_ratchets.py --ui-only --base origin/main --head HEAD`
   from the repository root. Run the [normal verification](../operations/development-workflow.md#build-and-verify)
   for every affected area. A missing parser or merge conflict requires a retry.

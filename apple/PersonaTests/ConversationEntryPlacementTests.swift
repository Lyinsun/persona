import Foundation
import PersonaModuleAPI
import PersonaWire
import SwiftUI
import Testing
@testable import Persona

@MainActor
struct ConversationEntryPlacementTests {
    private func projection(_ region: UIPlacementRegion, hidden: [UIPlacementID] = [], pinned: [UIPlacementID] = [],
                            on scope: AppleUIPlacementScope = .iPhone) -> UIPlacementProjection {
        let entries = (hidden + pinned).map { UIPlacementEntry(id: $0, binding: .init(hosts: ["ios"]), visibility: .hidden) }
        let base = UIPlacementBucket(scope: .init("global"), regionId: region.id, entries: entries)
        let phone = UIPlacementBucket(scope: .init("ios:compact"), regionId: region.id, entries:
            hidden.map { UIPlacementEntry(id: $0, visibility: .hidden) } + pinned.map { UIPlacementEntry(id: $0, visibility: .pinned) })
        return UIPlacementProjection(layout: .init(baseline: [base], overrides: [phone]),
                                     recommendation: .init(baseline: [base]), scope: scope, region: region)
    }

    @Test func readersRegisterOnlyTheRegionsSupportedByEachHost() async throws {
        let data = Data(#"""
        {"layout":{"owner":{"kind":"hub_public","hub_scope":"example","manager_id":"layout"},"revision":"1"},
         "recommendation":{"digest":"example","baseline":[]}}
        """#.utf8)
        let owner = UIPlacementOwnerRef(kind: .hubPublic, hubScope: "example", managerId: .init("layout"))
        let hello = UIPlacementHello(features: [UIPlacementHello.feature], owner: owner)
        #expect(AppleUIPlacementScope.mac.rawValue == "macos:regular")
        for scope in AppleUIPlacementScope.allCases {
            let reader = HubLink.placementReader(for: scope)
            await reader.hello(hello) { data }?.value
            #expect(reader.projection != nil)
            #expect(reader.projection(in: MessageProcessBlock.regionID) != nil)
            #expect(reader.projection(in: SecondaryPlacementRegion.inboxList.id) != nil)
            let sidebar = try #require(reader.currentProjection(in: SidebarConversationPlacement.region.id))
            #expect(!SidebarConversationPlacement.directionBadge.shows(in: sidebar))
            #expect((reader.projection(in: MessageFooterPlacement.region.id) != nil) == (scope != .mac))
            #expect((reader.projection(in: ComposerActionPlacement.region.id) != nil) == (scope != .mac))
            #expect((reader.projection(in: PhoneTabPlacement.region.id) != nil) == (scope == .iPhone))
        }
    }

    @Test func directionBadgeFollowsOnlyTheSelectedDeviceAndClearsOnLegacyHello() async throws {
        struct Snapshot: Encodable {
            let layout: UIPlacementLayout
            let recommendation: UIPlacementRecommendation
        }
        let badge = SidebarConversationPlacement.directionBadge
        let region = SidebarConversationPlacement.region.id
        let owner = UIPlacementOwnerRef(kind: .hubPublic, hubScope: "example", managerId: .init("layout"))
        let hello = UIPlacementHello(features: [UIPlacementHello.feature], owner: owner)
        let baseline = UIPlacementBucket(scope: .init("global"), regionId: region, entries: [
            .init(id: badge.id, binding: .init(hosts: ["ios", "macos"]), visibility: .hidden),
        ])
        for scope in AppleUIPlacementScope.allCases {
            let reader = HubLink.placementReader(for: scope)
            func visible() -> Bool { badge.shows(in: reader.currentProjection(in: region)) }
            #expect(!visible())
            for target in AppleUIPlacementScope.allCases {
                let choice = UIPlacementBucket(scope: .init(target.rawValue), regionId: region,
                                               entries: [.init(id: badge.id, visibility: .pinned)])
                let layout = UIPlacementLayout(owner: owner, revision: .init("1"), baseline: [baseline], overrides: [choice])
                let state = Snapshot(layout: layout, recommendation: .init(digest: "test", baseline: [baseline]))
                let data = try JSONEncoder().encode(state)
                await reader.hello(hello) { data }?.value
                #expect(visible() == (target == scope))
            }
            reader.hello(.init(features: [], owner: nil)) {
                Issue.record("Legacy hubs do not read placements")
                return Data()
            }
            #expect(!visible())
        }
    }

    @Test func sheetAndMenuKeepOnlyEligibleSourcesInNativeOrder() {
        typealias Tool = ComposerActionPlacement
        let hidden = [Tool.camera, .scanDocument, .referenceKnowledge, .referenceInbox, .glassesPhoto, .extensionPrompts]
        let phone = projection(Tool.region, hidden: hidden.map(\.id))
        let tablet = projection(Tool.region, hidden: hidden.map(\.id), on: .iPad)
        let prompt = ExtensionTextTemplate(owner: "example", ownerName: "Example", contributionID: "summary",
                                           title: "Summary", text: "Summarize")
        func module(_ action: String) -> ModuleComposerAction {
            ModuleComposerAction(id: action, module: "glasses", title: "Glasses Photo", detail: "Glasses Photo",
                                 symbol: Theme.Icon.glasses) { _ in AnyView(EmptyView()) }
        }
        func menu(_ placement: UIPlacementProjection?) -> [String] {
            let sections = AttachMenuSection.common(camera: {}, scan: {}, modules: [module("glasses"), module("future")],
                                                    placement: placement, mention: { _ in }, context: { _ in })
            return sections.flatMap(\.rows).map(\.id)
        }
        let original = ["composer-menu-camera", "composer-menu-scan", "attach-glasses", "composer-menu-mention",
                        "attach-context-knowledge", "attach-context-todo", "attach-context-inbox"]
        #expect(menu(nil) == original)
        #expect(menu(tablet) == original)
        #expect(menu(phone) == ["composer-menu-mention", "attach-context-todo"])
        #expect(AttachContextAction.all(in: phone) == [.mention, .pick(.todo)])
        #expect(AttachMenuSection.prompts([prompt], placement: phone, fill: { _ in }) == nil)
        #expect(AttachMenuSection.prompts([prompt], placement: tablet, fill: { _ in })?.rows.count == 1)
        #expect(Tool.attachment(module: "future", action: "glasses") == nil)
    }

    @Test func newAgentHidesOnlyTheAttachmentSourceChosenOnThisDevice() {
        typealias Tool = ComposerActionPlacement
        var rows = NewAgentAttachmentRows(attachments: NewAgentAttachments(), adds: true,
                                          placement: projection(Tool.region, hidden: [Tool.camera.id]),
                                          photos: {}, camera: {}, files: {})
        #expect(rows.cameraAction == nil)
        #expect(rows.filesAction != nil)

        rows.placement = projection(Tool.region, hidden: [Tool.attachLocal.id])
        #expect(rows.cameraAction != nil)
        #expect(rows.filesAction == nil)
    }

    @Test func newAgentKeepsTakePhotoByDefaultOnlyWithACamera() {
        typealias Tool = ComposerActionPlacement
        var taken = false
        var rows = NewAgentAttachmentRows(attachments: NewAgentAttachments(), adds: true, placement: nil,
                                          photos: {}, camera: { taken = true }, files: {})
        rows.cameraAction?()
        #expect(taken)
        #expect(rows.filesAction != nil)
        rows.placement = projection(Tool.region, hidden: [Tool.camera.id], on: .iPad)
        #expect(rows.cameraAction != nil)
        rows.placement = projection(Tool.region, pinned: [Tool.camera.id, Tool.attachLocal.id])
        #expect(rows.cameraAction != nil)
        #expect(rows.filesAction != nil)
        rows.camera = nil
        #expect(rows.cameraAction == nil)
    }

    @Test func noEmptyContextMenuAndNoDuplicatePinnedMention() {
        typealias Tool = ComposerActionPlacement
        let hidden = [Tool.referenceSession, .referenceKnowledge, .referenceTodo, .referenceInbox]
        let layout = projection(Tool.region, hidden: hidden.map(\.id), pinned: [Tool.referenceFile.id])
        #expect(AttachContextAction.all(in: layout).isEmpty)
        #expect(AttachContextAction.mentions(in: layout, at: .pinned) == [.mentionFile])
        #expect(AttachMenuSection.common(camera: nil, placement: layout, mention: { _ in }, context: { _ in }).isEmpty)
    }

    @Test func modelPinAndCallRetainTheirNativePositionUntilEditedOnThisDevice() {
        for action in [ComposerActionPlacement.pinConversationModel, .voiceCall] {
            let region = ComposerActionPlacement.region
            #expect(action.defaultVisibility == .hidden)
            #expect(action.shows(in: nil))
            #expect(action.shows(in: projection(region, hidden: [action.id], on: .iPad)))
            #expect(!action.shows(in: projection(region, hidden: [action.id])))
            #expect(action.shows(in: projection(region, pinned: [action.id])))
        }
    }

    @Test func longPressKeepsItsOrderAndFiltersFullWidthRowsAndShortcuts() {
        typealias Action = MessageFooterPlacement
        let menu = MessageMenu()
        let id = UUID().uuidString + "#0"
        let bar = MessageBarInfo(id: id, text: "Reply", isUser: false, pending: false)
        menu.canFork = { true }
        menu.fork = { _ in }
        menu.forward = { _ in }
        menu.select = { _ in }
        menu.selectable = { $0 == id }
        let original = MessageActionBar.actions(for: bar, menu: menu, placement: nil)
        #expect(original.map(\.placement) == [.copy, .selectText, .quote, .forward, .fork])
        #expect(MessageActionBar.selects(id: id, menu: menu, pending: false))
        let hidden = projection(Action.region, hidden: [Action.fork.id, Action.star.id, Action.selectMessages.id])
        #expect(MessageActionBar.actions(for: bar, menu: menu, placement: hidden).map(\.placement) == [.copy, .selectText, .quote, .forward])
        #expect(!MessageActionBar.selects(id: id, menu: menu, pending: false, placement: hidden))
        #expect(Action.star.visibility(in: hidden) == .hidden)
        let pinned = projection(Action.region, pinned: [Action.star.id])
        let star = StarredMenuAction(title: "Star", symbol: Theme.Icon.pickMessages, perform: {})
        let shortcuts = MessageActionBar.actions(for: bar, menu: menu, placement: pinned, pinned: true, star: star)
        #expect(shortcuts.map(\.placement) == [.star])
        #expect(MessageActionBar.selects(id: id, menu: menu, pending: false, placement: pinned))
        #expect(!MessageActionBar.selects(id: id, menu: menu, pending: true, placement: pinned))
    }

    @Test func combinedRewindKeepsTheDialogAndCannotResurrectHiddenActions() throws {
        typealias Action = MessageFooterPlacement
        let menu = MessageMenu()
        menu.rewind = { _, _, _ in }
        menu.rewindBlock = { "" }
        let bar = MessageBarInfo(id: UUID().uuidString + "#0", text: "Prompt", isUser: true, pending: false)
        let original = MessageActionBar.actions(for: bar, menu: menu, placement: nil)
        let rewind = try #require(original.first { $0.placement == .rewindConversation })
        rewind.perform()
        #expect(menu.rewinding == RewindAsk(id: bar.id, text: bar.text))
        let hidden = projection(Action.region, hidden: [Action.rewindConversation.id, Action.rewindCode.id])
        let actions = MessageActionBar.actions(for: bar, menu: menu, placement: hidden)
        #expect(actions.map(\.placement) == [.copy, .selectText, .quote, .shareImage, .edit])
    }
}

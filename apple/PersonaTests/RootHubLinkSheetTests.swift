import Foundation
import SwiftUI
import Testing
import UIKit
@testable import Persona

/// Regression guard for root-level `HubLinkSheet` presentations (`PersonaApp.swift` + `HubLinkSheet.swift`).
///
/// Clicking an extension action such as `persona://task/<id>` sets `AppModel.linkSheet = .todo(id)`, which presents
/// `TodoDetailView` (or `KnowledgeDetailView` / `MachineDetailView`) via `.rootHubLinkSheet($model.linkSheet)` at the
/// `WindowGroup` root. If `.rootHubLinkSheet` sits outside `.environment(model)` or fails to forward `AppModel` and
/// `openURL` into its sheet, SwiftUI aborts immediately when the detail view reads `@Environment(AppModel.self)`.
@MainActor @Suite(.serialized) struct RootHubLinkSheetTests {
    private static let appleRoot = URL(fileURLWithPath: #filePath)
        .deletingLastPathComponent()
        .deletingLastPathComponent()

    private static func codeLines(_ relativePath: String) throws -> [String] {
        try String(contentsOf: appleRoot.appending(path: relativePath), encoding: .utf8)
            .components(separatedBy: "\n")
            .map { line in
                line.range(of: "//").map { String(line[..<$0.lowerBound]) } ?? line
            }
    }

    private static func blockBody(_ lines: [String], startingAt marker: String) -> [String]? {
        guard let start = lines.firstIndex(where: { $0.contains(marker) }) else { return nil }
        var depth = 0
        var opened = false
        var result: [String] = []
        for line in lines[start...] {
            for ch in line {
                if ch == "{" { depth += 1; opened = true }
                if ch == "}" { depth -= 1 }
            }
            result.append(line)
            if opened, depth == 0 { return result }
        }
        return nil
    }

    /// Top-level lines directly inside a `{ ... }` block (brace depth 1 at line start), ignoring nested closures.
    private static func topLevelLines(in block: [String]) -> [String] {
        var depth = 0
        var result: [String] = []
        for line in block {
            let trimmed = line.trimmingCharacters(in: .whitespaces)
            if depth == 1, !trimmed.isEmpty {
                result.append(trimmed)
            }
            for ch in line {
                if ch == "{" { depth += 1 }
                if ch == "}" { depth -= 1 }
            }
        }
        return result
    }

    @Test func rootPresentationsStayInsideAppModelAndOpenURLEnvironment() throws {
        let lines = try Self.codeLines("Persona/App/PersonaApp.swift")
        let windowGroup = try #require(Self.blockBody(lines, startingAt: "WindowGroup {"))
        let modifiers = Self.topLevelLines(in: windowGroup)

        let envModel = try #require(modifiers.firstIndex(of: ".environment(model)"))
        let envOpenURL = try #require(modifiers.firstIndex(where: { $0.hasPrefix(".environment(\\.openURL,") }))
        let rootSheet = try #require(modifiers.firstIndex(where: { $0.hasPrefix(".rootHubLinkSheet(") }))
        let templateSheet = try #require(modifiers.firstIndex(where: { $0.hasPrefix(".sheet(isPresented:") }))
        let pairAlert = try #require(modifiers.firstIndex(where: { $0.hasPrefix(".pairConfirmation(") }))

        #expect(rootSheet < envModel, ".rootHubLinkSheet must stay inside .environment(model)")
        #expect(rootSheet < envOpenURL, ".rootHubLinkSheet must stay inside .environment(\\.openURL, ...)")
        #expect(templateSheet < envModel, "the template sheet must stay inside .environment(model)")
        #expect(templateSheet < envOpenURL, "the template sheet must stay inside .environment(\\.openURL, ...)")
        #expect(pairAlert < envModel, ".pairConfirmation must stay inside .environment(model)")

        let forbiddenAfterEnv = [
            ".rootHubLinkSheet(",
            ".sheet(",
            ".fullScreenCover(",
            ".popover(",
            ".overlay",
            ".pairConfirmation(",
        ]
        for line in modifiers[(envModel + 1)...] {
            for prefix in forbiddenAfterEnv {
                #expect(!line.hasPrefix(prefix), "root presentation \(line) must not sit outside .environment(model)")
            }
        }
    }

    @Test func rootHubLinkSheetForwardsRequiredEnvironmentIntoSheet() throws {
        let lines = try Self.codeLines("Persona/Views/Link/HubLinkSheet.swift")
        let modifierBlock = try #require(Self.blockBody(lines, startingAt: "private struct RootHubLinkSheet: ViewModifier"))
        let modifierSource = modifierBlock.joined(separator: "\n")

        #expect(modifierSource.contains("@Environment(AppModel.self)"))
        #expect(modifierSource.contains("@Environment(\\.openURL)"))
        #expect(modifierSource.contains(".environment(model)"))
        #expect(modifierSource.contains(".environment(\\.openURL, openURL)"))
        #expect(modifierSource.contains(".buiTheme(.persona())"))
        #expect(modifierSource.contains(".tint(Theme.accent)"))
        #expect(modifierSource.contains(".fontDesign(model.style.fontDesign)"))
        #expect(modifierSource.contains(".scrollIndicators(.hidden)"))
        #expect(modifierSource.contains(".markdownInlineImageProvider(MathInlineImages())"))
        #expect(modifierSource.contains(".markdownImageProvider(WebMarkdownImages())"))

        let destinationBlock = try #require(Self.blockBody(lines, startingAt: "var destination: some View"))
        let destinationSource = destinationBlock.joined(separator: "\n")
        #expect(destinationSource.contains("TodoDetailView(todoID:"))
        #expect(destinationSource.contains("KnowledgeDetailView(entry:"))
        #expect(destinationSource.contains("MachineDetailView(ref:"))
    }

    private struct RootSheetHost: View {
        @Bindable var app: AppModel

        var body: some View {
            Color.clear
                .rootHubLinkSheet($app.linkSheet)
                .environment(app)
                .environment(\.openURL, OpenURLAction { url in
                    guard let opened = app.openOwnLink(url) else { return .systemAction }
                    if case .sheet(let page) = opened { app.linkSheet = page }
                    return .handled
                })
        }
    }

    private func waitUntil(within limit: Duration, _ condition: () -> Bool) async -> Bool {
        let clock = ContinuousClock()
        let end = clock.now + limit
        while clock.now < end {
            if condition() { return true }
            try? await Task.sleep(for: .milliseconds(50))
        }
        return condition()
    }

    @Test func rootHubLinkSheetPresentsAllDestinationsWithAppModelEnvironment() async throws {
        let folder = FileManager.default.temporaryDirectory.appending(path: "root-hub-link-sheet-" + UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: folder) }
        let app = AppModel(stateFolder: folder)

        let scene = try #require(UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.first)
        let window = UIWindow(windowScene: scene)
        window.frame = CGRect(x: 0, y: 0, width: 390, height: 844)
        let host = UIHostingController(rootView: RootSheetHost(app: app))
        window.rootViewController = host
        window.makeKeyAndVisible()
        window.layoutIfNeeded()
        defer {
            app.linkSheet = nil
            host.dismiss(animated: false)
            window.isHidden = true
        }

        // Exact crash trigger: extension row tap (`persona://task/<id>`) sets `linkSheet = .todo(id)`.
        app.openExtensionTarget(.task(id: "todo-42"))
        #expect(app.linkSheet == .todo("todo-42"))

        let cases: [HubLinkSheet] = [
            .todo("todo-42"),
            .knowledge(KBEntry(kind: KBKind.docs.rawValue, id: "doc-1", name: "Doc", relevance: 0)),
            .machine(MachineRef(group: "", id: "box-1")),
        ]
        for page in cases {
            app.linkSheet = page
            let presented = await waitUntil(within: .seconds(3)) { host.presentedViewController != nil }
            #expect(presented, "expected root sheet to present for \(page.id)")
            host.presentedViewController?.view.layoutIfNeeded()

            app.linkSheet = nil
            let dismissed = await waitUntil(within: .seconds(3)) { host.presentedViewController == nil }
            #expect(dismissed, "expected root sheet to dismiss for \(page.id)")
        }
    }
}

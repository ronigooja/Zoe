#if os(macOS)
import AppKit
import AVFoundation
import Combine
import SwiftUI
import ZoeKit

/// A monitor tab. Overview shows every event; a component tab shows only that Zoe component.
public enum ModelMonitorTab: Hashable, Sendable {
    case overview
    case component(String)
}

@MainActor public final class ModelMonitorModel: ObservableObject {
    @Published public private(set) var status: ModelMonitorStatus = .idle
    @Published public private(set) var visibleEntries: [ModelMonitorEntry] = []
    @Published public private(set) var serverErrorSeen = false
    @Published public private(set) var selectedTab: ModelMonitorTab = .overview
    /// False while the user has scrolled away from the end of the selected tab. New entries do not move the list then.
    @Published public private(set) var isAtBottom = true
    @Published fileprivate private(set) var disclosureRevision = 0
    /// Entries that arrived in each known tab while it was not followed. Cleared when the user returns to the end of that tab.
    @Published public private(set) var unseenCounts: [ModelMonitorTab: Int] = [:]
    /// Short label per call ID, unique across the whole buffer so one call has the same label in every tab.
    @Published public private(set) var callLabels: [String: String] = [:]

    private var feed = ModelMonitorFeed()
    private var channel: ModelMonitorChannel?
    private var consumer: Task<Void, Never>?
    private var generation = 0
    private var scrollFollow = ModelMonitorFollow()
    private static let knownTabs: [ModelMonitorTab] = [.overview] + ModelMonitorChannel.components.map { .component($0) }

    public init() {}

    init(feed: ModelMonitorFeed) { self.feed = feed }

    public func localSnapshot(component: String?) -> Data? {
        try? feed.localSnapshot(component: component)
    }

    public func follow(_ next: ModelMonitorChannel?) async {
        if next != nil, next === channel, consumer != nil { return }
        generation += 1
        let current = generation
        await tearDown()
        guard current == generation, let next else { return }
        channel = next
        let updates = await next.begin()
        guard current == generation, channel === next else { return }
        consumer = Task { [weak self] in
            for await update in updates {
                guard let self, self.generation == current, !Task.isCancelled else { return }
                self.apply(update)
            }
        }
    }

    public func retry() async {
        await channel?.retry()
    }

    public func clear() {
        feed.clear()
        unseenCounts = [:]
        serverErrorSeen = false
        scrollFollow.reset()
        isAtBottom = true
        publish()
    }

    /// Switching tabs returns the new tab to the end, so its latest entries are visible.
    public func select(_ tab: ModelMonitorTab) {
        selectedTab = tab
        scrollFollow.reset()
        isAtBottom = true
        unseenCounts[tab] = nil
        publish()
    }

    /// Jump control: returns the selected tab to the end and clears its unseen count.
    public func jumpToLatest() {
        scrollFollow.jump()
        isAtBottom = true
        unseenCounts[selectedTab] = nil
    }

    fileprivate func noteDisclosure() {
        scrollFollow.noteDisclosure()
        isAtBottom = false
        disclosureRevision += 1
    }

    /// Geometry from the timeline. Ignored when it belongs to a tab other than the selected one.
    public func measure(tab: ModelMonitorTab, contentHeight: Double, distanceFromBottom: Double) {
        guard tab == selectedTab else { return }
        scrollFollow.measure(contentHeight: contentHeight, distanceFromBottom: distanceFromBottom)
        isAtBottom = scrollFollow.isAtBottom
        if isAtBottom { unseenCounts[selectedTab] = nil }
    }

    /// Count for the Jump control. Clamped because buffer trimming can remove entries that were already counted.
    public var unseenInSelectedTab: Int {
        min(unseenCounts[selectedTab] ?? 0, visibleEntries.count)
    }

    private func tearDown() async {
        consumer?.cancel()
        consumer = nil
        let old = channel
        channel = nil
        feed.clear()
        unseenCounts = [:]
        scrollFollow.reset()
        isAtBottom = true
        serverErrorSeen = false
        status = .idle
        publish()
        await old?.stop()
    }

    private func apply(_ update: ModelMonitorUpdate) {
        switch update {
        case let .status(next):
            status = next
        case let .entry(entry):
            feed.append(entry)
            let retained = feed.contains(id: entry.id)
            if retained { countUnseen(entry) }
            if retained && isVisible(entry) {
                // Empty tab and first entry: a visible append starts following from the end.
                if visibleEntries.isEmpty { scrollFollow.reset() }
                scrollFollow.noteAppend()
            }
        case .serverError:
            serverErrorSeen = true
        case .reset:
            feed.clear()
            unseenCounts = [:]
        }
        publish()
    }

    private func isVisible(_ entry: ModelMonitorEntry) -> Bool {
        ModelMonitorBuffer.includes(entry, component: selectedComponent)
    }

    /// Bounded: only known tabs are counted. Unknown components stay visible in Overview but get no tab count.
    /// Overview-excluded components count only in their own tab.
    private func countUnseen(_ entry: ModelMonitorEntry) {
        let tabs: [ModelMonitorTab]
        switch entry.kind {
        case let .gap(component, _):
            tabs = component.map(Self.tabs(for:)) ?? Self.knownTabs
        case let .event(event):
            tabs = Self.tabs(for: event.component)
        }
        for tab in tabs where !(tab == selectedTab && isAtBottom) {
            unseenCounts[tab, default: 0] += 1
        }
    }

    private static func tabs(for component: String) -> [ModelMonitorTab] {
        var known: [ModelMonitorTab] = []
        if !ModelMonitorChannel.overviewExcludedComponents.contains(component) {
            known.append(.overview)
        }
        if ModelMonitorChannel.components.contains(component) {
            known.append(.component(component))
        }
        return known
    }

    private var selectedComponent: String? {
        if case let .component(component) = selectedTab { component } else { nil }
    }

    private func publish() {
        visibleEntries = feed.visibleEntries(component: selectedComponent)
        callLabels = feed.callLabels(component: selectedComponent)
    }
}

public struct ModelMonitorView: View {
    @ObservedObject var model: ModelMonitorModel
    @ObservedObject var appModel: ZoeAppModel
    private static let bottomID = "model-monitor-bottom"
    private static let scrollSpace = "model-monitor-scroll"

    public init(model: ModelMonitorModel, appModel: ZoeAppModel) { self.model = model; self.appModel = appModel }

    public var body: some View {
        VStack(spacing: 0) {
            if !appModel.modelMonitorEnabled {
                HStack {
                    Text(uiText("Model monitoring is off."))
                    Spacer()
                    Button(uiText("Turn On")) { appModel.setModelMonitorEnabled(true) }
                }.padding(8)
            }
            // Only actionable states stay in the body; the live state is shown in the window title.
            if let actionText = actionableStatusText {
                HStack(spacing: 8) {
                    Text(actionText).font(.callout)
                    Spacer()
                    if model.status == .ended {
                        Button(uiText("Retry")) { Task { await model.retry() } }
                    }
                }
                .padding(8)
            }
            tabBar
            Divider()
            timeline
            if model.serverErrorSeen {
                Text(uiText("Zoe reported a monitor error. The subscription continues."))
                    .font(.caption).foregroundStyle(.red).padding(4)
            }
            HStack {
                Spacer()
                Button(uiText("Clear")) { model.clear() }
                    .controlSize(.small)
            }
            .padding(.horizontal, 8).padding(.vertical, 4)
        }
    }

    /// Window title for the host window. The live state is shown here, not in the body.
    public static func windowTitle(for status: ModelMonitorStatus) -> String {
        uiFormat("Model Monitor · %@", statusLabel(status))
    }

    /// Content sizes for the monitor window. Nonisolated so tests and the app can call them without the main actor.
    public enum WindowSizing {
        public static let minimumContentSize = CGSize(width: 320, height: 360)
        public static let preferredFirstOpenSize = CGSize(width: 900, height: 600)
        /// Space kept free around the window: screen edges, the title bar and the menu bar area.
        public static let screenAllowance = CGSize(width: 40, height: 80)

        /// First-open content size: the preferred size limited to the area that fits on screen. Fitting on screen takes precedence
        /// over the minimum, so on a screen smaller than the minimum the window is smaller than `minimumContentSize`.
        /// Applied only when the window is created; later opens keep the size and position the user left.
        public static func firstOpenContentSize(visible: CGRect) -> CGSize {
            let available = fittingSize(visible: visible)
            return CGSize(width: min(preferredFirstOpenSize.width, available.width),
                          height: min(preferredFirstOpenSize.height, available.height))
        }

        /// Minimum content size the window may be resized to: never more than the area that fits on screen.
        public static func effectiveMinimumSize(visible: CGRect) -> CGSize {
            let available = fittingSize(visible: visible)
            return CGSize(width: min(minimumContentSize.width, available.width),
                          height: min(minimumContentSize.height, available.height))
        }

        /// Visible frame minus the allowance for chrome and margins, never negative.
        private static func fittingSize(visible: CGRect) -> CGSize {
            CGSize(width: max(0, visible.width - screenAllowance.width),
                   height: max(0, visible.height - screenAllowance.height))
        }

    }



    /// Overview is pinned and top-aligned with the first row; component tabs fill two rows in stable order and scroll horizontally on narrow windows.
    /// Height of one tab row: the control's text line plus its vertical padding. Two rows and the spacing between them make the strip height.
    static let tabRowHeight: CGFloat = 24
    static let tabRowSpacing: CGFloat = 4
    static let tabStripVerticalPadding: CGFloat = 6
    static var tabStripHeight: CGFloat { tabRowHeight * 2 + tabRowSpacing }
    /// Overview is a square as tall as the two-row strip, so it sits beside both rows.
    static var overviewSide: CGFloat { tabStripHeight }
    static let firstRowTabCount = 5

    /// Overview is pinned and top-aligned with the first row; component tabs fill two rows in stable order and scroll horizontally on narrow windows.
    /// The strip has an explicit height (two rows), so the timeline keeps the remaining height and no child's ideal size drives the layout.
    /// The first row is fixed at five tabs, so tabs appended to the list do not move existing tabs between rows.
    private var tabBar: some View {
        let components = ModelMonitorChannel.components
        let split = Self.firstRowTabCount
        return HStack(alignment: .top, spacing: 0) {
            overviewButton
                .padding(.trailing, 8)
            Color.secondary.opacity(0.3).frame(width: 1, height: Self.tabStripHeight)
            ScrollView(.horizontal) {
                VStack(alignment: .leading, spacing: Self.tabRowSpacing) {
                    HStack(spacing: 4) {
                        ForEach(Array(components.prefix(split)), id: \.self) { component in
                            tabButton(.component(component), label: componentLabel(component))
                        }
                    }
                    .frame(height: Self.tabRowHeight, alignment: .leading)
                    HStack(spacing: 4) {
                        ForEach(Array(components.dropFirst(split)), id: \.self) { component in
                            tabButton(.component(component), label: componentLabel(component))
                        }
                    }
                    .frame(height: Self.tabRowHeight, alignment: .leading)
                }
                .padding(.leading, 8)
            }
            .frame(height: Self.tabStripHeight)
        }
        .frame(height: Self.tabStripHeight)
        .padding(.horizontal, 8).padding(.vertical, Self.tabStripVerticalPadding)
    }

    /// Visible label in the square pinned beside the component rows. It stays on one line, shrinking slightly if the localized text is wide.
    private var overviewButton: some View {
        let selected = model.selectedTab == .overview
        return Button { model.select(.overview) } label: {
            Text(uiText("Overview"))
                .font(.system(size: 11, weight: .medium))
                .lineLimit(1)
                .minimumScaleFactor(0.7)
                .padding(.horizontal, 2)
                .frame(width: Self.overviewSide, height: Self.overviewSide)
                .background(selected ? Color.accentColor.opacity(0.2) : Color.clear, in: RoundedRectangle(cornerRadius: 10))
        }
        .buttonStyle(.plain)
        .help(uiText("Overview"))
        .accessibilityLabel(uiText("Overview"))
        .accessibilityAddTraits(selected ? .isSelected : [])
    }

    private func tabButton(_ tab: ModelMonitorTab, label: String) -> some View {
        let selected = model.selectedTab == tab
        return Button { model.select(tab) } label: {
            Text(label).font(.callout)
                .padding(.horizontal, 8).padding(.vertical, 4)
                .background(selected ? Color.accentColor.opacity(0.2) : Color.clear, in: RoundedRectangle(cornerRadius: 6))
        }
        .buttonStyle(.plain)
        // Width follows the label so it is never clipped; height is the row height so the strip cannot grow with font metrics.
        .fixedSize(horizontal: true, vertical: false)
        .frame(height: Self.tabRowHeight)
        .accessibilityAddTraits(selected ? .isSelected : [])
    }

    @ViewBuilder private var timeline: some View {
        if model.visibleEntries.isEmpty {
            Text(uiText("No events yet.")).foregroundStyle(.secondary)
                .frame(maxWidth: .infinity, maxHeight: .infinity)
        } else {
            monitorList
                // A new view per tab: geometry from the outgoing tab's list cannot reach the new tab.
                .id(model.selectedTab)
        }
    }

    private var monitorList: some View {
        let tab = model.selectedTab
        let disclosureRevision = model.disclosureRevision
        return ScrollViewReader { proxy in
            ScrollView {
                VStack(alignment: .leading, spacing: 8) {
                    ForEach(model.visibleEntries) { entry in
                        row(entry)
                    }
                    Color.clear.frame(height: 1).id(Self.bottomID)
                }
                .padding(8)
                .background(GeometryReader { geometry in
                    Color.clear.preference(key: ScrollMetricsKey.self, value: ScrollMetrics(
                        contentHeight: Double(geometry.size.height),
                        contentBottom: Double(geometry.frame(in: .named(Self.scrollSpace)).maxY)))
                })
            }
            .coordinateSpace(name: Self.scrollSpace)
            .background(GeometryReader { geometry in
                Color.clear.preference(key: ScrollMetricsKey.self, value: ScrollMetrics(
                    viewportHeight: Double(geometry.size.height), disclosureRevision: disclosureRevision))
            })
            .onPreferenceChange(ScrollMetricsKey.self) { metrics in
                // Both values come from the same layout pass, so the distance is never computed from a stale viewport.
                guard metrics.disclosureRevision == model.disclosureRevision,
                      let viewportHeight = metrics.viewportHeight, let contentHeight = metrics.contentHeight,
                      let contentBottom = metrics.contentBottom else { return }
                model.measure(tab: tab, contentHeight: contentHeight, distanceFromBottom: contentBottom - viewportHeight)
            }
            .onAppear { proxy.scrollTo(Self.bottomID, anchor: .bottom) }
            .onChange(of: model.visibleEntries.last?.id) { _, _ in
                if model.isAtBottom { proxy.scrollTo(Self.bottomID, anchor: .bottom) }
            }
            .overlay(alignment: .bottom) {
                if !model.isAtBottom {
                    Button {
                        model.jumpToLatest()
                        proxy.scrollTo(Self.bottomID, anchor: .bottom)
                    } label: {
                        Label(jumpTitle, systemImage: "arrow.down.circle.fill").font(.callout)
                    }
                    .buttonStyle(.borderedProminent)
                    .controlSize(.small)
                    .padding(8)
                }
            }
        }
    }

    private var jumpTitle: String {
        let count = model.unseenInSelectedTab
        return count > 0 ? uiFormat("%d new · Jump to latest", count) : uiText("Jump to latest")
    }

    @ViewBuilder private func row(_ entry: ModelMonitorEntry) -> some View {
        switch entry.kind {
        case .gap:
            // Gap marker: appearance and location are unchanged.
            Label(uiText("Events may be missing here."), systemImage: "exclamationmark.triangle")
                .font(.caption).foregroundStyle(.orange)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.vertical, 4)
        case let .event(event):
            VStack(alignment: .leading, spacing: 8) {
                // Explicit fresh-context marker: shown only when the source affirmed a new conversation, with or without an ID.
                if event.conversationStart {
                    Label(uiText("New conversation"), systemImage: "arrow.turn.down.right")
                        .font(.caption).foregroundStyle(.secondary)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(.vertical, 2)
                }
                ModelMonitorEventRow(
                    event: event,
                    shortCallID: model.callLabels[event.callID] ?? event.callID,
                    placement: placement(event.kind),
                    componentLabel: componentLabel(event.component),
                    kindLabel: kindLabel(event.kind),
                    noteDisclosure: model.noteDisclosure
                )
            }
        }
    }

    /// Model replies sit left, Zoe requests right, and errors and tool activity span the full width.
    private func placement(_ kind: ModelMonitorEventKind) -> ModelMonitorEventRow.Placement {
        switch kind {
        case .response: .leading
        case .request: .trailing
        case .error, .toolCall, .toolResult: .fullWidth
        }
    }

    private func kindLabel(_ kind: ModelMonitorEventKind) -> String {
        switch kind {
        case .request: uiText("Request")
        case .response: uiText("Reply")
        case .error: uiText("Error")
        case .toolCall: uiText("Tool call")
        case .toolResult: uiText("Tool result")
        }
    }

    /// Only states the user must act on or that explain missing data stay in the body.
    private var actionableStatusText: String? {
        switch model.status {
        case .reconnecting, .ended, .unauthorized: Self.statusLabel(model.status)
        case .idle, .connecting, .subscribing, .live: nil
        }
    }

    static func statusLabel(_ status: ModelMonitorStatus) -> String {
        switch status {
        case .idle: uiText("Not monitoring")
        case .connecting: uiText("Connecting…")
        case .subscribing: uiText("Subscribing…")
        case .live: uiText("Live")
        case .reconnecting: uiText("Reconnecting. Events during the gap were not received.")
        case .ended: uiText("Monitoring ended. Retry to resume.")
        case .unauthorized: uiText("The instance key was rejected. Replace it in Settings to monitor.")
        }
    }

    private func componentLabel(_ component: String) -> String {
        switch component {
        case "register": uiText("Register")
        case "compact": uiText("Compact")
        case "steward": uiText("Steward")
        case "ui_controller": uiText("UI controller")
        case "task_summary": uiText("Task summary")
        case "worker": uiText("Worker")
        case "worker_rotation": uiText("Worker rotation")
        case "memory_write": uiText("Memory write")
        case "memory_ingestion": uiText("Memory ingestion")
        case "recall": uiText("Recall")
        case "opencode_context": uiText("OpenCode")
        default: component
        }
    }
}

/// One event card. The payload is collapsed to a preview; expansion shows the full text.
private struct ModelMonitorEventRow: View {
    enum Placement { case leading, trailing, fullWidth }

    let event: ModelMonitorEvent
    /// Collision-aware label from the model; the full call ID stays in the tooltip and accessibility label.
    let shortCallID: String
    let placement: Placement
    let componentLabel: String
    let kindLabel: String
    let noteDisclosure: () -> Void
    @State private var expanded = false
    @State private var copied = false
    @State private var copyReset: Task<Void, Never>?

    var body: some View {
        HStack(spacing: 0) {
            if placement == .trailing { Spacer(minLength: 40) }
            card
            if placement == .leading { Spacer(minLength: 40) }
        }
    }

    private var card: some View {
        VStack(alignment: .leading, spacing: 4) {
            HStack(spacing: 6) {
                Text(kindLabel).font(.caption.weight(.semibold))
                    .foregroundStyle(event.kind == .error ? Color.red : Color.secondary)
                    .fixedSize(horizontal: true, vertical: false)
                    .textSelection(.enabled)
                Text(componentLabel).font(.caption2)
                    .padding(.horizontal, 6).padding(.vertical, 1)
                    .background(Color.primary.opacity(0.08), in: Capsule())
                    .fixedSize(horizontal: true, vertical: false)
                    .textSelection(.enabled)
                if let model = event.model {
                    Text(model).font(.caption2.monospaced()).foregroundStyle(.secondary)
                        .lineLimit(1).truncationMode(.middle)
                        .textSelection(.enabled)
                        .help(model)
                }
                if let effort = event.reasoningEffort {
                    Text(uiFormat("Effort: %@", effort)).font(.caption2).foregroundStyle(.secondary)
                        .lineLimit(1)
                        .textSelection(.enabled)
                }
                if let time = event.time {
                    Text(time.formatted(date: .omitted, time: .standard)).font(.caption2).foregroundStyle(.secondary)
                        .fixedSize(horizontal: true, vertical: false)
                        .textSelection(.enabled)
                }
                Text(shortCallID).font(.caption2.monospaced()).foregroundStyle(.secondary)
                    .lineLimit(1).truncationMode(.middle)
                    .layoutPriority(-1)
                    .textSelection(.enabled)
                    .help(event.callID)
                    .accessibilityLabel(uiFormat("Call ID %@", event.callID))
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            notices
            payload
            if let usage = event.usageText {
                Text("usage:\n" + usage).font(.caption.monospaced()).textSelection(.enabled)
                    .frame(maxWidth: .infinity, alignment: .leading)
            }
        }
        .padding(8)
        .frame(maxWidth: placement == .fullWidth ? .infinity : nil, alignment: .leading)
        .background(background, in: RoundedRectangle(cornerRadius: 8))
        .onDisappear {
            copyReset?.cancel()
            copyReset = nil
            copied = false
        }
    }

    private var workerSourceLabel: String? {
        guard event.component == "worker" else { return nil }
        switch event.kind {
        case .request: return uiText("Sent to OpenCode")
        case .response: return uiText("Read from OpenCode")
        default: return nil
        }
    }

    private var incompleteReasonNames: [String] {
        event.incompleteReasons.compactMap { code in
            switch code {
            case "source_unavailable": return uiText("source unavailable")
            case "unsupported_structure": return uiText("unsupported structure")
            case "opaque_reasoning": return uiText("opaque reasoning")
            case "previous_context_reference": return uiText("previous context reference")
            case "attachment_unavailable": return uiText("attachment unavailable")
            case "attachment_omitted": return uiText("attachment omitted")
            case "unfinished_content": return uiText("unfinished content")
            case "attachment_rejected": return uiText("attachment rejected")
            default: return nil
            }
        }
    }

    @ViewBuilder private var notices: some View {
        let source = workerSourceLabel
        if event.truncated || event.incomplete || source != nil {
            HStack(spacing: 8) {
                if event.truncated {
                    Label(uiText("Truncated by Zoe"), systemImage: "scissors")
                        .foregroundStyle(.orange)
                }
                if let source {
                    Text(source).foregroundStyle(.secondary)
                } else if event.incomplete {
                    Label(uiText("Incomplete at source"), systemImage: "questionmark.circle")
                        .foregroundStyle(.orange)
                    if !incompleteReasonNames.isEmpty {
                        Text(incompleteReasonNames.joined(separator: ", ")).foregroundStyle(.secondary)
                    }
                }
            }
            .font(.caption)
        }
    }

    @ViewBuilder private var payload: some View {
        // Display shows readable text; Copy still copies the complete formatted JSON.
        if let sections = event.requestSections(embeddedJSON: event.rendersEmbeddedJSON) {
            InitialContextGroups(sections: sections, event: event, copied: copied, noteDisclosure: noteDisclosure) {
                if let full = event.formattedPayload { copyPayload(full) }
            }
        } else if let full = event.formattedPayload, !event.attachments.isEmpty, let text = event.payloadText {
            let supplement = event.attachmentSupplement
            let preview = ModelMonitorPreview(text + (supplement.isEmpty ? "" : "\n\n" + supplement))
            payloadActions(full, expandable: preview.isCut)
            if expanded || !preview.isCut {
                AttachmentPartsView(parts: event.readableAttachmentParts)
                if !supplement.isEmpty { Text(supplement).font(.caption.monospaced()).textSelection(.enabled) }
            } else {
                Text(preview.text).font(.caption.monospaced()).textSelection(.enabled)
            }
        } else if let full = event.formattedPayload {
            let embedded = event.rendersEmbeddedJSON
            let whole = event.readableText(embeddedJSON: embedded)
            let preview = ModelMonitorPreview(whole)
            payloadActions(full, expandable: preview.isCut)
            Text(expanded ? whole : preview.text)
                .font(.caption.monospaced()).textSelection(.enabled)
                .frame(maxWidth: .infinity, alignment: .leading)
        }
    }

    private func payloadActions(_ full: String, expandable: Bool) -> some View {
        HStack(spacing: 12) {
            if expandable {
                Button(expanded ? uiText("Show less") : uiText("Show full payload")) {
                    updateMonitorDisclosure(noteDisclosure) { expanded.toggle() }
                }
            }
            Button(copied ? uiText("Copied") : uiText("Copy")) { copyPayload(full) }
        }
        .buttonStyle(.link)
        .font(.caption)
    }

    /// "Copied" shows only when the pasteboard accepted the write, and reverts after a short delay.
    private func copyPayload(_ text: String) {
        NSPasteboard.general.clearContents()
        guard NSPasteboard.general.setString(text, forType: .string) else {
            copyReset?.cancel()
            copied = false
            return
        }
        copied = true
        copyReset?.cancel()
        copyReset = Task { @MainActor in
            try? await Task.sleep(for: .seconds(1.5))
            guard !Task.isCancelled else { return }
            copied = false
        }
    }

    private var background: Color {
        switch event.kind {
        case .request: Color.accentColor.opacity(0.12)
        case .response: Color.secondary.opacity(0.12)
        case .error: Color.red.opacity(0.12)
        case .toolCall, .toolResult: Color.primary.opacity(0.05)
        }
    }
}

private struct InitialContextGroups: View {
    private struct SectionKey: Hashable {
        let path: [Int]
    }

    let sections: [ModelMonitorRequestSection]
    let event: ModelMonitorEvent
    let copied: Bool
    let noteDisclosure: () -> Void
    let copy: () -> Void
    @State private var opened: Set<SectionKey> = []

    var body: some View {
        let keys = allKeys
        let allOpen = !keys.isEmpty && keys.allSatisfy { opened.contains($0) }
        VStack(alignment: .leading, spacing: 6) {
            HStack(spacing: 12) {
                if !keys.isEmpty {
                    Button(allOpen ? uiText("Collapse all") : uiText("Expand all")) {
                        updateMonitorDisclosure(noteDisclosure) { opened = allOpen ? [] : Set(keys) }
                    }
                }
                Button(copied ? uiText("Copied") : uiText("Copy"), action: copy)
            }
            .buttonStyle(.link)
            .font(.caption)
            LazyVStack(alignment: .leading, spacing: 6) {
                ForEach(sections) { section in
                    if case .message = section.kind {
                        InlineRequestMessage(section: section, title: title(section, nested: false), noteDisclosure: noteDisclosure)
                    } else if case .unindexed = section.kind {
                        attachmentBody(section)
                    } else {
                        group(section, path: [section.id], depth: 0)
                    }
                }
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    private var allKeys: [SectionKey] {
        func keys(_ section: ModelMonitorRequestSection, path: [Int]) -> [SectionKey] {
            [SectionKey(path: path)] + section.children.flatMap { keys($0, path: path + [$0.id]) }
        }
        return sections.flatMap { section -> [SectionKey] in
            guard case .field = section.kind else { return [] }
            return keys(section, path: [section.id])
        }
    }

    private func group(_ section: ModelMonitorRequestSection, path: [Int], depth: Int) -> AnyView {
        let key = SectionKey(path: path)
        return AnyView(VStack(alignment: .leading, spacing: 4) {
            disclosure(key, title: title(section, nested: depth > 0), detail: sizeLabel(section), indent: CGFloat(depth * 16))
            if opened.contains(key) {
                if section.children.isEmpty {
                    attachmentBody(section).padding(.leading, CGFloat((depth + 1) * 16))
                } else {
                    ForEach(section.children) { child in
                        group(child, path: path + [child.id], depth: depth + 1)
                    }
                }
            }
        })
    }

    private func disclosure(_ key: SectionKey, title: String, detail: String, indent: CGFloat) -> some View {
        let open = opened.contains(key)
        return Button {
            updateMonitorDisclosure(noteDisclosure) {
                if open { opened.remove(key) } else { opened.insert(key) }
            }
        } label: {
            HStack(spacing: 6) {
                Image(systemName: open ? "chevron.down" : "chevron.right")
                    .frame(width: 10)
                Text(title).font(.caption.weight(.semibold))
                Text(detail).font(.caption).foregroundStyle(.secondary)
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .padding(.leading, indent)
        .accessibilityAddTraits(open ? .isSelected : [])
    }

    private func bodyText(_ text: String) -> some View {
        Text(text)
            .font(.caption.monospaced()).textSelection(.enabled)
            .frame(maxWidth: .infinity, alignment: .leading)
    }

    private func attachmentBody(_ section: ModelMonitorRequestSection) -> some View {
        AttachmentPartsView(parts: event.partsForSection(section))
    }

    private func sizeLabel(_ section: ModelMonitorRequestSection) -> String {
        if let count = section.toolDefinitionCount {
            return count == 1 ? uiText("1 tool") : uiFormat("%d tools", count)
        }
        let bytes = ByteCountFormatter.string(fromByteCount: Int64(section.byteCount), countStyle: .file)
        guard !section.children.isEmpty else { return bytes }
        let count = section.children.count
        let items = count == 1 ? uiText("1 item") : uiFormat("%d items", count)
        return "\(items) · \(bytes)"
    }

    private func title(_ section: ModelMonitorRequestSection, nested: Bool) -> String {
        switch section.kind {
        case let .message(role, complete):
            let label = roleLabel(role)
            return complete ? label : uiFormat("%@ (incomplete)", label)
        case .unindexed:
            return uiText("Unindexed text")
        case let .field(key):
            return nested ? section.title : fieldLabel(key)
        }
    }

    private func roleLabel(_ role: String) -> String {
        switch role {
        case "system": uiText("System")
        case "developer": uiText("Developer")
        case "user": uiText("User")
        case "assistant": uiText("Assistant")
        case "tool": uiText("Tool")
        case "function": uiText("Function")
        case "tool_call": uiText("Tool call")
        case "tool_result": uiText("Tool result")
        default: role
        }
    }

    private func fieldLabel(_ key: String) -> String {
        switch key {
        case "instructions": uiText("Instructions")
        case "agent system": uiText("Agent system")
        case "built-in default": uiText("Built-in default")
        case "model identity": uiText("Model identity")
        case "plugin": uiText("Plugin")
        case "outbound system": uiText("Outbound system")
        case "tools": uiText("Tools")
        case "tool_changes": uiText("Tool changes")
        case "options": uiText("Options")
        default: key
        }
    }
}

private struct InlineRequestMessage: View {
    let section: ModelMonitorRequestSection
    let title: String
    let noteDisclosure: () -> Void
    @State private var expanded = false

    var body: some View {
        let text = section.body
        let preview = ModelMonitorPreview(text)
        VStack(alignment: .leading, spacing: 4) {
            Text(title).font(.caption.weight(.semibold))
            if preview.isCut {
                Button(expanded ? uiText("Show less") : uiText("Show full payload")) {
                    updateMonitorDisclosure(noteDisclosure) { expanded.toggle() }
                }
                .buttonStyle(.link)
                .font(.caption)
            }
            Text(expanded ? text : preview.text)
                .font(.caption.monospaced()).textSelection(.enabled)
                .frame(maxWidth: .infinity, alignment: .leading)
        }
    }
}

private func updateMonitorDisclosure(_ willChange: () -> Void, _ update: () -> Void) {
    var transaction = Transaction(animation: nil)
    transaction.disablesAnimations = true
    if #available(macOS 15.0, *) {
        transaction.scrollContentOffsetAdjustmentBehavior = .disabled
    }
    withTransaction(transaction) {
        willChange()
        update()
    }
}

private extension ModelMonitorEvent {
    func partsForSection(_ section: ModelMonitorRequestSection) -> [ModelMonitorAttachmentPart] {
        guard let range = section.textRange, attachments.contains(where: { $0.start >= range.lowerBound && $0.end <= range.upperBound }) else { return [.text(section.body)] }
        return attachmentParts(in: range)
    }
}

private struct AttachmentPartsView: View {
    let parts: [ModelMonitorAttachmentPart]
    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            ForEach(Array(parts.enumerated()), id: \.offset) { _, part in
                switch part {
                case let .text(text):
                    Text(text).font(.caption.monospaced()).textSelection(.enabled)
                        .frame(maxWidth: .infinity, alignment: .leading)
                case let .attachment(attachment):
                    AttachmentView(attachment: attachment)
                }
            }
        }
    }
}

private struct AttachmentView: View {
    let attachment: ModelMonitorAttachment
    @State private var player: AVAudioPlayer?
    @State private var actionError: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            Text(attachment.filename ?? "\(attachment.kind.capitalized) attachment").font(.caption.weight(.semibold)).textSelection(.enabled)
            if attachment.kind == "image", let data = attachment.data, let image = NSImage(data: data) {
                Image(nsImage: image).resizable().scaledToFit().frame(maxWidth: 320, maxHeight: 240)
            }
            if attachment.kind == "audio", let data = attachment.data {
                Button(uiText("Play")) {
                    do {
                        let audio = try AVAudioPlayer(data: data)
                        guard audio.play() else { actionError = uiText("Unable to play audio"); return }
                        player = audio
                        actionError = nil
                    } catch { actionError = uiText("Unable to play audio") }
                }
            }
            if let data = attachment.data {
                Button(uiText("Save")) {
                    let panel = NSSavePanel()
                    panel.nameFieldStringValue = URL(fileURLWithPath: attachment.filename ?? "attachment").lastPathComponent
                    if panel.runModal() == .OK, let url = panel.url {
                        do { try data.write(to: url); actionError = nil }
                        catch { actionError = uiText("Unable to save attachment") }
                    }
                }
            } else if let reference = attachment.reference {
                Text(reference).font(.caption.monospaced()).textSelection(.enabled)
            }
            if let actionError { Text(actionError).font(.caption).foregroundStyle(.red) }
        }
        .onDisappear { player?.stop() }
    }
}

/// Timeline geometry from one layout pass. Each field is set only by its own source view; `reduce` merges them.
private struct ScrollMetrics: Equatable {
    var viewportHeight: Double?
    var disclosureRevision: Int?
    var contentHeight: Double?
    /// Content bottom edge in the scroll view's coordinates; the viewport bottom is `viewportHeight`.
    var contentBottom: Double?

    init(viewportHeight: Double? = nil, disclosureRevision: Int? = nil) {
        self.viewportHeight = viewportHeight
        self.disclosureRevision = disclosureRevision
    }

    init(contentHeight: Double, contentBottom: Double) {
        self.contentHeight = contentHeight
        self.contentBottom = contentBottom
    }
}

private struct ScrollMetricsKey: PreferenceKey {
    static let defaultValue = ScrollMetrics()
    static func reduce(value: inout ScrollMetrics, nextValue: () -> ScrollMetrics) {
        let next = nextValue()
        value.viewportHeight = next.viewportHeight ?? value.viewportHeight
        value.disclosureRevision = next.disclosureRevision ?? value.disclosureRevision
        value.contentHeight = next.contentHeight ?? value.contentHeight
        value.contentBottom = next.contentBottom ?? value.contentBottom
    }
}

/// Collapsed view of a payload. `text` is a display preview only; `isCut` tells the reader that more text exists.
private struct ModelMonitorPreview {
    static let maxLines = 12
    static let maxCharacters = 600

    let text: String
    let totalCount: Int

    var isCut: Bool { text.count < totalCount }

    init(_ full: String) {
        totalCount = full.count
        var head = String(full.prefix(Self.maxCharacters))
        let lines = head.split(separator: "\n", omittingEmptySubsequences: false)
        if lines.count > Self.maxLines {
            head = lines.prefix(Self.maxLines).joined(separator: "\n")
        }
        text = head
    }
}
#endif

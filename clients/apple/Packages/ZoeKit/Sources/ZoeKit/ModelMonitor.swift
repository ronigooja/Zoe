import CryptoKit
import Foundation

/// One request block inside `payload.text`: UTF-8 byte offsets over the block content only, `end` exclusive.
/// Headings and separators are implied by the canonical labels and are verified, never stored.
public struct ModelMonitorSpan: Equatable, Sendable {
    public let role: String
    public let start: Int
    public let end: Int
    /// False when the block continues past the captured text; its `end` is the capture cut.
    public let complete: Bool

    public init(role: String, start: Int, end: Int, complete: Bool) {
        self.role = role
        self.start = start
        self.end = end
        self.complete = complete
    }

    static let roles: Set<String> = ["system", "developer", "user", "assistant", "tool", "function", "tool_call", "tool_result"]

    /// Heading label as the source writes it.
    static func label(_ role: String) -> String {
        switch role {
        case "tool_call": "Tool call"
        case "tool_result": "Tool result"
        default: role
        }
    }

    /// Strict: any malformed span drops the whole set. Checks roles, ordering, UTF-8 boundaries, the exact heading before
    /// each block (`label:\n` first, `\n\n` plus heading after an earlier block), and that only the last block may be incomplete,
    /// ending at the capture cut. Text after the last span is not spanned; it is shown raw.
    static func validated(_ spans: [ModelMonitorSpan]?, text: String?, truncated: Bool) -> [ModelMonitorSpan]? {
        guard let spans, !spans.isEmpty, let text else { return nil }
        let bytes = Array(text.utf8)
        var previousEnd: Int?
        for (index, span) in spans.enumerated() {
            guard roles.contains(span.role), span.start >= 0, span.start <= span.end, span.end <= bytes.count,
                  isBoundary(span.start, bytes), isBoundary(span.end, bytes) else { return nil }
            if !span.complete && (!truncated || index != spans.count - 1 || span.end != bytes.count || span.end == span.start) { return nil }
            let header = Array((label(span.role) + ":\n").utf8)
            let headerStart = span.start - header.count
            guard headerStart >= 0, Array(bytes[headerStart..<span.start]) == header else { return nil }
            if let previousEnd, headerStart < previousEnd + 2 { return nil }
            if headerStart > 0 {
                guard headerStart >= 2, bytes[headerStart - 2] == 0x0A, bytes[headerStart - 1] == 0x0A else { return nil }
            }
            previousEnd = span.end
        }
        return spans
    }

    private static func isBoundary(_ index: Int, _ bytes: [UInt8]) -> Bool {
        index == bytes.count || (bytes[index] & 0xC0) != 0x80
    }
}

public enum ModelMonitorStatus: Equatable, Sendable {
    case idle, connecting, subscribing, live, reconnecting, ended, unauthorized
}

public enum ModelMonitorEventKind: String, Equatable, Sendable {
    case request, response, error
    case toolCall = "tool_call"
    case toolResult = "tool_result"
}

struct ModelMonitorContextSource: Decodable, Equatable, Sendable {
    struct Item: Decodable, Equatable, Sendable {
        let start: Int
        let end: Int
        let key: String
    }

    let start: Int
    let end: Int
    let source: String
    let items: [Item]?
}

public struct ModelMonitorRequestSection: Identifiable, Equatable, Sendable {
    public enum Kind: Equatable, Sendable {
        case message(role: String, complete: Bool)
        case unindexed
        case field(key: String)
    }

    public let id: Int
    public let kind: Kind
    public let title: String
    public var body: String { content.rendered }
    public let children: [ModelMonitorRequestSection]
    public let textRange: Range<Int>?
    public var byteCount: Int { content.byteCount }
    public var toolDefinitionCount: Int? {
        guard kind == .field(key: "tools"), case let .field(value, _) = content else { return nil }
        if case let .array(definitions) = value { return definitions.count }
        if case let .object(groups) = value, groups["tools"] != nil, groups["functions"] != nil {
            return children.compactMap { child in
                if case let .field(.array(definitions), _) = child.content { return definitions.count }
                return nil
            }.reduce(0, +)
        }
        return nil
    }
    private let content: Content

    fileprivate init(id: Int, kind: Kind, title: String, content: Content, children: [ModelMonitorRequestSection], textRange: Range<Int>?) {
        self.id = id
        self.kind = kind
        self.title = title
        self.content = content
        self.children = children
        self.textRange = textRange
    }

    fileprivate enum Content: Equatable, Sendable {
        case literal(String)
        case message(String, role: String, complete: Bool, embeddedJSON: Bool)
        case field(JSONValue, embeddedJSON: Bool)

        var byteCount: Int {
            switch self {
            case let .literal(text), let .message(text, _, _, _): text.utf8.count
            case let .field(value, _): (try? JSONEncoder().encode(value).count) ?? 0
            }
        }

        var rendered: String {
            switch self {
            case let .literal(text): text
            case let .message(text, role, complete, embeddedJSON):
                ModelMonitorPayloadText.renderBlock(role, text, complete: complete, embeddedJSON: embeddedJSON)
            case let .field(value, embeddedJSON):
                ModelMonitorPayloadText.render(value, embeddedJSON: embeddedJSON)
            }
        }
    }
}

private struct ModelMonitorRequestDraft {
    let kind: ModelMonitorRequestSection.Kind
    let title: String
    let content: ModelMonitorRequestSection.Content
    var children: [ModelMonitorRequestDraft] = []
    var textRange: Range<Int>? = nil

    func section(id: Int) -> ModelMonitorRequestSection {
        ModelMonitorRequestSection(id: id, kind: kind, title: title, content: content,
                                   children: children.enumerated().map { $0.element.section(id: $0.offset) }, textRange: textRange)
    }
}

public struct ModelMonitorEvent: Equatable, Sendable {
    public let component: String
    public let callID: String
    public let time: Date?
    public let kind: ModelMonitorEventKind
    public let payload: JSONValue?
    public private(set) var payloadByteCount: Int
    public let truncated: Bool
    public let conversationID: String?
    /// Affirmative fresh-context marker. `false` only means not known to be fresh, never that the context continued.
    public let conversationStart: Bool
    /// The source could not observe all content. Distinct from `truncated`, which means Zoe shortened the payload.
    public let incomplete: Bool
    public let incompleteReasons: [String]
    /// Block ranges of `payloadText`, validated on creation. Nil when absent or malformed; the payload still shows.
    public let requestSpans: [ModelMonitorSpan]?
    private let contextSources: [ModelMonitorContextSource]

    public init(component: String, callID: String, time: Date?, kind: ModelMonitorEventKind, payload: JSONValue?, truncated: Bool,
                conversationID: String? = nil, conversationStart: Bool = false, incomplete: Bool = false,
                 requestSpans: [ModelMonitorSpan]? = nil) {
        self.init(component: component, callID: callID, time: time, kind: kind, payload: payload,
                  truncated: truncated, conversationID: conversationID, conversationStart: conversationStart,
                  incomplete: incomplete, requestSpans: requestSpans, contextSources: [])
    }

    init(component: String, callID: String, time: Date?, kind: ModelMonitorEventKind, payload: JSONValue?, truncated: Bool,
         conversationID: String? = nil, conversationStart: Bool = false, incomplete: Bool = false,
         requestSpans: [ModelMonitorSpan]? = nil, contextSources: [ModelMonitorContextSource], payloadByteCount: Int? = nil, incompleteReasons: [String] = []) {
        self.component = component
        self.callID = callID
        self.time = time
        self.kind = kind
        self.payload = payload
        self.payloadByteCount = payloadByteCount ?? (payload.flatMap { try? JSONEncoder().encode($0).count } ?? 0)
        self.truncated = truncated
        self.conversationID = conversationID
        self.conversationStart = conversationStart
        self.incomplete = incomplete
        self.incompleteReasons = incompleteReasons
        self.requestSpans = component == "opencode_context" && kind == .request
            ? ModelMonitorSpan.validated(requestSpans, text: Self.text(of: payload), truncated: truncated) : nil
        self.contextSources = component == "opencode_context" && kind == .request && conversationStart ? contextSources : []
    }

    /// The `text` field of an OpenCode-style payload, if present.
    public var payloadText: String? { Self.text(of: payload) }

    public var usageText: String? {
        guard kind == .response, case let .object(object)? = payload, let usage = object["usage"] else { return nil }
        return ModelMonitorPayloadText.render(usage)
    }

    static func text(of payload: JSONValue?) -> String? {
        guard case let .object(object)? = payload, case let .string(text)? = object["text"] else { return nil }
        return text
    }

    /// Readable full view. Span-backed requests render block by block; other payloads use the generic renderer. Copy still uses `formattedPayload`.
    public func readableText(embeddedJSON: Bool) -> String {
        let body = bodyText(embeddedJSON: embeddedJSON)
        guard let structure = requestStructure else { return body }
        let rendered = ModelMonitorPayloadText.render(structure, embeddedJSON: embeddedJSON)
        return body.isEmpty ? rendered : body + "\n\n" + rendered
    }

    public var hasInitialContext: Bool {
        guard requestContext, conversationStart, case let .object(object)? = payload else { return false }
        return object.contains { key, value in key != "model" && !(key == "text" && value == .string("")) }
    }

    public func requestSections(embeddedJSON: Bool) -> [ModelMonitorRequestSection]? {
        guard hasInitialContext, case let .object(object)? = payload else { return nil }
        let literal = truncated || incomplete
        var drafts: [ModelMonitorRequestDraft] = []
        if let text = payloadText, !text.isEmpty {
            drafts += textDrafts(text, embeddedJSON: embeddedJSON)
        }
        let fields = object.filter { key, _ in key != "attachments" && !Self.requestMetadataKeys.contains(key) && !(key == "text" && payloadText != nil) }
        for (key, value) in fields.sorted(by: { $0.key < $1.key }) {
            drafts.append(ModelMonitorRequestDraft(kind: .field(key: key), title: key,
                                                   content: .field(value, embeddedJSON: embeddedJSON && !literal)))
        }
        let structure = object.filter { Self.requestStructureKeys.contains($0.key) && $0.key != "options" && $0.key != "tools" }
        for (key, value) in structure.sorted(by: { $0.key < $1.key }) {
            drafts.append(ModelMonitorRequestDraft(kind: .field(key: key), title: key,
                                                    content: .field(value, embeddedJSON: embeddedJSON)))
        }
        let tools = object["tools"]
        let functions: JSONValue?
        if case let .object(options)? = object["options"] { functions = options["functions"] } else { functions = nil }
        if let tools, let functions {
            let children = [("tools", tools), ("functions", functions)].map { key, value in
                ModelMonitorRequestDraft(kind: .field(key: key), title: key, content: .field(value, embeddedJSON: embeddedJSON),
                                         children: Self.toolDrafts(value, embeddedJSON: embeddedJSON))
            }
            drafts.append(ModelMonitorRequestDraft(kind: .field(key: "tools"), title: "tools",
                                                  content: .field(.object(["tools": tools, "functions": functions]), embeddedJSON: embeddedJSON), children: children))
        } else if let value = tools ?? functions {
            drafts.append(ModelMonitorRequestDraft(kind: .field(key: "tools"), title: "tools",
                                                  content: .field(value, embeddedJSON: embeddedJSON),
                                                  children: Self.toolDrafts(value, embeddedJSON: embeddedJSON)))
        }
        return drafts.enumerated().map { index, draft in
            draft.section(id: index)
        }
    }

    private static func toolDrafts(_ value: JSONValue, embeddedJSON: Bool) -> [ModelMonitorRequestDraft] {
        guard case let .array(tools) = value else { return [] }
        return tools.enumerated().map { index, tool in
            var name: String?
            if case let .object(fields) = tool {
                name = nonEmptyString(fields["name"])
                for key in ["function", "custom"] where name == nil {
                    if case let .object(definition)? = fields[key] { name = nonEmptyString(definition["name"]) }
                }
                name = name ?? nonEmptyString(fields["server_label"]) ?? nonEmptyString(fields["type"])
            }
            let title = name ?? "#\(index + 1)"
            return ModelMonitorRequestDraft(kind: .field(key: title), title: title, content: .field(tool, embeddedJSON: embeddedJSON))
        }
    }

    private func textDrafts(_ text: String, embeddedJSON: Bool) -> [ModelMonitorRequestDraft] {
        guard let spans = requestSpans else { return [ModelMonitorRequestDraft(kind: .unindexed, title: "", content: .literal(text), textRange: 0..<text.utf8.count)] }
        let bytes = Array(text.utf8)
        let sources = contextSources.sorted { $0.start < $1.start }
        var sourceIndex = 0
        var drafts: [ModelMonitorRequestDraft] = []
        var cursor = 0
        for span in spans {
            let label = ModelMonitorSpan.label(span.role)
            let headerStart = span.start - (label + ":\n").utf8.count
            if cursor < headerStart {
                let gap = String(decoding: bytes[cursor..<headerStart], as: UTF8.self)
                if cursor == 0 || gap != "\n\n" {
                    drafts.append(ModelMonitorRequestDraft(kind: .unindexed, title: "", content: .literal(gap), textRange: cursor..<headerStart))
                }
            }
            let content = String(decoding: bytes[span.start..<span.end], as: UTF8.self)
            if span.complete && (span.role == "system" || span.role == "developer") {
                while sourceIndex < sources.count && sources[sourceIndex].start < span.start { sourceIndex += 1 }
                let first = sourceIndex
                while sourceIndex < sources.count && sources[sourceIndex].start < span.end { sourceIndex += 1 }
                drafts += Self.systemDrafts(span.start..<span.end, bytes: bytes, sources: sources[first..<sourceIndex])
            } else {
                drafts.append(ModelMonitorRequestDraft(kind: .message(role: span.role, complete: span.complete), title: label,
                                                        content: .message(content, role: span.role, complete: span.complete, embeddedJSON: embeddedJSON), textRange: span.start..<span.end))
            }
            cursor = span.end
        }
        if cursor < bytes.count {
            drafts.append(ModelMonitorRequestDraft(kind: .unindexed, title: "", content: .literal(String(decoding: bytes[cursor...], as: UTF8.self)), textRange: cursor..<bytes.count))
        }
        return drafts
    }

    private static func systemDrafts(_ range: Range<Int>, bytes: [UInt8], sources: ArraySlice<ModelMonitorContextSource>) -> [ModelMonitorRequestDraft] {
        func section(_ key: String, _ text: String, range: Range<Int>, children: [ModelMonitorRequestDraft] = []) -> ModelMonitorRequestDraft {
            ModelMonitorRequestDraft(kind: .field(key: key), title: key, content: .literal(text), children: children, textRange: range)
        }
        var cursor = range.lowerBound
        var drafts: [ModelMonitorRequestDraft] = []
        for source in sources {
            guard source.start >= cursor, source.end > source.start, source.end <= range.upperBound,
                  validContextCategory(source.source),
                  let preceding = String(bytes: bytes[cursor..<source.start], encoding: .utf8),
                  let text = String(bytes: bytes[source.start..<source.end], encoding: .utf8) else {
                return [section("outbound system", String(decoding: bytes[range], as: UTF8.self), range: range)]
            }
            if !preceding.trimmingCharacters(in: .newlines).isEmpty { drafts.append(section("outbound system", preceding, range: cursor..<source.start)) }
            let children = source.source == "instructions" ? instructionDrafts(source.items, range: source.start..<source.end, bytes: bytes) : []
            drafts.append(section(source.source, text, range: source.start..<source.end, children: children))
            cursor = source.end
        }
        if cursor < range.upperBound {
            let tail = String(decoding: bytes[cursor..<range.upperBound], as: UTF8.self)
            if drafts.isEmpty || !tail.trimmingCharacters(in: .newlines).isEmpty { drafts.append(section("outbound system", tail, range: cursor..<range.upperBound)) }
        }
        return drafts
    }

    private static func validContextCategory(_ value: String) -> Bool {
        if ["agent system", "built-in default", "model identity", "instructions", "plugin", "outbound system"].contains(value) { return true }
        let name = value.dropFirst("prompts/".count)
        return value.hasPrefix("prompts/") && !name.isEmpty && !name.contains("/") && !name.contains("\\") && !name.contains(where: \.isNewline)
    }

    private static func instructionDrafts(_ items: [ModelMonitorContextSource.Item]?, range: Range<Int>, bytes: [UInt8]) -> [ModelMonitorRequestDraft] {
        guard let items, !items.isEmpty else { return [] }
        var cursor = range.lowerBound
        var drafts: [ModelMonitorRequestDraft] = []
        for item in items {
            guard item.start == cursor, item.end > item.start, item.end <= range.upperBound,
                  !item.key.isEmpty, !item.key.contains(where: \.isNewline),
                  let text = String(bytes: bytes[item.start..<item.end], encoding: .utf8) else { return [] }
            drafts.append(ModelMonitorRequestDraft(kind: .field(key: item.key), title: item.key, content: .literal(text), textRange: item.start..<item.end))
            cursor = item.end
            if cursor < range.upperBound {
                guard range.upperBound - cursor >= 2, bytes[cursor] == 10, bytes[cursor + 1] == 10 else { return [] }
                cursor += 2
            }
        }
        return items.last?.end == range.upperBound ? drafts : []
    }

    private func bodyText(embeddedJSON: Bool) -> String {
        if let spans = requestSpans, let text = payloadText {
            return ModelMonitorPayloadText.renderSpans(text, spans, embeddedJSON: embeddedJSON)
        }
        guard let shown = displayPayload else { return "" }
        let literal = kind == .request && (truncated || incomplete)
        return ModelMonitorPayloadText.render(shown, embeddedJSON: embeddedJSON && !literal)
    }

    private var requestContext: Bool { component == "opencode_context" && kind == .request }

    private var displayPayload: JSONValue? {
        if kind == .response, case var .object(object)? = payload, object.removeValue(forKey: "usage") != nil {
            return .object(object)
        }
        guard requestContext, case let .object(object)? = payload else { return payload }
        let hasStructure = Self.requestStructureKeys.contains { object[$0] != nil }
        let rest = object.filter { key, value in
            key != "attachments" && !Self.requestMetadataKeys.contains(key) && !(key == "text" && value == .string("") && hasStructure)
        }
        return rest.isEmpty ? nil : .object(rest)
    }

    private var requestStructure: JSONValue? {
        guard requestContext, case let .object(object)? = payload else { return nil }
        let fields = object.filter { Self.requestStructureKeys.contains($0.key) }
        return fields.isEmpty ? nil : .object(fields)
    }

    public var model: String? {
        guard requestContext, case let .object(object)? = payload else { return nil }
        return Self.nonEmptyString(object["model"])
    }

    public var reasoningEffort: String? {
        guard requestContext, case let .object(object)? = payload, case let .object(options)? = object["options"] else { return nil }
        for path in Self.reasoningPaths {
            if let level = Self.nonEmptyString(Self.value(in: options, path: path)) { return level }
        }
        return nil
    }

    private static let requestMetadataKeys: Set<String> = requestStructureKeys.union(["model"])
    private static let requestStructureKeys: Set<String> = ["tools", "tool_changes", "options"]
    private static let reasoningPaths: [[String]] = [
        ["thinking_level"], ["thinkingLevel"],
        ["generation_config", "thinkingConfig", "thinkingLevel"], ["generationConfig", "thinkingConfig", "thinkingLevel"],
        ["reasoning_effort"], ["reasoning", "effort"],
        ["output_config", "effort"], ["outputConfig", "effort"],
    ]

    private static func value(in object: [String: JSONValue], path: [String]) -> JSONValue? {
        var current: JSONValue = .object(object)
        for key in path {
            guard case let .object(next) = current, let value = next[key] else { return nil }
            current = value
        }
        return current
    }

    private static func nonEmptyString(_ value: JSONValue?) -> String? {
        guard case let .string(text)? = value, text != "[redacted]", !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else { return nil }
        return text
    }

    /// Complete pretty-printed payload. Display code decides what to preview; this value is never clipped.
    public var formattedPayload: String? {
        guard let payload else { return nil }
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        guard let data = try? encoder.encode(payload) else { return nil }
        return String(decoding: data, as: UTF8.self)
    }

    /// Only OpenCode context text shows JSON embedded in prose as structure; other components keep the generic display.
    public var rendersEmbeddedJSON: Bool { component == "opencode_context" }
}

public struct ModelMonitorEntry: Identifiable, Equatable, Sendable {
    public enum Kind: Equatable, Sendable {
        case event(ModelMonitorEvent)
        /// Events may be missing before this point: source loss, writer contention, or reconnect.
        case gap(component: String? = nil, reason: String? = nil)
    }
    public let id: Int
    public let kind: Kind
}

public enum ModelMonitorUpdate: Equatable, Sendable {
    case status(ModelMonitorStatus)
    case entry(ModelMonitorEntry)
    /// A non-terminal server error; the subscription continues.
    case serverError
    case reset
}

/// Component-filterable view buffer. Unscoped gaps are kept regardless of the filter.
public struct ModelMonitorBuffer: Equatable, Sendable {
    public private(set) var entries: [ModelMonitorEntry] = []

    public init() {}

    public mutating func append(_ entry: ModelMonitorEntry) {
        entries.append(entry)
    }

    public mutating func clear() {
        entries.removeAll()
    }

    public func visibleEntries(component: String?) -> [ModelMonitorEntry] {
        entries.filter { Self.includes($0, component: component) }
    }

    /// `nil` selects Overview, which omits `ModelMonitorChannel.overviewExcludedComponents`. Unscoped gaps are kept in every view.
    public static func includes(_ entry: ModelMonitorEntry, component: String?) -> Bool {
        switch entry.kind {
        case let .gap(scope, _):
            guard let scope else { return true }
            if let component { return scope == component }
            return !ModelMonitorChannel.overviewExcludedComponents.contains(scope)
        case let .event(event):
            if let component { return event.component == component }
            return !ModelMonitorChannel.overviewExcludedComponents.contains(event.component)
        }
    }
}

public struct ModelMonitorFeed: Equatable, Sendable {
    public static let historyLimit = 100 * 1024 * 1024
    private var entries: [ModelMonitorEntry] = []
    private let limit: Int
    public private(set) var retainedPayloadBytes = 0

    public init() { limit = Self.historyLimit }

    init(limit: Int) { self.limit = limit }

    public mutating func append(_ entry: ModelMonitorEntry) {
        entries.append(entry)
        retainedPayloadBytes += Self.size(entry)
        var removed = 0
        while retainedPayloadBytes > limit && removed < entries.count {
            retainedPayloadBytes -= Self.size(entries[removed])
            removed += 1
        }
        entries.removeFirst(removed)
    }

    public mutating func clear() {
        entries.removeAll()
        retainedPayloadBytes = 0
    }

    public func contains(id: Int) -> Bool { entries.last?.id == id }

    private static func size(_ entry: ModelMonitorEntry) -> Int {
        if case let .event(event) = entry.kind { return event.payloadByteCount }
        return 0
    }

    public func localSnapshot(component: String? = nil) throws -> Data {
        let encoder = JSONEncoder()
        encoder.dateEncodingStrategy = .iso8601
        let entries = component.map { visibleEntries(component: $0) } ?? entries
        var last: Int?
        var records: [ModelMonitorLocalRecord] = []
        for entry in entries {
            guard entry.id != last else { continue }
            last = entry.id
            let record = ModelMonitorLocalRecord(entry)
            if let previous = records.last, previous.type == "gap", record.type == "gap",
               previous.component == record.component, previous.reason == record.reason {
                continue
            }
            records.append(record)
        }
        return try encoder.encode(ModelMonitorLocalSnapshot(entries: records, droppedShared: 0, droppedOpenCode: 0))
    }

    /// `component` is the selected tab: `nil` for Overview, otherwise the component name.
    public func visibleEntries(component: String?) -> [ModelMonitorEntry] {
        entries.filter { ModelMonitorBuffer.includes($0, component: component) }
    }

    /// Labels come from the selected view's buffer, so another buffer's calls cannot change them.
    public func callLabels(component: String?) -> [String: String] {
        ModelMonitorCallID.shortLabels(for: entries.compactMap { entry -> String? in
            guard belongsToBuffer(entry, component: component) else { return nil }
            if case let .event(event) = entry.kind { return event.callID }
            return nil
        })
    }

    private func belongsToBuffer(_ entry: ModelMonitorEntry, component: String?) -> Bool {
        guard case let .event(event) = entry.kind else { return false }
        let isolated = component.map { ModelMonitorChannel.overviewExcludedComponents.contains($0) } ?? false
        return ModelMonitorChannel.overviewExcludedComponents.contains(event.component) == isolated
    }
}

private struct ModelMonitorLocalSnapshot: Encodable {
    let entries: [ModelMonitorLocalRecord]
    let droppedShared: Int
    let droppedOpenCode: Int

    enum CodingKeys: String, CodingKey {
        case entries
        case droppedShared = "dropped_shared"
        case droppedOpenCode = "dropped_opencode"
    }
}

private struct ModelMonitorLocalRecord: Encodable {
    let id: Int
    let type: String
    let component: String?
    let callID: String?
    let time: Date?
    let payload: JSONValue?
    let truncated: Bool?
    let incomplete: Bool?
    let incompleteReasons: [String]?
    let conversationID: String?
    let conversationStart: Bool?
    let reason: String?

    enum CodingKeys: String, CodingKey {
        case id, type, component, time, payload, truncated, incomplete, reason
        case callID = "call_id"
        case incompleteReasons = "incomplete_reasons"
        case conversationID = "conversation_id"
        case conversationStart = "conversation_start"
    }

    init(_ entry: ModelMonitorEntry) {
        id = entry.id
        switch entry.kind {
        case let .gap(gapComponent, gapReason):
            type = "gap"
            component = gapComponent
            callID = nil
            time = nil
            payload = nil
            truncated = nil
            incomplete = nil
            incompleteReasons = nil
            conversationID = nil
            conversationStart = nil
            reason = gapReason
        case let .event(event):
            type = event.kind.rawValue
            component = event.component
            callID = event.callID
            time = event.time
            payload = event.payload
            truncated = event.truncated
            incomplete = event.incomplete
            incompleteReasons = event.incompleteReasons.isEmpty ? nil : event.incompleteReasons
            conversationID = event.conversationID
            conversationStart = event.conversationStart
            reason = nil
        }
    }
}

/// Auto-follow state for the selected tab. Pure so the rules can be unit-tested without a view.
/// Only a measurement at a stable content height, not caused by an append, is treated as a user scroll.
public struct ModelMonitorFollow: Equatable, Sendable {
    public static let bottomThreshold = 8.0
    public private(set) var isAtBottom = true
    private var contentHeight: Double?
    private var appendPending = false
    private var disclosurePending = false
    /// Set by a programmatic jump: scroll-to-end animates through positions that are not user scrolls, so those are ignored until the end is reached.
    private var awaitingBottom = false

    public init() {}

    /// Starts following from the end: tab switch or empty tab, and first visible entry.
    public mutating func reset() {
        isAtBottom = true
        contentHeight = nil
        appendPending = false
        disclosurePending = false
        awaitingBottom = false
    }

    /// Programmatic jump to the end. Stays paused-free until a measurement reaches the bottom.
    public mutating func jump() {
        reset()
        awaitingBottom = true
    }

    /// A visible entry was appended. The next layout change is content growth, not a user scroll.
    public mutating func noteAppend() {
        appendPending = true
    }

    public mutating func noteDisclosure() {
        isAtBottom = false
        awaitingBottom = false
        disclosurePending = true
    }

    /// `distance` is the gap between the viewport bottom and the content bottom; zero or less means at the end.
    public mutating func measure(contentHeight height: Double, distanceFromBottom distance: Double) {
        let changed = contentHeight != height
        contentHeight = height
        if disclosurePending {
            disclosurePending = false
            appendPending = false
            isAtBottom = distance <= Self.bottomThreshold
            return
        }
        if changed || appendPending {
            appendPending = false
            return
        }
        let atEnd = distance <= Self.bottomThreshold
        if awaitingBottom {
            if atEnd { awaitingBottom = false }
            isAtBottom = true
            return
        }
        isAtBottom = atEnd
    }
}

/// Display labels for call IDs. Labels are unique across the given IDs, so the same call shows the same label in every view.
public enum ModelMonitorCallID {
    public static func shortLabels(for ids: [String], minimum: Int = 8) -> [String: String] {
        let sorted = Array(Set(ids)).sorted()
        var labels: [String: String] = [:]
        for (index, id) in sorted.enumerated() {
            // In sorted order, a prefix shared with any other ID is also shared with an adjacent ID.
            let before = index > 0 ? commonPrefixLength(sorted[index - 1], id) : 0
            let after = index + 1 < sorted.count ? commonPrefixLength(id, sorted[index + 1]) : 0
            let length = max(minimum, max(before, after) + 1)
            labels[id] = length >= id.count ? id : String(id.prefix(length))
        }
        return labels
    }

    private static func commonPrefixLength(_ a: String, _ b: String) -> Int {
        zip(a, b).prefix(while: { $0 == $1 }).count
    }
}

/// Metadata-only client diagnostics for the monitor connection. Repeated reasons coalesce within a fixed interval, so the diagnostic queue stays bounded.
/// Suppressed occurrences are reported as `coalesced=N` on the next summary or at the end of a quiet interval.
public struct ModelMonitorDiagnostics: Sendable {
    public enum Reason: String, CaseIterable, Sendable {
        case connected, disconnected
        case sequenceJump = "sequence_jump"
        case serverGap = "server_gap"
        case invalidEventChunks = "invalid_event_chunks"
    }

    public static let coalescingInterval: TimeInterval = 10
    private var reportedAt: [Reason: Date] = [:]
    private var coalesced: [Reason: Int] = [:]
    private var latestFields: [Reason: [String]] = [:]

    public init() {}

    /// Returns one summary line to record, or nil when the reason was reported within the coalescing interval.
    public mutating func note(_ reason: Reason, now: Date, correlationHash: String? = nil, expected: Int64? = nil, actual: Int64? = nil) -> String? {
        var fields = ["reason=\(reason.rawValue)"]
        if let correlationHash { fields.append("correlation_hash=\(correlationHash)") }
        if let expected { fields.append("expected=\(expected)") }
        if let actual { fields.append("actual=\(actual)") }
        if let last = reportedAt[reason], now.timeIntervalSince(last) < Self.coalescingInterval {
            coalesced[reason, default: 0] += 1
            latestFields[reason] = fields
            return nil
        }
        let suppressed = coalesced[reason] ?? 0
        coalesced[reason] = nil
        latestFields[reason] = nil
        reportedAt[reason] = now
        if suppressed > 0 { fields.append("coalesced=\(suppressed)") }
        return fields.joined(separator: ";")
    }

    mutating func flush() -> [String] {
        let lines = Reason.allCases.compactMap { reason -> String? in
            guard let count = coalesced[reason], let fields = latestFields[reason] else { return nil }
            return (fields + ["coalesced=\(count)"]).joined(separator: ";")
        }
        coalesced.removeAll()
        latestFields.removeAll()
        return lines
    }

    /// Same format as server logs: the first 8 bytes of SHA-256 over the subscription ID, as 16 lowercase hex characters.
    public static func correlationHash(subscriptionID: String) -> String {
        SHA256.hash(data: Data(subscriptionID.utf8)).prefix(8).map { String(format: "%02x", $0) }.joined()
    }
}

/// Readable display text for an event payload. Display only: copy keeps `ModelMonitorEvent.formattedPayload`.
/// Strings keep their decoded characters, so quotes and newlines show as text and backslashes are not unescaped.
/// A string that is entirely a JSON object or array is shown as structure, at every nesting level.
public enum ModelMonitorPayloadText {
    private static let indent = "  "

    /// `embeddedJSON` also renders complete JSON objects and arrays found inside string leaves. The default is the generic renderer, unchanged.
    public static func render(_ payload: JSONValue, embeddedJSON: Bool = false) -> String {
        lines(resolve(payload), embeddedJSON: embeddedJSON).joined(separator: "\n")
    }

    /// Display text for one message. Without `embeddedJSON` the text is returned exactly as written.
    public static func renderText(_ text: String, embeddedJSON: Bool) -> String {
        embeddedJSON ? Embedded.expand(text) : text
    }

    /// Display text for span-backed request text. Complete blocks render with their heading and may show
    /// embedded JSON; an incomplete block and the unspanned tail stay raw, so partial JSON is never interpreted.
    public static func renderSpans(_ text: String, _ spans: [ModelMonitorSpan], embeddedJSON: Bool) -> String {
        let bytes = Array(text.utf8)
        var output = ""
        var cursor = 0
        for span in spans {
            let header = "\(ModelMonitorSpan.label(span.role)):\n"
            let headerStart = span.start - header.utf8.count
            output += String(decoding: bytes[cursor..<headerStart], as: UTF8.self)
            let content = String(decoding: bytes[span.start..<span.end], as: UTF8.self)
            output += header + renderBlock(span.role, content, complete: span.complete, embeddedJSON: embeddedJSON)
            cursor = span.end
        }
        output += String(decoding: bytes[cursor...], as: UTF8.self)
        return output
    }

    /// Complete tool blocks decode only as a whole: the block's own JSON, never a fragment inside its text. Incomplete or non-JSON
    /// tool text stays raw. Other complete blocks use the embedded-JSON renderer; incomplete blocks are never interpreted.
    static func renderBlock(_ role: String, _ content: String, complete: Bool, embeddedJSON: Bool) -> String {
        guard embeddedJSON, complete else { return content }
        switch role {
        case "tool", "function", "tool_result":
            guard let value = decodedNested(content) else { return content }
            return lines(value, embeddedJSON: false).joined(separator: "\n")
        case "tool_call":
            // Shape from `toolText`: the first line is the tool name, the remainder is its arguments.
            guard let newline = content.firstIndex(of: "\n") else { return content }
            let name = content[..<newline]
            guard let value = decodedNested(String(content[content.index(after: newline)...])) else { return content }
            return ([String(name)] + lines(value, embeddedJSON: false)).joined(separator: "\n")
        default:
            return renderText(content, embeddedJSON: true)
        }
    }

    /// Decodes a string that holds encoded JSON containers, at every nesting level.
    private static func resolve(_ value: JSONValue) -> JSONValue {
        guard case let .string(text) = value, let nested = decodedNested(text) else { return value }
        return resolve(nested)
    }

    /// `value` is already resolved. Non-empty containers always start a block; scalars and empty containers may share a line with their key.
    private static func lines(_ value: JSONValue, embeddedJSON: Bool) -> [String] {
        switch value {
        case let .string(text):
            let shown = embeddedJSON ? Embedded.expand(text) : text
            return shown.components(separatedBy: .newlines)
        case let .object(object):
            if object.isEmpty { return ["{}"] }
            var result: [String] = []
            for (key, child) in object.sorted(by: { $0.key < $1.key }) {
                let resolved = resolve(child)
                let childLines = lines(resolved, embeddedJSON: embeddedJSON)
                if childLines.count == 1 && !isNonEmptyContainer(resolved) {
                    result.append("\(key): \(childLines[0])")
                } else {
                    result.append("\(key):")
                    result += childLines.map { indent + $0 }
                }
            }
            return result
        case let .array(items):
            if items.isEmpty { return ["[]"] }
            var result: [String] = []
            for item in items {
                let resolved = resolve(item)
                let itemLines = lines(resolved, embeddedJSON: embeddedJSON)
                result += itemLines.enumerated().map { index, line in (index == 0 ? "- " : indent) + line }
            }
            return result
        case let .integer(number): return [String(number)]
        case let .number(number): return [String(number)]
        case let .bool(flag): return [flag ? "true" : "false"]
        case .null: return ["null"]
        }
    }

    private static func isNonEmptyContainer(_ value: JSONValue) -> Bool {
        switch value {
        case let .object(object): !object.isEmpty
        case let .array(items): !items.isEmpty
        default: false
        }
    }

    /// Only text that is wholly a JSON object or array is decoded; other text stays as written.
    private static func decodedNested(_ text: String) -> JSONValue? {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard trimmed.hasPrefix("{") || trimmed.hasPrefix("[") else { return nil }
        guard let decoded = try? JSONDecoder().decode(JSONValue.self, from: Data(trimmed.utf8)) else { return nil }
        switch decoded {
        case .object, .array: return decoded
        default: return nil
        }
    }

    /// OpenCode context text: finds complete JSON objects and arrays inside prose and renders each as structure.
    /// A span counts only if it decodes on its own; empty containers already have their readable form.
    /// Pairing is one linear, string-aware pass, so malformed candidates are never rescanned.
    private enum Embedded {
        static func expand(_ text: String) -> String {
            let bytes = Array(text.utf8)
            guard bytes.contains(where: isOpener) else { return text }
            let closes = pairs(bytes)
            var output: [UInt8] = []
            output.reserveCapacity(bytes.count)
            var index = 0
            while index < bytes.count {
                let end = closes[index]
                if isOpener(bytes[index]), end >= 0 {
                    if let value = decode(bytes[index...end]) {
                        let rendered = ModelMonitorPayloadText.lines(value, embeddedJSON: false).joined(separator: "\n")
                        output += Array(rendered.utf8)
                        index = end + 1
                        continue
                    }
                }
                output.append(bytes[index])
                index += 1
            }
            // Cuts happen only at ASCII brackets, so the output remains valid UTF-8.
            return String(decoding: output, as: UTF8.self)
        }

        private static func isOpener(_ byte: UInt8) -> Bool { byte == 0x7B || byte == 0x5B }

        /// For each opener, the index of the bracket that closes it, or -1. Quotes and escapes inside strings are ignored; a mismatched closer is skipped.
        static func pairs(_ bytes: [UInt8]) -> [Int] {
            var closes = [Int](repeating: -1, count: bytes.count)
            var open: [Int] = []
            var inString = false
            var escaped = false
            for (index, byte) in bytes.enumerated() {
                if inString {
                    if escaped {
                        escaped = false
                    } else if byte == 0x5C {
                        escaped = true
                    } else if byte == 0x22 {
                        inString = false
                    }
                    continue
                }
                switch byte {
                case 0x22 where !open.isEmpty:
                    inString = true
                case 0x7B, 0x5B:
                    open.append(index)
                case 0x7D, 0x5D:
                    guard let top = open.last, bytes[top] == (byte == 0x7D ? 0x7B : 0x5B) else { continue }
                    open.removeLast()
                    closes[top] = index
                default:
                    break
                }
            }
            return closes
        }

        private static func decode(_ slice: ArraySlice<UInt8>) -> JSONValue? {
            guard let value = try? JSONDecoder().decode(JSONValue.self, from: Data(slice)) else { return nil }
            switch value {
            case let .object(object):
                return object.isEmpty ? nil : value
            case let .array(items):
                return items.isEmpty ? nil : value
            default:
                return nil
            }
        }
    }
}

/// Live-only model conversation monitor on the shared client socket.
/// Its demand exists only while subscribed, and it never affects other channels' demand.
public actor ModelMonitorChannel: ClientWebSocketChannel {
    public static let channel = "model_monitor"
    public static let components = [
        "register", "compact", "steward", "ui_controller", "task_summary",
        "worker", "worker_rotation", "memory_write", "memory_ingestion", "recall",
        "opencode_context",
    ]
    /// Components shown only in their own tab: excluded from Overview, its unseen counts, and its follow behavior.
    public static let overviewExcludedComponents: Set<String> = ["opencode_context"]

    private let transport: ClientWebSocketTransport
    /// Receives one metadata-only summary line per emitted diagnostic. Callers route it to the existing diagnostics path.
    private let diagnostic: @Sendable (String) -> Void
    private var diagnostics = ModelMonitorDiagnostics()
    private var diagnosticFlush: Task<Void, Never>?
    private var continuation: AsyncStream<ModelMonitorUpdate>.Continuation?
    private var wanted = false
    private var linkOpen = false
    private var subscriptionID: String?
    private var lastSequence: Int64 = 0
    private var reassembly: Data?
    private var nextEntryID = 0
    private(set) var status: ModelMonitorStatus = .idle
    private var lifecycle: Task<Void, Never>?

    public init(transport: ClientWebSocketTransport, diagnostic: @escaping @Sendable (String) -> Void = { _ in }) {
        self.transport = transport
        self.diagnostic = diagnostic
    }

    /// Registers the channel on the shared socket. Registration delivers the current open or rejected state.
    public static func attach(to transport: ClientWebSocketTransport, diagnostic: @escaping @Sendable (String) -> Void = { _ in }) async -> ModelMonitorChannel {
        let channel = ModelMonitorChannel(transport: transport, diagnostic: diagnostic)
        await transport.register(channel: ModelMonitorChannel.channel, handler: channel)
        return channel
    }

    /// Begins a monitoring session and returns its update stream. A previous stream is finished first, so stale updates never reach the new consumer.
    /// Stream creation and start are one serialized step, so a queued stop cannot finish the new stream.
    public func begin() async -> AsyncStream<ModelMonitorUpdate> {
        let stream = AsyncStream.makeStream(of: ModelMonitorUpdate.self)
        await serialized { await self.performBegin(stream.continuation) }
        return stream.stream
    }

    private func performBegin(_ next: AsyncStream<ModelMonitorUpdate>.Continuation) async {
        continuation?.finish()
        continuation = next
        await performStart()
    }

    /// Unsubscribes, drops this channel's demand, and finishes the update stream.
    public func stop() async {
        await serialized { await self.performStop() }
    }

    /// Explicit user retry after a terminal `subscription_ended`. Nothing resubscribes automatically after that.
    public func retry() async {
        await serialized { await self.performRetry() }
    }

    public func opened() async {
        await serialized { await self.performOpened() }
    }

    private func performStart() async {
        wanted = true
        setStatus(await transport.isRejected ? .unauthorized : .connecting)
        // Demand is held even when rejected, so a credential change can reconnect the socket for this channel.
        await transport.setNeeded(true, demand: Self.channel)
        #if DEBUG
        await startGateForTesting?()
        #endif
        await subscribe()
    }

    #if DEBUG
    /// Test-only barrier between demand and subscribe, used to force the overlapping-stop interleaving deterministically.
    var startGateForTesting: (@Sendable () async -> Void)?
    func setStartGateForTesting(_ gate: (@Sendable () async -> Void)?) { startGateForTesting = gate }
    #endif

    private func performStop() async {
        wanted = false
        diagnosticFlush?.cancel()
        flushDiagnostics()
        let id = subscriptionID
        clearSubscription()
        setStatus(.idle)
        continuation?.yield(.reset)
        continuation?.finish()
        continuation = nil
        if let id, let data = try? frame("unsubscribe", id) { try? await transport.send(data) }
        await transport.setNeeded(false, demand: Self.channel)
    }

    private func performRetry() async {
        guard wanted, status == .ended else { return }
        setStatus(.connecting)
        await transport.setNeeded(true, demand: Self.channel)
        await subscribe()
    }

    private func performOpened() async {
        linkOpen = true
        if wanted { diagnose(.connected, subscriptionID: nil) }
        // Credentials changed after a 401 stop; the transport reconnected, so the monitor may resubscribe.
        if status == .unauthorized, wanted { setStatus(.connecting) }
        await subscribe()
    }

    /// Runs each operation after the previous one finishes, so a stop cannot interleave with a start.
    private func serialized(_ operation: @escaping @Sendable () async -> Void) async {
        // Operations are chained, so each one sees the state left by the previous operation.
        let previous = lifecycle
        let task = Task {
            await previous?.value
            await operation()
        }
        lifecycle = task
        #if DEBUG
        // Fires after this operation is chained behind the previous one, before it awaits.
        await enqueuedObserverForTesting?()
        #endif
        await task.value
    }

    #if DEBUG
    /// Test-only: called after a lifecycle operation is chained onto the queue, so tests can detect the overlap without polling.
    var enqueuedObserverForTesting: (@Sendable () async -> Void)?
    func setEnqueuedObserverForTesting(_ observer: (@Sendable () async -> Void)?) { enqueuedObserverForTesting = observer }
    #endif

    public func closed() async {
        linkOpen = false
        let previousID = subscriptionID
        clearSubscription()
        guard wanted else { return }
        diagnose(.disconnected, subscriptionID: previousID)
        if previousID != nil { emit(.gap(reason: "disconnected")) }
        if status != .ended { setStatus(.reconnecting) }
    }

    public func rejected() async {
        linkOpen = false
        clearSubscription()
        guard wanted else { return }
        setStatus(.unauthorized)
    }

    public func received(_ data: Data) async {
        guard let frame = try? JSONDecoder().decode(WireFrame.self, from: data), frame.channel == Self.channel,
              let id = subscriptionID, frame.subscriptionID == id else { return }
        if frame.type == "event_chunk" {
            await receiveChunk(frame, id: id)
            return
        }
        if reassembly != nil { discardChunks(id: id) }
        await process(frame, id: id, payloadByteCount: ModelMonitorPayloadBytes.count(data))
    }

    private func receiveChunk(_ frame: WireFrame, id: String) async {
        guard let final = frame.final, let encoded = frame.data, let bytes = Data(base64Encoded: encoded), !bytes.isEmpty else {
            discardChunks(id: id, malformed: true)
            return
        }
        var buffer = reassembly ?? Data()
        buffer.append(bytes)
        guard final else {
            reassembly = buffer
            return
        }
        reassembly = nil
        guard let whole = try? JSONDecoder().decode(WireFrame.self, from: buffer), whole.channel == Self.channel,
              whole.type == "event", whole.subscriptionID == id, whole.sequence != nil, whole.event != nil else {
            discardChunks(id: id, malformed: true)
            return
        }
        await process(whole, id: id, payloadByteCount: ModelMonitorPayloadBytes.count(buffer))
    }

    private func discardChunks(id: String, malformed: Bool = false) {
        reassembly = nil
        if malformed { diagnose(.invalidEventChunks, subscriptionID: id) }
        emit(.gap(reason: malformed ? "invalid_event_chunks" : nil))
    }

    private func process(_ frame: WireFrame, id: String, payloadByteCount: Int?) async {
        switch frame.type {
        case "subscribed":
            setStatus(.live)
        case "event":
            guard let sequence = frame.sequence, sequence > lastSequence else { return }
            if sequence > lastSequence + 1 {
                diagnose(.sequenceJump, subscriptionID: id, expected: lastSequence + 1, actual: sequence)
                emit(.gap(reason: "sequence_jump"))
            }
            lastSequence = sequence
            if let wire = frame.event, let event = ModelMonitorEvent(wire: wire, payloadByteCount: payloadByteCount) {
                emit(.event(event))
            }
            setStatus(.live)
        case "gap":
            diagnose(.serverGap, subscriptionID: id, actual: frame.sequence)
            if let sequence = frame.sequence, sequence > lastSequence { lastSequence = sequence }
            emit(.gap(component: frame.component, reason: frame.reason))
        case "error":
            if frame.error?.code == "subscription_ended" {
                await endSubscription()
            } else {
                continuation?.yield(.serverError)
            }
        default:
            break
        }
    }

    private func subscribe() async {
        guard wanted, linkOpen, subscriptionID == nil, status != .ended, status != .unauthorized else { return }
        let id = UUID().uuidString
        subscriptionID = id
        lastSequence = 0
        setStatus(.subscribing)
        do {
            try await transport.send(try frame("subscribe", id))
        } catch {
            guard subscriptionID == id else { return }
            clearSubscription()
            setStatus(.connecting)
        }
    }

    private func endSubscription() async {
        clearSubscription()
        setStatus(.ended)
        // An ended subscription must not keep the shared socket open.
        await transport.setNeeded(false, demand: Self.channel)
    }

    private func clearSubscription() {
        subscriptionID = nil
        lastSequence = 0
        reassembly = nil
    }

    /// Metadata only: reason, correlation hash of the subscription ID, and sequence numbers. Never payload or message text.
    private func diagnose(_ reason: ModelMonitorDiagnostics.Reason, subscriptionID id: String?, expected: Int64? = nil, actual: Int64? = nil) {
        let hash = id.map(ModelMonitorDiagnostics.correlationHash(subscriptionID:))
        if let line = diagnostics.note(reason, now: Date(), correlationHash: hash, expected: expected, actual: actual) {
            diagnostic(line)
        } else if diagnosticFlush == nil {
            diagnosticFlush = Task { [weak self] in
                do { try await Task.sleep(for: .seconds(ModelMonitorDiagnostics.coalescingInterval)) }
                catch { return }
                await self?.flushDiagnostics()
            }
        }
    }

    private func flushDiagnostics() {
        diagnosticFlush = nil
        for line in diagnostics.flush() { diagnostic(line) }
    }

    private func emit(_ kind: ModelMonitorEntry.Kind) {
        nextEntryID += 1
        continuation?.yield(.entry(ModelMonitorEntry(id: nextEntryID, kind: kind)))
    }

    private func setStatus(_ next: ModelMonitorStatus) {
        guard status != next else { return }
        status = next
        continuation?.yield(.status(next))
    }

    private func frame(_ type: String, _ id: String) throws -> Data {
        try JSONEncoder().encode(OutboundFrame(channel: Self.channel, type: type, subscriptionID: id,
                                               includeOpenCodeContext: type == "subscribe" ? true : nil))
    }
}

struct ModelMonitorPayloadBytes {
    private let bytes: [UInt8]
    private var index = 0

    static func count(_ data: Data) -> Int? {
        var parser = Self(bytes: Array(data))
        return parser.objectValue(path: ["event", "payload"])
    }

    private mutating func whitespace() {
        while index < bytes.count && [9, 10, 13, 32].contains(bytes[index]) { index += 1 }
    }

    private mutating func string() -> String? {
        let start = index
        guard skipString() else { return nil }
        return try? JSONDecoder().decode(String.self, from: Data(bytes[start..<index]))
    }

    private mutating func skipString() -> Bool {
        guard index < bytes.count, bytes[index] == 34 else { return false }
        index += 1
        while index < bytes.count {
            let byte = bytes[index]
            index += 1
            if byte == 92 { index += 1; continue }
            if byte == 34 { return true }
        }
        return false
    }

    private mutating func skipValue() -> Bool {
        whitespace()
        guard index < bytes.count else { return false }
        if bytes[index] == 34 { return skipString() }
        if bytes[index] == 123 || bytes[index] == 91 {
            var stack: [UInt8] = []
            while index < bytes.count {
                let byte = bytes[index]
                if byte == 34 {
                    guard skipString() else { return false }
                    continue
                }
                index += 1
                if byte == 123 { stack.append(125) }
                else if byte == 91 { stack.append(93) }
                else if byte == 125 || byte == 93 {
                    guard stack.popLast() == byte else { return false }
                    if stack.isEmpty { return true }
                }
            }
            return false
        }
        let start = index
        while index < bytes.count && ![9, 10, 13, 32, 44, 93, 125].contains(bytes[index]) { index += 1 }
        return index > start
    }

    private mutating func objectValue(path: ArraySlice<String>) -> Int? {
        whitespace()
        guard index < bytes.count, bytes[index] == 123 else { return nil }
        index += 1
        while index < bytes.count {
            whitespace()
            guard let key = string() else { return nil }
            whitespace()
            guard index < bytes.count, bytes[index] == 58 else { return nil }
            index += 1
            whitespace()
            if key == path.first {
                if path.count == 1 {
                    let start = index
                    guard skipValue() else { return nil }
                    return index - start
                }
                return objectValue(path: path.dropFirst())
            }
            guard skipValue() else { return nil }
            whitespace()
            guard index < bytes.count, bytes[index] == 44 else { return nil }
            index += 1
        }
        return nil
    }
}

fileprivate struct WireFrame: Decodable {
    let channel: String
    let type: String
    let subscriptionID: String?
    let sequence: Int64?
    let event: WireEvent?
    let error: WireError?
    let data: String?
    let final: Bool?
    let component: String?
    let reason: String?

    enum CodingKeys: String, CodingKey {
        case channel, type, sequence, event, error, data, final, component, reason
        case subscriptionID = "subscription_id"
    }
}

fileprivate struct WireEvent: Decodable {
    let component: String
    let callID: String
    let time: String
    let type: String
    let payload: JSONValue?
    let truncated: Bool?
    /// Optional fields from newer sources. Older frames omit them and decode unchanged.
    let conversationID: String?
    let conversationStart: Bool?
    let incomplete: Bool?
    let incompleteReasons: [String]?
    let requestSpans: LossySpans?
    let contextSources: LossyContextSources?

    enum CodingKeys: String, CodingKey {
        case component, time, type, payload, truncated, incomplete
        case incompleteReasons = "incomplete_reasons"
        case callID = "call_id"
        case conversationID = "conversation_id"
        case conversationStart = "conversation_start"
        case requestSpans = "request_spans"
        case contextSources = "context_sources"
    }
}

fileprivate struct LossyContextSources: Decodable {
    let values: [ModelMonitorContextSource]?

    init(from decoder: Decoder) throws {
        values = try? decoder.singleValueContainer().decode([ModelMonitorContextSource].self)
    }
}

fileprivate struct WireSpan: Decodable {
    let role: String
    let start: Int
    let end: Int
    let complete: Bool
}

/// All-or-nothing: one malformed span drops the whole set, and the event still shows its payload.
fileprivate struct LossySpans: Decodable {
    let values: [WireSpan]?

    init(from decoder: Decoder) throws {
        values = try? decoder.singleValueContainer().decode([WireSpan].self)
    }
}

fileprivate struct WireError: Decodable {
    let code: String
}

fileprivate struct OutboundFrame: Encodable {
    let channel: String
    let type: String
    let subscriptionID: String
    /// Set only on subscribe. Servers that predate OpenCode context omit it, and old clients never request it.
    let includeOpenCodeContext: Bool?

    enum CodingKeys: String, CodingKey {
        case channel, type
        case subscriptionID = "subscription_id"
        case includeOpenCodeContext = "include_opencode_context"
    }
}

fileprivate extension ModelMonitorEvent {
    init?(wire: WireEvent, payloadByteCount: Int?) {
        guard let kind = ModelMonitorEventKind(rawValue: wire.type) else { return nil }
        // Same validation path as every other construction: spans are checked against the payload text here.
        self.init(component: wire.component, callID: wire.callID, time: Self.parseTime(wire.time), kind: kind, payload: wire.payload,
                  truncated: wire.truncated ?? false, conversationID: wire.conversationID,
                  conversationStart: kind == .request && wire.conversationStart == true, incomplete: wire.incomplete ?? false,
                   requestSpans: wire.requestSpans?.values?.map { ModelMonitorSpan(role: $0.role, start: $0.start, end: $0.end, complete: $0.complete) },
                    contextSources: wire.contextSources?.values ?? [], payloadByteCount: payloadByteCount, incompleteReasons: wire.incompleteReasons ?? [])
    }

    static func parseTime(_ text: String) -> Date? {
        let fractional = ISO8601DateFormatter()
        fractional.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        if let date = fractional.date(from: text) { return date }
        let plain = ISO8601DateFormatter()
        plain.formatOptions = [.withInternetDateTime]
        return plain.date(from: text)
    }
}

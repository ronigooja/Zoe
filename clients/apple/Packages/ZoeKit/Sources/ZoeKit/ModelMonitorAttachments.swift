import Foundation

public struct ModelMonitorAttachment: Equatable, Sendable {
    public let kind: String
    public let start: Int
    public let end: Int
    public let mediaType: String?
    public let filename: String?
    public let data: Data?
    public let reference: String?
}

public enum ModelMonitorAttachmentPart: Equatable, Sendable {
    case text(String)
    case attachment(ModelMonitorAttachment)
}

extension ModelMonitorEvent {
    public var attachments: [ModelMonitorAttachment] {
        guard component == "opencode_context", kind == .request, let text = payloadText,
              case let .object(payload)? = payload, case let .array(values)? = payload["attachments"] else { return [] }
        let bytes = Array(text.utf8)
        var result: [ModelMonitorAttachment] = []
        for value in values {
            guard case let .object(fields) = value,
                  case let .string(kind)? = fields["kind"], ["image", "audio", "file"].contains(kind),
                  case let .integer(rawStart)? = fields["start"], case let .integer(rawEnd)? = fields["end"],
                  let start = Int(exactly: rawStart), let end = Int(exactly: rawEnd),
                  start >= 0, end > start, end <= bytes.count else { continue }
            let placeholder = "[\(kind.capitalized) attachment]"
            guard bytes[start..<end].elementsEqual(placeholder.utf8),
                   (start == 0 || (start >= 2 && bytes[start - 2] == 10 && bytes[start - 1] == 10)),
                   (end == bytes.count || (bytes.count - end >= 2 && bytes[end] == 10 && bytes[end + 1] == 10)),
                   !(requestSpans ?? []).contains(where: { $0.start < end && start < $0.end }) else { continue }
            func string(_ key: String) -> String? {
                guard case let .string(value)? = fields[key], !value.isEmpty else { return nil }
                return value
            }
            let encoded = string("data")
            let reference = string("reference")
            guard (encoded != nil) != (reference != nil) else { continue }
            if let reference, !Self.validAttachmentReference(reference) { continue }
            var data: Data?
            if let encoded {
                guard let decoded = Data(base64Encoded: encoded), decoded.base64EncodedString() == encoded else { continue }
                data = decoded
            }
            result.append(.init(kind: kind, start: start, end: end, mediaType: string("media_type"), filename: string("filename"), data: data, reference: reference))
        }
        let sorted = result.sorted { $0.start < $1.start }
        return sorted.enumerated().filter { index, item in
            (index == 0 || sorted[index - 1].end <= item.start) && (index + 1 == sorted.count || item.end <= sorted[index + 1].start)
        }.map(\.element)
    }

    private static func validAttachmentReference(_ value: String) -> Bool {
        guard !value.unicodeScalars.contains(where: { CharacterSet.controlCharacters.contains($0) }),
              value == value.trimmingCharacters(in: .whitespacesAndNewlines) else { return false }
        if let components = URLComponents(string: value), let scheme = components.scheme {
            return ["http", "https"].contains(scheme.lowercased()) && components.host != nil && components.user == nil && components.password == nil && components.query == nil && components.fragment == nil
        }
        return !value.isEmpty && value.utf8.allSatisfy { (48...57).contains($0) || (65...90).contains($0) || (97...122).contains($0) || [45, 46, 95].contains($0) }
    }

    public func attachmentParts(in range: Range<Int>) -> [ModelMonitorAttachmentPart] {
        guard let text = payloadText else { return [] }
        let bytes = Array(text.utf8)
        guard range.lowerBound >= 0, range.upperBound <= bytes.count,
              let slice = String(bytes: bytes[range], encoding: .utf8) else { return [] }
        return attachmentParts(in: slice, offset: range.lowerBound)
    }

    public var attachmentSupplement: String {
        guard case var .object(fields)? = payload else { return "" }
        fields.removeValue(forKey: "text")
        fields.removeValue(forKey: "attachments")
        let event = ModelMonitorEvent(component: component, callID: callID, time: time, kind: kind,
                                      payload: .object(fields), truncated: truncated, incomplete: incomplete)
        return event.readableText(embeddedJSON: rendersEmbeddedJSON)
    }

    public var readableAttachmentParts: [ModelMonitorAttachmentPart] {
        guard let text = payloadText else { return [] }
        let bytes = Array(text.utf8)
        let spans = requestSpans ?? []
        var results: [ModelMonitorAttachmentPart] = []
        var cursor = 0, spanIndex = 0
        func appendText(until end: Int) {
            var rendered = ""
            while spanIndex < spans.count, spans[spanIndex].end <= end {
                let span = spans[spanIndex]
                let header = "\(ModelMonitorSpan.label(span.role)):\n"
                let headerStart = span.start - header.utf8.count
                rendered += String(decoding: bytes[cursor..<headerStart], as: UTF8.self)
                rendered += header + ModelMonitorPayloadText.renderBlock(span.role,
                    String(decoding: bytes[span.start..<span.end], as: UTF8.self), complete: span.complete, embeddedJSON: rendersEmbeddedJSON)
                cursor = span.end
                spanIndex += 1
            }
            rendered += String(decoding: bytes[cursor..<end], as: UTF8.self)
            if !rendered.isEmpty { results.append(.text(rendered)) }
        }
        for attachment in attachments {
            appendText(until: attachment.start)
            results.append(.attachment(attachment))
            cursor = attachment.end
        }
        appendText(until: bytes.count)
        return results
    }

    public func attachmentParts(in text: String, offset: Int) -> [ModelMonitorAttachmentPart] {
        let bytes = Array(text.utf8)
        var cursor = 0
        var parts: [ModelMonitorAttachmentPart] = []
        for attachment in attachments where attachment.start >= offset && attachment.end <= offset + bytes.count {
            let start = attachment.start - offset
            let end = attachment.end - offset
            guard start >= cursor, Array(bytes[start..<end]) == Array("[\(attachment.kind.capitalized) attachment]".utf8) else { continue }
            if start > cursor { parts.append(.text(String(decoding: bytes[cursor..<start], as: UTF8.self))) }
            parts.append(.attachment(attachment))
            cursor = end
        }
        if cursor < bytes.count { parts.append(.text(String(decoding: bytes[cursor...], as: UTF8.self))) }
        return parts
    }
}

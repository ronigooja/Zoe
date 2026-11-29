import Foundation
import XCTest
@testable import ZoeKit

/// Fixtures for `request_spans`: two-round long-tool conversations, malformed offsets, UTF-8 boundaries and copy.
final class ModelMonitorSpanTests: XCTestCase {
    /// Builds payload text and content-only spans the way the producer does: `label:\n` headings, `\n\n` separators.
    /// A block marked incomplete is the capture cut and must be the last block.
    private func build(_ blocks: [(role: String, content: String, complete: Bool)]) -> (text: String, spans: [ModelMonitorSpan]) {
        var text = ""
        var spans: [ModelMonitorSpan] = []
        for (index, block) in blocks.enumerated() {
            if index > 0 { text += "\n\n" }
            let label = block.role == "tool_call" ? "Tool call" : block.role == "tool_result" ? "Tool result" : block.role
            text += label + ":\n"
            let start = text.utf8.count
            text += block.content
            spans.append(ModelMonitorSpan(role: block.role, start: start, end: text.utf8.count, complete: block.complete))
        }
        return (text, spans)
    }

    private func event(id callID: String, kind: ModelMonitorEventKind = .request, conversation: String? = "conv",
                       truncated: Bool = false, incomplete: Bool = false, text: String, spans: [ModelMonitorSpan]?) -> ModelMonitorEntry {
        ModelMonitorEntry(id: 0, kind: .event(ModelMonitorEvent(
            component: "opencode_context", callID: callID, time: nil, kind: kind, payload: .object(["text": .string(text)]),
            truncated: truncated, conversationID: conversation, incomplete: incomplete, requestSpans: spans)))
    }

    private func eventValue(_ entry: ModelMonitorEntry) -> ModelMonitorEvent {
        guard case let .event(value) = entry.kind else { preconditionFailure("expected event") }
        return value
    }

    /// Appends in order with sequential IDs, as the feed does.
    private func buffer(_ entries: [ModelMonitorEntry]) -> ModelMonitorBuffer {
        var buffer = ModelMonitorBuffer(capacity: 50)
        for (index, entry) in entries.enumerated() {
            buffer.append(ModelMonitorEntry(id: index + 1, kind: entry.kind))
        }
        return buffer
    }

    private let longRead = "read\n" + #"{"path":"/fixture/one.txt","lines":[1,2,3],"mode":"full"}"#
    private let longResult = #"{"files":[{"name":"one.txt","size":11},{"name":"two.txt","size":22}],"ok":true}"#

    // MARK: Consecutively delivered bodies

    func testConsecutiveBodiesAreShownExactlyAsReceived() {
        let round1 = build([
            ("user", "Read the fixture", true),
            ("tool_call", longRead, true),
            ("tool_result", String(longResult.prefix(20)), false),
        ])
        let round2 = build([
            ("user", "Read the fixture", true),
            ("tool_call", longRead, true),
            ("tool_result", longResult, true),
            ("assistant", "Both files read", false),
        ])
        let buffer = buffer([
            event(id: "r1", truncated: true, text: round1.text, spans: round1.spans),
            event(id: "r2", truncated: true, text: round2.text, spans: round2.spans),
        ])
        let entries = buffer.visibleEntries(component: "opencode_context")
        XCTAssertEqual(entries.count, 2)
        guard case let .event(first) = entries[0].kind, case let .event(second) = entries[1].kind else { return XCTFail() }
        XCTAssertEqual(first.payloadText, round1.text)
        XCTAssertEqual(second.payloadText, round2.text)
        XCTAssertEqual(second.requestSpans, round2.spans)
        XCTAssertEqual(second.readableText(embeddedJSON: false), ModelMonitorPayloadText.renderSpans(round2.text, round2.spans, embeddedJSON: false))
        XCTAssertTrue(second.readableText(embeddedJSON: false).contains("Read the fixture"))
    }

    func testGapBetweenConsecutiveBodiesDoesNotHideOrAlterEither() {
        let round1 = build([("user", "a", true)])
        let round2 = build([("user", "a", true), ("assistant", "b", true)])
        var buffer = ModelMonitorBuffer(capacity: 50)
        buffer.append(ModelMonitorEntry(id: 1, kind: event(id: "x", text: round1.text, spans: round1.spans).kind))
        buffer.append(ModelMonitorEntry(id: 2, kind: .gap))
        buffer.append(ModelMonitorEntry(id: 3, kind: event(id: "y", text: round2.text, spans: round2.spans).kind))
        XCTAssertEqual(buffer.entries.map(\.id), [1, 2, 3])
        guard case let .event(first) = buffer.entries[0].kind, case let .event(second) = buffer.entries[2].kind else { return XCTFail() }
        XCTAssertEqual(first.payloadText, round1.text)
        XCTAssertEqual(second.payloadText, round2.text)
        XCTAssertEqual(second.readableText(embeddedJSON: false), "user:\na\n\nassistant:\nb")
    }

    func testSecondRoundRendersStructuredToolJSONFromVerifiedSpansOnly() {
        let round = build([
            ("user", "Read the fixture", true),
            ("tool_call", longRead, true),
            ("tool", longResult, true),
            ("tool_result", #"{"partial":["#, false),
        ])
        let value = eventValue(event(id: "t", truncated: true, text: round.text, spans: round.spans))
        let full = value.readableText(embeddedJSON: true)
        XCTAssertTrue(full.contains("Tool call:\nread\nlines:"))
        XCTAssertTrue(full.contains("path: /fixture/one.txt"))
        XCTAssertTrue(full.contains("files:\n  - name: one.txt"))
        XCTAssertTrue(full.hasSuffix("Tool result:\n{\"partial\":["))
    }

    func testVerifiedSpansStillRenderCompleteToolJSON() {
        let round = build([
            ("tool_call", longRead, true),
            ("tool_result", longResult, true),
            ("tool_result", #"{"partial":["#, false),
        ])
        let value = ModelMonitorEvent(component: "opencode_context", callID: "v", time: nil, kind: .request,
                                      payload: .object(["text": .string(round.text)]), truncated: true, requestSpans: round.spans)
        XCTAssertEqual(value.requestSpans, round.spans)
        XCTAssertTrue(value.readableText(embeddedJSON: true).contains("files:\n  - name: one.txt"))
        XCTAssertTrue(value.readableText(embeddedJSON: true).hasSuffix("Tool result:\n{\"partial\":["))
    }

    func testUnspannedTruncatedRequestKeepsNestedToolJSONLiteral() {
        let text = "tool_result:\n" + longResult + "\n\ntool_result:\n" + #"{"partial":["#
        let value = ModelMonitorEvent(component: "opencode_context", callID: "u", time: nil, kind: .request,
                                      payload: .object(["text": .string(text)]), truncated: true, requestSpans: nil)
        XCTAssertNil(value.requestSpans)
        XCTAssertEqual(value.readableText(embeddedJSON: true), ModelMonitorPayloadText.render(.object(["text": .string(text)])))
        XCTAssertTrue(value.readableText(embeddedJSON: true).contains(#"{"files":[{"name":"one.txt""#))
        XCTAssertFalse(value.readableText(embeddedJSON: true).contains("files:\n  - name: one.txt"))
    }

    func testUnindexedTailStaysLiteralAfterVerifiedPrefix() {
        let prefix = build([("user", "repeat", true)])
        let tail = "Tool result:\n" + longResult
        let value = ModelMonitorEvent(component: "opencode_context", callID: "p", time: nil, kind: .request,
                                      payload: .object(["text": .string(prefix.text + "\n\n" + tail)]), truncated: true,
                                      requestSpans: prefix.spans)
        XCTAssertEqual(value.readableText(embeddedJSON: true), "user:\nrepeat\n\n" + tail)
    }

    func testFullViewWithoutEmbeddedRenderingKeepsEveryBlockVerbatim() {
        let round = build([("user", "u", true), ("tool_call", longRead, true)])
        let value = eventValue(event(id: "v", text: round.text, spans: round.spans))
        XCTAssertEqual(value.readableText(embeddedJSON: false), round.text)
    }

    // MARK: Malformed offsets and UTF-8

    func testMalformedSpansDropOnlyTheSpansAndKeepThePayload() {
        let (text, good) = build([("user", "é", true)])
        let cases: [[ModelMonitorSpan]] = [
            [ModelMonitorSpan(role: "user", start: 6, end: 2, complete: true)],
            [ModelMonitorSpan(role: "user", start: 6, end: 99, complete: true)],
            [ModelMonitorSpan(role: "user", start: 6, end: 7, complete: true)],
            [ModelMonitorSpan(role: "user", start: 7, end: 9, complete: true)],
            [ModelMonitorSpan(role: "bogus", start: 6, end: 9, complete: true)],
            [ModelMonitorSpan(role: "assistant", start: 6, end: 9, complete: true)],
            good + [ModelMonitorSpan(role: "user", start: 10, end: 11, complete: true)],
            [ModelMonitorSpan(role: "user", start: 6, end: 8, complete: false), ModelMonitorSpan(role: "user", start: 17, end: 18, complete: true)],
        ]
        for spans in cases {
            let value = ModelMonitorEvent(component: "opencode_context", callID: "m", time: nil, kind: .request,
                                          payload: .object(["text": .string(text)]), truncated: false, conversationID: "c", requestSpans: spans)
            XCTAssertNil(value.requestSpans, "malformed spans must be dropped: \(spans)")
            XCTAssertEqual(value.payloadText, text)
            XCTAssertNotNil(value.formattedPayload)
        }
    }

    func testTooManySpansAreRejected() {
        let blocks = Array(repeating: (role: "user", content: "x", complete: true), count: ModelMonitorSpan.maxCount + 1)
        let built = build(blocks)
        XCTAssertNil(ModelMonitorEvent(component: "opencode_context", callID: "m", time: nil, kind: .request,
                                       payload: .object(["text": .string(built.text)]), truncated: false, requestSpans: built.spans).requestSpans)
    }

    func testValidSpansOnTheCaptureCutKeepPartialTail() {
        let (text, spans) = build([("user", "é", true), ("assistant", "pa", false)])
        let value = ModelMonitorEvent(component: "opencode_context", callID: "m", time: nil, kind: .request,
                                      payload: .object(["text": .string(text)]), truncated: true, requestSpans: spans)
        XCTAssertEqual(value.requestSpans, spans)
        XCTAssertEqual(value.readableText(embeddedJSON: false), text)
    }

    // MARK: Copy and presentation

    func testDisplayCopyAndLocalSnapshotNeverReconstructEarlierBody() throws {
        let first = build([("user", "already sent", true)])
        let second = build([("assistant", "new body", true)])
        var feed = ModelMonitorFeed()
        feed.append(ModelMonitorEntry(id: 1, kind: event(id: "a", text: first.text, spans: first.spans).kind))
        feed.append(ModelMonitorEntry(id: 2, kind: event(id: "b", text: second.text, spans: second.spans).kind))
        let value = eventValue(try XCTUnwrap(feed.visibleEntries(component: "opencode_context").last))
        let expected = JSONValue.object(["text": .string(second.text)])
        XCTAssertEqual(value.readableText(embeddedJSON: true), second.text)
        let copy = try XCTUnwrap(value.formattedPayload)
        XCTAssertEqual(try JSONDecoder().decode(JSONValue.self, from: Data(copy.utf8)), expected)
        let snapshot = try XCTUnwrap(JSONSerialization.jsonObject(with: feed.localSnapshot(component: "opencode_context")) as? [String: Any])
        let entries = try XCTUnwrap(snapshot["entries"] as? [[String: Any]])
        let request = try XCTUnwrap(entries.last)
        XCTAssertEqual(request["payload"] as? [String: String], ["text": second.text])
    }

    func testSpanBackedRenderDoesNotTouchNonOpenCodeText() {
        let (text, spans) = build([("tool_call", longRead, true)])
        let value = ModelMonitorEvent(component: "worker", callID: "w", time: nil, kind: .request,
                                      payload: .object(["text": .string(text)]), truncated: false, requestSpans: spans)
        XCTAssertFalse(value.rendersEmbeddedJSON)
        XCTAssertNil(value.requestSpans)
        XCTAssertEqual(value.readableText(embeddedJSON: false), ModelMonitorPayloadText.render(.object(["text": .string(text)])))
        XCTAssertTrue(value.readableText(embeddedJSON: false).contains(#"{"path":"/fixture/one.txt""#))
    }
}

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

    private func event(id callID: String, sequence: Int64, kind: ModelMonitorEventKind = .request, conversation: String? = "conv",
                       truncated: Bool = false, incomplete: Bool = false, text: String, spans: [ModelMonitorSpan]?,
                       delta: ModelMonitorRequestDelta? = nil) -> ModelMonitorEntry {
        ModelMonitorEntry(id: 0, kind: .event(ModelMonitorEvent(
            component: "opencode_context", callID: callID, time: nil, kind: kind, payload: .object(["text": .string(text)]),
            truncated: truncated, conversationID: conversation, incomplete: incomplete, requestSpans: spans,
            sequence: sequence, requestDelta: delta)))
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

    private func spansDelta(_ base: Int64, _ skip: Int) -> ModelMonitorRequestDelta {
        ModelMonitorRequestDelta(baseSequence: base, skip: skip, kind: .spans)
    }

    private let longRead = "read\n" + #"{"path":"/fixture/one.txt","lines":[1,2,3],"mode":"full"}"#
    private let longResult = #"{"files":[{"name":"one.txt","size":11},{"name":"two.txt","size":22}],"ok":true}"#

    // MARK: Two-round long tool conversation

    func testSecondRoundShowsOnlyTheRemainderAfterTheServerMarkedBlocks() {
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
            event(id: "r1", sequence: 1, truncated: true, text: round1.text, spans: round1.spans),
            event(id: "r2", sequence: 2, truncated: true, text: round2.text, spans: round2.spans, delta: spansDelta(1, 2)),
        ])
        guard case let .event(second) = buffer.visibleEntries(component: "opencode_context").last?.kind else { return XCTFail() }
        XCTAssertEqual(second.appendedFromSpan, 2)
        XCTAssertEqual(second.appendedText(embeddedJSON: false),
                       "Tool result:\n" + longResult + "\n\nassistant:\nBoth files read")
        XCTAssertFalse(second.appendedText(embeddedJSON: false)!.contains("Read the fixture"))
        XCTAssertEqual(second.payloadText, round2.text)
    }

    func testStructuredToolJSONRendersPerCompleteBlockInTheFullView() {
        let round = build([
            ("user", "Read the fixture", true),
            ("tool_call", longRead, true),
            ("tool", longResult, true),
            ("tool_result", #"{"partial":["#, false),
        ])
        let value = eventValue(event(id: "t", sequence: 1, truncated: true, text: round.text, spans: round.spans))
        let full = value.readableText(embeddedJSON: true)
        XCTAssertTrue(full.contains("Tool call:\nread\nlines:"))
        XCTAssertTrue(full.contains("path: /fixture/one.txt"))
        XCTAssertTrue(full.contains("files:\n  - name: one.txt"))
        XCTAssertTrue(full.hasSuffix("Tool result:\n{\"partial\":["))
    }

    func testServerMarkedPrefixKeepsUnindexedTailVisible() {
        let round = build([("user", "repeat", true), ("assistant", "old reply", true)])
        let prefix = build([("user", "repeat", true)])
        let tail = "Tool result:\nunsupported but observed"
        let entries = buffer([
            event(id: "old", sequence: 1, text: round.text, spans: round.spans),
            event(id: "new", sequence: 2, incomplete: true, text: prefix.text + "\n\n" + tail, spans: prefix.spans, delta: spansDelta(1, 1)),
        ]).entries
        XCTAssertEqual(eventValue(entries[1]).appendedText(embeddedJSON: true), tail)
    }

    func testFullViewWithoutEmbeddedRenderingKeepsEveryBlockVerbatim() {
        let round = build([("user", "u", true), ("tool_call", longRead, true)])
        let value = eventValue(event(id: "v", sequence: 1, text: round.text, spans: round.spans))
        XCTAssertEqual(value.readableText(embeddedJSON: false), round.text)
    }

    func testIdenticalSecondRoundSaysNoNewRequestMessagesCaptured() {
        let round = build([("user", "hello", true), ("assistant", "hi", true)])
        let buffer = buffer([
            event(id: "a", sequence: 1, text: round.text, spans: round.spans),
            event(id: "b", sequence: 2, text: round.text, spans: round.spans, delta: spansDelta(1, 2)),
        ])
        guard case let .event(second) = buffer.visibleEntries(component: "opencode_context").last?.kind else { return XCTFail() }
        XCTAssertEqual(second.appendedText(embeddedJSON: false), "")
        XCTAssertEqual(second.payloadText, round.text)
    }

    func testRequestWithoutServerMarkerShowsWholePayload() {
        let round1 = build([("user", "a", true), ("assistant", "b", true)])
        let round2 = build([("user", "a", true), ("assistant", "b", true), ("user", "c", true)])
        let buffer = buffer([
            event(id: "p", sequence: 1, text: round1.text, spans: round1.spans),
            event(id: "q", sequence: 2, text: round2.text, spans: round2.spans),
        ])
        guard case let .event(second) = buffer.visibleEntries(component: "opencode_context").last?.kind else { return XCTFail() }
        XCTAssertNil(second.appendedFromSpan)
        XCTAssertNil(second.appendedText(embeddedJSON: false))
    }

    func testServerMarkerWithNoRetainedBaselineIsIgnored() {
        let round1 = build([("user", "a", true)])
        let round2 = build([("user", "a", true), ("assistant", "b", true)])
        var buffer = ModelMonitorBuffer(capacity: 50)
        buffer.append(ModelMonitorEntry(id: 1, kind: event(id: "x", sequence: 1, text: round1.text, spans: round1.spans).kind))
        buffer.append(ModelMonitorEntry(id: 2, kind: .gap))
        buffer.append(ModelMonitorEntry(id: 3, kind: event(id: "y", sequence: 3, text: round2.text, spans: round2.spans,
                                                           delta: spansDelta(1, 1)).kind))
        guard case let .event(second) = buffer.entries.last?.kind else { return XCTFail() }
        XCTAssertNil(second.appendedFromSpan)
    }

    func testMarkerSkippingMoreThanTheBaselineIsIgnored() {
        let round1 = build([("user", "a", true)])
        let round2 = build([("user", "a", true), ("assistant", "b", true)])
        let buffer = buffer([
            event(id: "x", sequence: 1, text: round1.text, spans: round1.spans),
            event(id: "y", sequence: 2, text: round2.text, spans: round2.spans, delta: spansDelta(1, 2)),
        ])
        guard case let .event(second) = buffer.entries.last?.kind else { return XCTFail() }
        XCTAssertNil(second.appendedFromSpan)
    }

    func testTruncatedReplyDoesNotResetTheRequestBaseline() {
        let round1 = build([("user", "a", true)])
        let round2 = build([("user", "a", true), ("user", "b", true)])
        let reply = ModelMonitorEntry(id: 0, kind: .event(ModelMonitorEvent(
            component: "opencode_context", callID: "rp", time: nil, kind: .response, payload: .object(["text": .string("cut")]),
            truncated: true, conversationID: "conv", sequence: 2)))
        let buffer = buffer([
            event(id: "r1", sequence: 1, text: round1.text, spans: round1.spans),
            reply,
            event(id: "r2", sequence: 3, text: round2.text, spans: round2.spans, delta: spansDelta(1, 1)),
        ])
        guard case let .event(second) = buffer.visibleEntries(component: "opencode_context").last?.kind else { return XCTFail() }
        XCTAssertEqual(second.appendedFromSpan, 1)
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

    func testCopyStillUsesTheCompleteOriginalPayload() {
        let (text, spans) = build([("user", "remember", true), ("assistant", "ok", true)])
        let payload = JSONValue.object(["text": .string(text)])
        let value = ModelMonitorEvent(component: "opencode_context", callID: "c", time: nil, kind: .request, payload: payload,
                                      truncated: false, conversationID: "conv", requestSpans: spans)
        let plain = ModelMonitorEvent(component: "opencode_context", callID: "c", time: nil, kind: .request, payload: payload,
                                      truncated: false, conversationID: "conv")
        XCTAssertEqual(value.formattedPayload, plain.formattedPayload)
        XCTAssertTrue(value.formattedPayload!.contains("remember"))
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

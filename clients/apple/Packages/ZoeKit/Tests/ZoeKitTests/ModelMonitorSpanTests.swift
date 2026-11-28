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

    // MARK: Two-round long tool conversation

    func testSecondRoundShowsOnlyTheRemainderAfterTheSharedCompleteBlocks() {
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
        guard case let .event(second) = buffer.visibleEntries(component: "opencode_context").last?.kind else { return XCTFail() }
        XCTAssertEqual(second.appendedFromSpan, 2)
        // The changed tool result and the unverified partial reply are both shown; the repeated user and tool call are not.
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
        let value = eventValue(event(id: "t", truncated: true, text: round.text, spans: round.spans))
        let full = value.readableText(embeddedJSON: true)
        XCTAssertTrue(full.contains("Tool call:\nread\nlines:"))
        XCTAssertTrue(full.contains("path: /fixture/one.txt"))
        XCTAssertTrue(full.contains("files:\n  - name: one.txt"))
        // The incomplete tool result is shown exactly as written, never interpreted.
        XCTAssertTrue(full.hasSuffix("Tool result:\n{\"partial\":["))
    }

    func testIncompleteSnapshotKeepsVerifiedPrefixAndShowsUnindexedTail() {
        let round = build([("user", "repeat", true), ("assistant", "old reply", true)])
        let prefix = build([("user", "repeat", true)])
        let tail = "Tool result:\nunsupported but observed"
        let entries = buffer([
            event(id: "old", text: round.text, spans: round.spans),
            event(id: "new", incomplete: true, text: prefix.text + "\n\n" + tail, spans: prefix.spans),
        ]).entries
        XCTAssertEqual(eventValue(entries[1]).appendedText(embeddedJSON: true), tail)
    }

    func testFullViewWithoutEmbeddedRenderingKeepsEveryBlockVerbatim() {
        let round = build([("user", "u", true), ("tool_call", longRead, true)])
        let value = eventValue(event(id: "v", text: round.text, spans: round.spans))
        XCTAssertEqual(value.readableText(embeddedJSON: false), round.text)
    }

    func testIdenticalSecondRoundSaysNoNewRequestMessagesCaptured() {
        let round = build([("user", "hello", true), ("assistant", "hi", true)])
        let buffer = buffer([
            event(id: "a", text: round.text, spans: round.spans),
            event(id: "b", text: round.text, spans: round.spans),
        ])
        guard case let .event(second) = buffer.visibleEntries(component: "opencode_context").last?.kind else { return XCTFail() }
        // Empty remainder: the view must not present "no content"; the window labels it "No new request messages captured".
        XCTAssertEqual(second.appendedText(embeddedJSON: false), "")
        XCTAssertEqual(second.payloadText, round.text)
    }

    func testGapBetweenRoundsShowsTheFullSnapshot() {
        let round1 = build([("user", "a", true)])
        let round2 = build([("user", "a", true), ("assistant", "b", true)])
        var buffer = ModelMonitorBuffer(capacity: 50)
        buffer.append(ModelMonitorEntry(id: 1, kind: event(id: "x", text: round1.text, spans: round1.spans).kind))
        buffer.append(ModelMonitorEntry(id: 2, kind: .gap))
        buffer.append(ModelMonitorEntry(id: 3, kind: event(id: "y", text: round2.text, spans: round2.spans).kind))
        guard case let .event(second) = buffer.entries.last?.kind else { return XCTFail() }
        XCTAssertNil(second.appendedFromSpan)
    }

    func testTruncatedReplyDoesNotResetTheRequestBaseline() {
        let round1 = build([("user", "a", true)])
        let round2 = build([("user", "a", true), ("user", "b", true)])
        let reply = ModelMonitorEntry(id: 0, kind: .event(ModelMonitorEvent(
            component: "opencode_context", callID: "rp", time: nil, kind: .response, payload: .object(["text": .string("cut")]),
            truncated: true, conversationID: "conv")))
        let buffer = buffer([
            event(id: "r1", text: round1.text, spans: round1.spans),
            reply,
            event(id: "r2", text: round2.text, spans: round2.spans),
        ])
        guard case let .event(second) = buffer.visibleEntries(component: "opencode_context").last?.kind else { return XCTFail() }
        XCTAssertEqual(second.appendedFromSpan, 1)
    }

    func testChangedLeadingBlockShowsFromTheDifference() {
        let round1 = build([("user", "a", true), ("assistant", "b", true)])
        let round2 = build([("user", "A", true), ("assistant", "b", true), ("user", "c", true)])
        let buffer = buffer([
            event(id: "p", text: round1.text, spans: round1.spans),
            event(id: "q", text: round2.text, spans: round2.spans),
        ])
        guard case let .event(second) = buffer.visibleEntries(component: "opencode_context").last?.kind else { return XCTFail() }
        // No shared complete leading block: nothing is suppressed, so the whole payload is the view.
        XCTAssertNil(second.appendedFromSpan)
        XCTAssertNil(second.appendedText(embeddedJSON: false))
    }

    // MARK: Malformed offsets and UTF-8

    func testMalformedSpansDropOnlyTheSpansAndKeepThePayload() {
        let (text, good) = build([("user", "é", true)])
        let cases: [[ModelMonitorSpan]] = [
            [ModelMonitorSpan(role: "user", start: 6, end: 2, complete: true)],               // start after end
            [ModelMonitorSpan(role: "user", start: 6, end: 99, complete: true)],               // beyond text
            [ModelMonitorSpan(role: "user", start: 6, end: 7, complete: true)],                // ends inside é
            [ModelMonitorSpan(role: "user", start: 7, end: 9, complete: true)],                // starts inside é
            [ModelMonitorSpan(role: "bogus", start: 6, end: 9, complete: true)],               // unknown role
            [ModelMonitorSpan(role: "assistant", start: 6, end: 9, complete: true)],           // heading does not match
            good + [ModelMonitorSpan(role: "user", start: 10, end: 11, complete: true)],      // duplicate heading / out of order
            // An incomplete block that is not the last one: text after it cannot be part of its own block.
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
        // Worker events keep the generic renderer: no structure interpretation.
        XCTAssertFalse(value.rendersEmbeddedJSON)
        XCTAssertNil(value.requestSpans)
        XCTAssertEqual(value.readableText(embeddedJSON: false), ModelMonitorPayloadText.render(.object(["text": .string(text)])))
        XCTAssertTrue(value.readableText(embeddedJSON: false).contains(#"{"path":"/fixture/one.txt""#))
    }
}

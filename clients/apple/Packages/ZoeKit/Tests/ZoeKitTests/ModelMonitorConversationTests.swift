import Foundation
import XCTest
@testable import ZoeKit

final class ModelMonitorConversationTests: XCTestCase {
    private func request(_ id: Int, component: String = "worker", conversation: String? = "conv-1", start: Bool = false,
                         truncated: Bool = false, callID: String? = nil) -> ModelMonitorEntry {
        ModelMonitorEntry(id: id, kind: .event(ModelMonitorEvent(
            component: component, callID: callID ?? "call-\(id)", time: nil, kind: .request, payload: .string("p\(id)"), truncated: truncated,
            conversationID: conversation, conversationStart: start)))
    }

    func testConversationStartWithoutIDIsStillMarkedAndNotGrouped() {
        let event = ModelMonitorEvent(component: "worker", callID: "c", time: nil, kind: .request, payload: nil, truncated: false,
                                      conversationStart: true)
        XCTAssertTrue(event.conversationStart)
        XCTAssertNil(event.conversationID)
        var buffer = ModelMonitorBuffer(capacity: 10)
        buffer.append(ModelMonitorEntry(id: 1, kind: .event(event)))
        buffer.append(request(2, conversation: nil))
        buffer.append(request(3, conversation: nil))
        XCTAssertEqual(buffer.entries.map(\.id), [1, 2, 3])
    }

    func testRetainedBodiesAreNotAlteredByConversationOrderOrGaps() {
        var buffer = ModelMonitorBuffer(capacity: 10)
        buffer.append(request(1, start: true))
        buffer.append(ModelMonitorEntry(id: 2, kind: .gap))
        buffer.append(request(3))
        buffer.append(request(4, truncated: true))
        let payloads: [JSONValue] = buffer.entries.compactMap { entry -> JSONValue? in
            guard case let .event(event) = entry.kind else { return nil }
            return event.payload
        }
        XCTAssertEqual(payloads, [.string("p1"), .string("p3"), .string("p4")])
    }

    func testOpenCodeFeedKeepsBodiesWithinItsOwnBuffer() {
        var feed = ModelMonitorFeed(capacity: 10)
        feed.append(request(1, component: "opencode_context"))
        feed.append(request(2, component: "opencode_context"))
        XCTAssertEqual(feed.visibleEntries(component: "opencode_context").map(\.id), [1, 2])
        XCTAssertTrue(feed.visibleEntries(component: nil).isEmpty)
    }

    func testCorrelationHashIsFirstEightBytesLowercaseHex() {
        let hash = ModelMonitorDiagnostics.correlationHash(subscriptionID: "sub-1")
        XCTAssertEqual(hash.count, 16)
        XCTAssertTrue(hash.allSatisfy { "0123456789abcdef".contains($0) })
        XCTAssertEqual(ModelMonitorDiagnostics.correlationHash(subscriptionID: "abc"), "ba7816bf8f01cfea")
    }

    func testDiagnosticsCoalesceRepeatedReasonWithinIntervalAndReportCount() {
        var diagnostics = ModelMonitorDiagnostics()
        let start = Date(timeIntervalSince1970: 1_000)
        XCTAssertEqual(diagnostics.note(.serverGap, now: start, correlationHash: "h", actual: 5),
                       "reason=server_gap;correlation_hash=h;actual=5")
        XCTAssertNil(diagnostics.note(.serverGap, now: start.addingTimeInterval(1), correlationHash: "h", actual: 6))
        XCTAssertNil(diagnostics.note(.serverGap, now: start.addingTimeInterval(2), correlationHash: "h", actual: 7))
        XCTAssertEqual(diagnostics.note(.sequenceJump, now: start.addingTimeInterval(2), correlationHash: "h", expected: 2, actual: 3),
                       "reason=sequence_jump;correlation_hash=h;expected=2;actual=3")
        XCTAssertEqual(diagnostics.note(.serverGap, now: start.addingTimeInterval(11), correlationHash: "h", actual: 8),
                       "reason=server_gap;correlation_hash=h;actual=8;coalesced=2")
    }

    func testDiagnosticsFlushFinalOccurrencesWithTheirMetadata() {
        let start = Date(timeIntervalSince1970: 1_000)
        var diagnostics = ModelMonitorDiagnostics()
        _ = diagnostics.note(.sequenceJump, now: start, correlationHash: "older", expected: 1, actual: 2)
        XCTAssertNil(diagnostics.note(.sequenceJump, now: start, correlationHash: "newer", expected: 3, actual: 6))
        XCTAssertEqual(diagnostics.flush(), ["reason=sequence_jump;correlation_hash=newer;expected=3;actual=6;coalesced=1"])
        XCTAssertTrue(diagnostics.flush().isEmpty)
    }

    func testSequenceJumpDiagnosticCarriesExpectedAndActualMetadataOnly() async throws {
        let socket = FixtureMCPSocket(), plan = SocketPlan([socket]), clock = ManualMCPClock()
        let transport = ClientWebSocketTransport(api: try mcpTestAPI(), clock: clock, factory: { plan.make($0) })
        let lines = DiagnosticLines()
        let channel = await ModelMonitorChannel.attach(to: transport, diagnostic: { lines.append($0) })
        var updates = await channel.begin().makeAsyncIterator()
        _ = await updates.next()
        try await awaitFixture(socket, .sent(1))
        let subscribe = try JSONDecoder().decode(JSONValue.self, from: await socket.sent[0])
        guard case let .string(id)? = subscribe[mcp: "subscription_id"] else { return XCTFail("missing id") }
        await socket.push(Data(#"{"channel":"model_monitor","type":"subscribed","subscription_id":"\#(id)"}"#.utf8))
        await socket.push(Data(#"{"channel":"model_monitor","type":"event","subscription_id":"\#(id)","sequence":1,"event":{"component":"worker","call_id":"c","time":"2026-11-18T10:00:00Z","type":"request","payload":{"text":"secret body"},"truncated":false}}"#.utf8))
        await socket.push(Data(#"{"channel":"model_monitor","type":"event","subscription_id":"\#(id)","sequence":4,"event":{"component":"worker","call_id":"c","time":"2026-11-18T10:00:00Z","type":"response","payload":{"text":"secret body"},"truncated":false}}"#.utf8))
        for _ in 0..<5 { _ = await updates.next() }
        let recorded = lines.values
        let jumps = recorded.filter { $0.hasPrefix("reason=sequence_jump;") }
        XCTAssertEqual(jumps.count, 1)
        let line = try XCTUnwrap(jumps.first)
        XCTAssertTrue(line.hasPrefix("reason=sequence_jump;correlation_hash=" + ModelMonitorDiagnostics.correlationHash(subscriptionID: id)))
        XCTAssertTrue(line.hasSuffix(";expected=2;actual=4"))
        XCTAssertFalse(recorded.contains { $0.contains("secret") })
        await channel.stop()
    }

    func testOlderFramesWithoutNewFieldsDecodeAsBeforeAndMalformedSpansDropOnlyTheSpans() async throws {
        let socket = FixtureMCPSocket(), plan = SocketPlan([socket]), clock = ManualMCPClock()
        let transport = ClientWebSocketTransport(api: try mcpTestAPI(), clock: clock, factory: { plan.make($0) })
        let channel = await ModelMonitorChannel.attach(to: transport)
        var updates = await channel.begin().makeAsyncIterator()
        _ = await updates.next()
        try await awaitFixture(socket, .sent(1))
        let subscribe = try JSONDecoder().decode(JSONValue.self, from: await socket.sent[0])
        guard case let .string(id)? = subscribe[mcp: "subscription_id"] else { return XCTFail("missing id") }
        await socket.push(Data(#"{"channel":"model_monitor","type":"subscribed","subscription_id":"\#(id)"}"#.utf8))
        await socket.push(Data(#"{"channel":"model_monitor","type":"event","subscription_id":"\#(id)","sequence":1,"event":{"component":"worker","call_id":"old","time":"2026-11-18T10:00:00Z","type":"request","payload":{"model":"m"},"truncated":false}}"#.utf8))
        await socket.push(Data(#"{"channel":"model_monitor","type":"event","subscription_id":"\#(id)","sequence":2,"event":{"component":"worker","call_id":"bad","time":"2026-11-18T10:00:00Z","type":"request","payload":{"model":"m"},"truncated":false,"conversation_id":"x","request_spans":"not-a-list"}}"#.utf8))
        var events: [ModelMonitorEvent] = []
        for _ in 0..<4 {
            if let event = await updates.next()?.entryEvent { events.append(event) }
        }
        XCTAssertEqual(events.map(\.callID), ["old", "bad"])
        XCTAssertNil(events[0].conversationID)
        XCTAssertEqual(events[1].conversationID, "x")
        XCTAssertNil(events[1].requestSpans)
        XCTAssertEqual(events[1].payload, .object(["model": .string("m")]))
        await channel.stop()
    }
}

final class DiagnosticLines: @unchecked Sendable {
    private let lock = NSLock()
    private var lines: [String] = []
    func append(_ line: String) { lock.withLock { lines.append(line) } }
    var values: [String] { lock.withLock { lines } }
}

private extension ModelMonitorUpdate {
    var entryEvent: ModelMonitorEvent? {
        if case let .entry(entry) = self, case let .event(event) = entry.kind { return event }
        return nil
    }
}

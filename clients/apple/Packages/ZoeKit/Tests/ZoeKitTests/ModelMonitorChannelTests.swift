import Foundation
import XCTest
@testable import ZoeKit

final class ModelMonitorChannelTests: XCTestCase {
    private func next(_ updates: inout AsyncStream<ModelMonitorUpdate>.Iterator) async throws -> ModelMonitorUpdate {
        let update = await updates.next()
        return try XCTUnwrap(update)
    }

    private func subscriptionID(in data: Data, type: String) throws -> String {
        let frame = try JSONDecoder().decode(JSONValue.self, from: data)
        XCTAssertEqual(frame[mcp: "channel"], .string("model_monitor"))
        XCTAssertEqual(frame[mcp: "type"], .string(type))
        guard case let .string(id)? = frame[mcp: "subscription_id"] else {
            XCTFail("missing subscription_id")
            return ""
        }
        return id
    }

    private func event(_ id: String, sequence: Int, type: String = "request", callID: String = "call-1") -> Data {
        Data(#"{"channel":"model_monitor","type":"event","subscription_id":"\#(id)","sequence":\#(sequence),"event":{"component":"worker","call_id":"\#(callID)","time":"2026-11-18T10:00:00Z","type":"\#(type)","payload":{"model":"m"},"truncated":false}}"#.utf8)
    }

    private func sentTypes(_ socket: FixtureMCPSocket) async throws -> [String] {
        var types: [String] = []
        for data in await socket.sent {
            let frame = try JSONDecoder().decode(JSONValue.self, from: data)
            guard case let .string(type)? = frame[mcp: "type"] else {
                XCTFail("frame without type")
                continue
            }
            types.append(type)
        }
        return types
    }

    func testSubscribesOnOpenSequencesGapsAndEndsWithoutReconnect() async throws {
        let socket = FixtureMCPSocket(), plan = SocketPlan([socket]), clock = ManualMCPClock()
        let transport = ClientWebSocketTransport(api: try mcpTestAPI(), clock: clock, factory: { plan.make($0) })
        let channel = await ModelMonitorChannel.attach(to: transport)
        var updates = await channel.begin().makeAsyncIterator()

        let connecting = try await next(&updates)
        XCTAssertEqual(connecting, .status(.connecting))
        try await awaitFixture(socket, .sent(1))
        let id = try subscriptionID(in: await socket.sent[0], type: "subscribe")
        let subscribing = try await next(&updates)
        XCTAssertEqual(subscribing, .status(.subscribing))

        await socket.push(Data(#"{"channel":"model_monitor","type":"subscribed","subscription_id":"\#(id)"}"#.utf8))
        let live = try await next(&updates)
        XCTAssertEqual(live, .status(.live))

        await socket.push(event(id, sequence: 1))
        guard case let .entry(firstEntry) = try await next(&updates), case let .event(firstEvent) = firstEntry.kind else {
            XCTFail("expected first event")
            return
        }
        XCTAssertEqual(firstEvent.component, "worker")
        XCTAssertEqual(firstEvent.kind, .request)
        XCTAssertEqual(firstEvent.callID, "call-1")
        XCTAssertNotNil(firstEvent.time)

        // Sequence 2 is missing, so a gap is emitted before sequence 3.
        await socket.push(event(id, sequence: 3, type: "response"))
        let gap = try await next(&updates)
        XCTAssertTrue(gap.isGap)
        guard case let .entry(thirdEntry) = try await next(&updates), case let .event(thirdEvent) = thirdEntry.kind else {
            XCTFail("expected sequence 3 event")
            return
        }
        XCTAssertEqual(thirdEvent.kind, .response)

        // A server gap frame is non-terminal and keeps the subscription live.
        await socket.push(Data(#"{"channel":"model_monitor","type":"gap","subscription_id":"\#(id)","sequence":5}"#.utf8))
        let serverGap = try await next(&updates)
        XCTAssertTrue(serverGap.isGap)

        // Terminal end: the subscription ends and does not reconnect on its own.
        await socket.push(Data(#"{"channel":"model_monitor","type":"error","subscription_id":"\#(id)","error":{"code":"subscription_ended"}}"#.utf8))
        let ended = try await next(&updates)
        XCTAssertEqual(ended, .status(.ended))
        try await awaitFixture(socket, .closed)
        await clock.advance(100)
        XCTAssertEqual(plan.count, 1)
        let sentCount = await socket.sent.count
        XCTAssertEqual(sentCount, 1)
    }

    func testReconnectMarksGapAndResubscribesWithNewSubscription() async throws {
        let first = FixtureMCPSocket(), second = FixtureMCPSocket()
        let plan = SocketPlan([first, second]), clock = ManualMCPClock()
        let transport = ClientWebSocketTransport(api: try mcpTestAPI(), clock: clock, factory: { plan.make($0) })
        let channel = await ModelMonitorChannel.attach(to: transport)
        var updates = await channel.begin().makeAsyncIterator()

        try await awaitFixture(first, .sent(1))
        let firstID = try subscriptionID(in: await first.sent[0], type: "subscribe")
        await first.push(Data(#"{"channel":"model_monitor","type":"subscribed","subscription_id":"\#(firstID)"}"#.utf8))
        let connecting = try await next(&updates)
        XCTAssertEqual(connecting, .status(.connecting))
        let subscribing = try await next(&updates)
        XCTAssertEqual(subscribing, .status(.subscribing))
        let live = try await next(&updates)
        XCTAssertEqual(live, .status(.live))
        // Read the event before disconnecting, so the socket cannot close before the frame is consumed.
        await first.push(event(firstID, sequence: 1))
        let firstEvent = try await next(&updates)
        XCTAssertTrue(firstEvent.isEvent)
        await first.disconnect()

        // The reconnect backoff is the only clock sleep; it is observed directly, not by polling.
        await clock.awaitSleeper(seconds: 1)
        await clock.advance(1)
        try await awaitFixture(second, .sent(1))
        let secondID = try subscriptionID(in: await second.sent[0], type: "subscribe")
        XCTAssertNotEqual(firstID, secondID)

        await channel.stop()
        try await awaitFixture(second, .closed)
        let sent = await second.sent
        XCTAssertEqual(sent.count, 2)
        XCTAssertEqual(try subscriptionID(in: sent[1], type: "unsubscribe"), secondID)

        let gap = try await next(&updates)
        XCTAssertTrue(gap.isGap)
        let reconnecting = try await next(&updates)
        XCTAssertEqual(reconnecting, .status(.reconnecting))
        let resubscribing = try await next(&updates)
        XCTAssertEqual(resubscribing, .status(.subscribing))
        let idle = try await next(&updates)
        XCTAssertEqual(idle, .status(.idle))
        let reset = try await next(&updates)
        XCTAssertEqual(reset, .reset)
        let finished = await updates.next()
        XCTAssertNil(finished)
    }

    func testMonitorDemandDoesNotTearDownSharedSocket() async throws {
        let socket = FixtureMCPSocket(), plan = SocketPlan([socket]), clock = ManualMCPClock()
        let transport = ClientWebSocketTransport(api: try mcpTestAPI(), clock: clock, factory: { plan.make($0) })
        await transport.setNeeded(true)
        let channel = await ModelMonitorChannel.attach(to: transport)
        _ = await channel.begin()
        try await awaitFixture(socket, .sent(1))
        await channel.stop()
        try await awaitFixture(socket, .sent(2))
        // The MCP demand keeps the shared socket open after the monitor closes.
        let closes = await socket.closeCount
        XCTAssertEqual(closes, 0)
        XCTAssertEqual(plan.count, 1)
        await transport.setNeeded(false)
    }

    func testLateRegistrationOnOpenSocketSubscribesWithoutMissedOpen() async throws {
        let socket = FixtureMCPSocket(), plan = SocketPlan([socket]), clock = ManualMCPClock()
        let transport = ClientWebSocketTransport(api: try mcpTestAPI(), clock: clock, factory: { plan.make($0) })
        // Another channel opens the shared socket first; the monitor joins later and never receives the original opened callback.
        await transport.setNeeded(true)
        try await awaitFixture(socket, .opened)
        let channel = await ModelMonitorChannel.attach(to: transport)
        _ = await channel.begin()
        try await awaitFixture(socket, .sent(1))
        _ = try subscriptionID(in: await socket.sent[0], type: "subscribe")
        await transport.setNeeded(false)
    }

    func testStopAfterStartLeavesNoSubscriptionOrReconnect() async throws {
        let socket = FixtureMCPSocket(), plan = SocketPlan([socket]), clock = ManualMCPClock()
        let transport = ClientWebSocketTransport(api: try mcpTestAPI(), clock: clock, factory: { plan.make($0) })
        let channel = await ModelMonitorChannel.attach(to: transport)
        _ = await channel.begin()
        try await awaitFixture(socket, .sent(1))
        await channel.stop()
        try await awaitFixture(socket, .closed)
        let types = try await sentTypes(socket)
        XCTAssertEqual(types, ["subscribe", "unsubscribe"])
        await clock.advance(100)
        XCTAssertEqual(plan.count, 1)
    }

    func testStopBeforeBeginDoesNotCancelLaterStart() async throws {
        let socket = FixtureMCPSocket(), plan = SocketPlan([socket]), clock = ManualMCPClock()
        let transport = ClientWebSocketTransport(api: try mcpTestAPI(), clock: clock, factory: { plan.make($0) })
        let channel = await ModelMonitorChannel.attach(to: transport)
        await channel.stop()
        var updates = await channel.begin().makeAsyncIterator()
        let first = try await next(&updates)
        XCTAssertEqual(first, .status(.connecting))
        try await awaitFixture(socket, .sent(1))
        let types = try await sentTypes(socket)
        XCTAssertEqual(types, ["subscribe"])
        await channel.stop()
        try await awaitFixture(socket, .closed)
    }

    /// Overlap without a circular wait: `begin()` is parked inside the lifecycle queue after demand is set, `stop()` is launched
    /// as a child task, and the test waits only for `stop()` to be chained behind `begin()` before releasing the gate.
    /// Demand created a socket that is discarded without `opened()` or any subscribe, so no reconnect may follow.
    func testStopEnqueuedBehindParkedStartLeavesIdleWithoutReconnect() async throws {
        let socket = FixtureMCPSocket(), plan = SocketPlan([socket]), clock = ManualMCPClock()
        let transport = ClientWebSocketTransport(api: try mcpTestAPI(), clock: clock, factory: { plan.make($0) })
        let channel = await ModelMonitorChannel.attach(to: transport)
        let parked = AsyncGate(), release = AsyncGate(), stopEnqueued = AsyncGate()
        await channel.setStartGateForTesting {
            await parked.open()
            await release.wait()
        }
        let begin = Task { await channel.begin() }
        await parked.wait()
        // Arm the enqueue signal only now, so the first observed enqueue is stop's.
        await channel.setEnqueuedObserverForTesting { await stopEnqueued.open() }
        let stop = Task { await channel.stop() }
        await stopEnqueued.wait()
        await channel.setEnqueuedObserverForTesting(nil)
        // Stop is chained behind the parked begin and cannot run until release; releasing now cannot deadlock.
        await release.open()
        _ = await begin.value
        await stop.value
        await channel.setStartGateForTesting(nil)

        let finalStatus = await channel.status
        XCTAssertEqual(finalStatus, .idle)
        // A subscribe may have been sent before stop. Any such subscribe must be matched by an unsubscribe, with no residue.
        let types = try await sentTypes(socket)
        XCTAssertEqual(types.filter { $0 == "subscribe" }.count, types.filter { $0 == "unsubscribe" }.count)
        // Demand is gone, so no reconnect may happen after stop: the socket count must not grow across a backoff interval.
        let createdAtStop = plan.count
        await clock.advance(100)
        XCTAssertEqual(plan.count, createdAtStop)
        let sentAfter = try await sentTypes(socket)
        XCTAssertEqual(sentAfter, types)
    }

    /// Stop after a parked start has subscribed: the unsubscribe matches the subscribe and demand is released.
    func testStopAfterSubscribedStartSendsMatchingUnsubscribe() async throws {
        let socket = FixtureMCPSocket(), plan = SocketPlan([socket]), clock = ManualMCPClock()
        let transport = ClientWebSocketTransport(api: try mcpTestAPI(), clock: clock, factory: { plan.make($0) })
        let channel = await ModelMonitorChannel.attach(to: transport)
        _ = await channel.begin()
        try await awaitFixture(socket, .sent(1))
        await channel.stop()
        try await awaitFixture(socket, .closed)
        let types = try await sentTypes(socket)
        XCTAssertEqual(types, ["subscribe", "unsubscribe"])
        XCTAssertEqual(plan.count, 1)
    }

    func testBufferKeepsEveryEntryAndGapsWhenFiltered() {
        var buffer = ModelMonitorBuffer()
        let event = ModelMonitorEvent(component: "steward", callID: "c", time: nil, kind: .request, payload: nil, truncated: false)
        buffer.append(ModelMonitorEntry(id: 1, kind: .event(event)))
        buffer.append(ModelMonitorEntry(id: 2, kind: .gap()))
        buffer.append(ModelMonitorEntry(id: 3, kind: .event(ModelMonitorEvent(component: "worker", callID: "d", time: nil, kind: .response, payload: nil, truncated: false))))
        XCTAssertEqual(buffer.entries.map(\.id), [1, 2, 3])
        XCTAssertEqual(buffer.visibleEntries(component: "steward").map(\.id), [1, 2])
        XCTAssertEqual(buffer.visibleEntries(component: nil).map(\.id), [1, 2, 3])
        buffer.clear()
        XCTAssertTrue(buffer.entries.isEmpty)
    }

    func testIncompleteReasonsWireAndSnapshot() async throws {
        let socket = FixtureMCPSocket(), plan = SocketPlan([socket]), clock = ManualMCPClock()
        let transport = ClientWebSocketTransport(api: try mcpTestAPI(), clock: clock, factory: { plan.make($0) })
        let channel = await ModelMonitorChannel.attach(to: transport)
        var updates = await channel.begin().makeAsyncIterator()
        _ = await updates.next()
        try await awaitFixture(socket, .sent(1))
        let id = try subscriptionID(in: await socket.sent[0], type: "subscribe")
        _ = await updates.next()
        await socket.push(Data(#"{"channel":"model_monitor","type":"subscribed","subscription_id":"\#(id)"}"#.utf8))
        _ = await updates.next()
        await socket.push(Data(#"{"channel":"model_monitor","type":"event","subscription_id":"\#(id)","sequence":1,"event":{"component":"opencode_context","call_id":"a","time":"2026-11-18T10:00:00Z","type":"request","payload":{"text":"x"},"incomplete":true,"incomplete_reasons":["opaque_reasoning","future_reason","attachment_rejected"]}}"#.utf8))
        guard case let .entry(entry) = try await next(&updates), case let .event(event) = entry.kind else { return XCTFail("expected event") }
        let reasons = ["opaque_reasoning", "future_reason", "attachment_rejected"]
        XCTAssertTrue(event.incomplete)
        XCTAssertEqual(event.incompleteReasons, reasons)
        var feed = ModelMonitorFeed()
        feed.append(entry)
        let snapshot = try XCTUnwrap(JSONSerialization.jsonObject(with: feed.localSnapshot()) as? [String: Any])
        let record = try XCTUnwrap((snapshot["entries"] as? [[String: Any]])?.first)
        XCTAssertEqual(record["incomplete_reasons"] as? [String], reasons)
        await channel.stop()
    }

    func testConsecutiveBodiesAreDeliveredAsReceivedWithoutClientFiltering() async throws {
        let socket = FixtureMCPSocket(), plan = SocketPlan([socket]), clock = ManualMCPClock()
        let transport = ClientWebSocketTransport(api: try mcpTestAPI(), clock: clock, factory: { plan.make($0) })
        let channel = await ModelMonitorChannel.attach(to: transport)
        var updates = await channel.begin().makeAsyncIterator()
        _ = await updates.next()
        try await awaitFixture(socket, .sent(1))
        let id = try subscriptionID(in: await socket.sent[0], type: "subscribe")
        _ = await updates.next()
        await socket.push(Data(#"{"channel":"model_monitor","type":"subscribed","subscription_id":"\#(id)"}"#.utf8))
        _ = await updates.next()
        await socket.push(Data(#"{"channel":"model_monitor","type":"event","subscription_id":"\#(id)","sequence":1,"event":{"component":"opencode_context","call_id":"a","time":"2026-11-18T10:00:00Z","type":"request","payload":{"text":"user:\nhi"},"truncated":false,"conversation_id":"c","request_spans":[{"role":"user","start":6,"end":8,"complete":true}]}}"#.utf8))
        await socket.push(Data(#"{"channel":"model_monitor","type":"event","subscription_id":"\#(id)","sequence":2,"event":{"component":"opencode_context","call_id":"b","time":"2026-11-18T10:00:00Z","type":"request","payload":{"text":"user:\nhi\n\nassistant:\nyo"},"truncated":false,"conversation_id":"c","request_spans":[{"role":"user","start":6,"end":8,"complete":true},{"role":"assistant","start":21,"end":23,"complete":true}]}}"#.utf8))
        guard case let .entry(first) = try await next(&updates), case let .event(firstEvent) = first.kind else { return XCTFail("expected first event") }
        guard case let .entry(second) = try await next(&updates), case let .event(secondEvent) = second.kind else { return XCTFail("expected second event") }
        XCTAssertEqual(firstEvent.payloadText, "user:\nhi")
        XCTAssertEqual(firstEvent.requestSpans, [ModelMonitorSpan(role: "user", start: 6, end: 8, complete: true)])
        XCTAssertEqual(secondEvent.payloadText, "user:\nhi\n\nassistant:\nyo")
        XCTAssertEqual(secondEvent.requestSpans, [
            ModelMonitorSpan(role: "user", start: 6, end: 8, complete: true),
            ModelMonitorSpan(role: "assistant", start: 21, end: 23, complete: true),
        ])
        XCTAssertEqual(secondEvent.readableText(embeddedJSON: false), "user:\nhi\n\nassistant:\nyo")
        var feed = ModelMonitorFeed()
        feed.append(first)
        feed.append(second)
        guard case let .event(rendered)? = feed.visibleEntries(component: "opencode_context").last?.kind else {
            return XCTFail("expected rendered OpenCode event")
        }
        XCTAssertEqual(rendered.payloadText, "user:\nhi\n\nassistant:\nyo")
        XCTAssertEqual(rendered.readableText(embeddedJSON: false), "user:\nhi\n\nassistant:\nyo")
        await channel.stop()
    }

    /// Exact wire shape: subscribe requests OpenCode context; unsubscribe stays the bare frame old servers already accept.
    func testSubscribeAndUnsubscribeWireFramesAreExact() async throws {
        let socket = FixtureMCPSocket(), plan = SocketPlan([socket]), clock = ManualMCPClock()
        let transport = ClientWebSocketTransport(api: try mcpTestAPI(), clock: clock, factory: { plan.make($0) })
        let channel = await ModelMonitorChannel.attach(to: transport)
        _ = await channel.begin()
        try await awaitFixture(socket, .sent(1))
        let subscribe = try JSONDecoder().decode(JSONValue.self, from: await socket.sent[0])
        let id = try subscriptionID(in: await socket.sent[0], type: "subscribe")
        XCTAssertEqual(subscribe, .object([
            "channel": .string("model_monitor"),
            "type": .string("subscribe"),
            "subscription_id": .string(id),
            "include_opencode_context": .bool(true),
        ]))
        await channel.stop()
        try await awaitFixture(socket, .closed)
        let unsubscribe = try JSONDecoder().decode(JSONValue.self, from: await socket.sent[1])
        XCTAssertEqual(unsubscribe, .object([
            "channel": .string("model_monitor"),
            "type": .string("unsubscribe"),
            "subscription_id": .string(id),
        ]))
    }

    func testOpenCodeContextIsOnlyInItsOwnTabAndNotOverview() {
        XCTAssertTrue(ModelMonitorChannel.components.contains("opencode_context"))
        var buffer = ModelMonitorBuffer()
        let opencode = ModelMonitorEvent(component: "opencode_context", callID: "oc", time: nil, kind: .request, payload: .string("x"), truncated: false)
        let worker = ModelMonitorEvent(component: "worker", callID: "w", time: nil, kind: .request, payload: nil, truncated: false)
        let unknown = ModelMonitorEvent(component: "future_component", callID: "u", time: nil, kind: .request, payload: nil, truncated: false)
        buffer.append(ModelMonitorEntry(id: 1, kind: .event(opencode)))
        buffer.append(ModelMonitorEntry(id: 2, kind: .gap()))
        buffer.append(ModelMonitorEntry(id: 3, kind: .event(worker)))
        buffer.append(ModelMonitorEntry(id: 4, kind: .event(unknown)))
        // Overview omits OpenCode events but keeps gaps and unknown components, whose unchanged fallback is Overview-only.
        XCTAssertEqual(buffer.visibleEntries(component: nil).map(\.id), [2, 3, 4])
        XCTAssertEqual(buffer.visibleEntries(component: "opencode_context").map(\.id), [1, 2])
        XCTAssertEqual(buffer.visibleEntries(component: "worker").map(\.id), [2, 3])
    }

    private func chunkFrames(_ frame: Data, id: String, pieces: Int) -> [Data] {
        let size = (frame.count + pieces - 1) / pieces
        return stride(from: 0, to: frame.count, by: size).map { start in
            let piece = frame[start..<min(start + size, frame.count)]
            let final = start + size >= frame.count
            return Data(#"{"channel":"model_monitor","type":"event_chunk","subscription_id":"\#(id)","data":"\#(piece.base64EncodedString())","final":\#(final)}"#.utf8)
        }
    }

    private func largeEventFrame(_ id: String, sequence: Int, callID: String) -> Data {
        let text = String(repeating: "a", count: 40_000)
        return Data(#"{"channel":"model_monitor","type":"event","subscription_id":"\#(id)","sequence":\#(sequence),"event":{"component":"worker","call_id":"\#(callID)","time":"2026-11-18T10:00:00Z","type":"request","payload":{"text":"\#(text)"},"truncated":false}}"#.utf8)
    }

    private func subscribeLive(_ socket: FixtureMCPSocket, _ updates: inout AsyncStream<ModelMonitorUpdate>.Iterator) async throws -> String {
        try await awaitFixture(socket, .sent(1))
        let id = try subscriptionID(in: await socket.sent[0], type: "subscribe")
        _ = await updates.next()
        _ = await updates.next()
        await socket.push(Data(#"{"channel":"model_monitor","type":"subscribed","subscription_id":"\#(id)"}"#.utf8))
        _ = await updates.next()
        return id
    }

    func testChunkedEventIsReassembledAndSequencedNormally() async throws {
        let socket = FixtureMCPSocket(), plan = SocketPlan([socket]), clock = ManualMCPClock()
        let transport = ClientWebSocketTransport(api: try mcpTestAPI(), clock: clock, factory: { plan.make($0) })
        let channel = await ModelMonitorChannel.attach(to: transport)
        var updates = await channel.begin().makeAsyncIterator()
        let id = try await subscribeLive(socket, &updates)

        for chunk in chunkFrames(largeEventFrame(id, sequence: 1, callID: "big"), id: id, pieces: 3) {
            await socket.push(chunk)
        }
        guard case let .entry(entry) = try await next(&updates), case let .event(reassembled) = entry.kind else {
            return XCTFail("expected reassembled event")
        }
        XCTAssertEqual(reassembled.callID, "big")
        XCTAssertEqual(reassembled.payloadText?.count, 40_000)
        XCTAssertEqual(reassembled.payloadByteCount, 40_011)

        await socket.push(event(id, sequence: 2, callID: "after"))
        let after = try await next(&updates)
        guard case let .entry(afterEntry) = after, case let .event(afterEvent) = afterEntry.kind else { return XCTFail("expected event") }
        XCTAssertEqual(afterEvent.payloadByteCount, ModelMonitorPayloadBytes.count(event(id, sequence: 2, callID: "after")))
        await channel.stop()
    }

    func testChunkGapDiscardsPartialFrameAndMarksGap() async throws {
        let socket = FixtureMCPSocket(), plan = SocketPlan([socket]), clock = ManualMCPClock()
        let transport = ClientWebSocketTransport(api: try mcpTestAPI(), clock: clock, factory: { plan.make($0) })
        let channel = await ModelMonitorChannel.attach(to: transport)
        var updates = await channel.begin().makeAsyncIterator()
        let id = try await subscribeLive(socket, &updates)

        let partial = chunkFrames(largeEventFrame(id, sequence: 1, callID: "lost"), id: id, pieces: 3)
        await socket.push(partial[0])
        await socket.push(event(id, sequence: 1, callID: "next"))
        let gap = try await next(&updates)
        XCTAssertTrue(gap.isGap)
        guard case let .entry(entry) = try await next(&updates), case let .event(event) = entry.kind else {
            return XCTFail("expected the following event")
        }
        XCTAssertEqual(event.callID, "next")
        await channel.stop()
    }

    func testCorruptChunkedFrameIsDiscardedWithoutEvent() async throws {
        let socket = FixtureMCPSocket(), plan = SocketPlan([socket]), clock = ManualMCPClock()
        let transport = ClientWebSocketTransport(api: try mcpTestAPI(), clock: clock, factory: { plan.make($0) })
        let channel = await ModelMonitorChannel.attach(to: transport)
        var updates = await channel.begin().makeAsyncIterator()
        let id = try await subscribeLive(socket, &updates)

        let truncated = largeEventFrame(id, sequence: 1, callID: "cut").prefix(1_000)
        await socket.push(Data(#"{"channel":"model_monitor","type":"event_chunk","subscription_id":"\#(id)","data":"\#(Data(truncated).base64EncodedString())","final":true}"#.utf8))
        let gap = try await next(&updates)
        XCTAssertTrue(gap.isGap)
        await socket.push(event(id, sequence: 1, callID: "ok"))
        guard case let .entry(entry) = try await next(&updates), case let .event(event) = entry.kind else {
            return XCTFail("expected the following event")
        }
        XCTAssertEqual(event.callID, "ok")
        await channel.stop()
    }

    func testChunkForAnotherSubscriptionIsIgnored() async throws {
        let socket = FixtureMCPSocket(), plan = SocketPlan([socket]), clock = ManualMCPClock()
        let transport = ClientWebSocketTransport(api: try mcpTestAPI(), clock: clock, factory: { plan.make($0) })
        let channel = await ModelMonitorChannel.attach(to: transport)
        var updates = await channel.begin().makeAsyncIterator()
        let id = try await subscribeLive(socket, &updates)

        let frames = chunkFrames(largeEventFrame(id, sequence: 1, callID: "other"), id: "someone-else", pieces: 2)
        for chunk in frames { await socket.push(chunk) }
        await socket.push(event(id, sequence: 1, callID: "mine"))
        guard case let .entry(entry) = try await next(&updates), case let .event(event) = entry.kind else {
            return XCTFail("expected the subscription's own event")
        }
        XCTAssertEqual(event.callID, "mine")
        await channel.stop()
    }

    func testOpenCodeEntriesStayInTheirOwnViewWithoutTrimming() {
        var feed = ModelMonitorFeed()
        func event(_ id: Int, _ component: String, _ callID: String) -> ModelMonitorEntry {
            ModelMonitorEntry(id: id, kind: .event(ModelMonitorEvent(component: component, callID: callID, time: nil, kind: .request, payload: nil, truncated: false)))
        }
        feed.append(event(1, "worker", "worker-call"))
        feed.append(ModelMonitorEntry(id: 2, kind: .gap()))
        for index in 0..<5 {
            feed.append(event(3 + index, "opencode_context", "oc-\(index)"))
        }

        XCTAssertEqual(feed.visibleEntries(component: nil).map(\.id), [1, 2])
        XCTAssertEqual(feed.visibleEntries(component: "worker").map(\.id), [1, 2])
        XCTAssertEqual(feed.callLabels(component: nil)["worker-call"], "worker-c")
        XCTAssertEqual(feed.visibleEntries(component: "opencode_context").map(\.id), [2, 3, 4, 5, 6, 7])
        XCTAssertNotNil(feed.callLabels(component: "opencode_context")["oc-4"])
        XCTAssertNil(feed.callLabels(component: "opencode_context")["worker-call"])
    }

    func testScopedServerGapFrameCarriesComponentAndReasonAndOldFrameStaysGlobal() async throws {
        let socket = FixtureMCPSocket(), plan = SocketPlan([socket]), clock = ManualMCPClock()
        let transport = ClientWebSocketTransport(api: try mcpTestAPI(), clock: clock, factory: { plan.make($0) })
        let channel = await ModelMonitorChannel.attach(to: transport)
        var updates = await channel.begin().makeAsyncIterator()
        let id = try await subscribeLive(socket, &updates)

        await socket.push(Data(#"{"channel":"model_monitor","type":"gap","subscription_id":"\#(id)","sequence":1,"component":"worker_rotation","reason":"queue_overflow"}"#.utf8))
        let scoped = try await next(&updates)
        XCTAssertEqual(scoped, .entry(ModelMonitorEntry(id: 1, kind: .gap(component: "worker_rotation", reason: "queue_overflow"))))

        await socket.push(Data(#"{"channel":"model_monitor","type":"gap","subscription_id":"\#(id)","sequence":2}"#.utf8))
        let legacy = try await next(&updates)
        XCTAssertEqual(legacy, .entry(ModelMonitorEntry(id: 2, kind: .gap())))
        await channel.stop()
    }

    func testScopedGapsAreVisibleOnlyWhereTheirComponentBelongs() {
        var feed = ModelMonitorFeed()
        feed.append(ModelMonitorEntry(id: 1, kind: .gap(component: "worker", reason: "queue_overflow")))
        feed.append(ModelMonitorEntry(id: 2, kind: .gap(component: "worker_rotation", reason: "queue_overflow")))
        feed.append(ModelMonitorEntry(id: 3, kind: .gap(component: "opencode_context", reason: "queue_overflow")))
        feed.append(ModelMonitorEntry(id: 4, kind: .gap()))
        XCTAssertEqual(feed.visibleEntries(component: nil).map(\.id), [1, 2, 4])
        XCTAssertEqual(feed.visibleEntries(component: "worker").map(\.id), [1, 4])
        XCTAssertEqual(feed.visibleEntries(component: "worker_rotation").map(\.id), [2, 4])
        XCTAssertEqual(feed.visibleEntries(component: "opencode_context").map(\.id), [3, 4])
        XCTAssertEqual(feed.visibleEntries(component: "steward").map(\.id), [4])
    }

    func testShortCallLabelsAreUniqueAndKeepFullIDForShortInputs() {
        let ids = ["abcdef12-0000", "abcdef12-0001", "fedcba98-0000"]
        let labels = ModelMonitorCallID.shortLabels(for: ids)
        XCTAssertEqual(Set(labels.values).count, ids.count)
        XCTAssertEqual(labels["fedcba98-0000"], "fedcba98")
        // The two colliding IDs share a 12-character prefix, so their labels need the full 13 characters.
        XCTAssertEqual(labels["abcdef12-0000"], "abcdef12-0000")
        XCTAssertEqual(ModelMonitorCallID.shortLabels(for: ["c-1"])["c-1"], "c-1")
    }

    func testFormattedPayloadIsNeverClipped() {
        let long = String(repeating: "x", count: 5000)
        let event = ModelMonitorEvent(component: "worker", callID: "c", time: nil, kind: .response, payload: .string(long), truncated: false)
        XCTAssertEqual(event.formattedPayload?.count, long.count + 2)
    }
}

/// One-shot barrier: `wait()` suspends until `open()`; `open()` may run first.
actor AsyncGate {
    private var opened = false
    private var waiters: [CheckedContinuation<Void, Never>] = []

    func open() {
        opened = true
        for waiter in waiters { waiter.resume() }
        waiters.removeAll()
    }

    func wait() async {
        if opened { return }
        await withCheckedContinuation { waiters.append($0) }
    }
}

private extension ModelMonitorUpdate {
    var isGap: Bool {
        if case let .entry(entry) = self, case .gap = entry.kind { return true }
        return false
    }

    var isEvent: Bool {
        if case let .entry(entry) = self, case .event = entry.kind { return true }
        return false
    }
}

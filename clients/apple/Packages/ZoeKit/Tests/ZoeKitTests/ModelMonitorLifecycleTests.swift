#if os(macOS)
import Combine
import Foundation
import XCTest
@testable import ZoeKit
@testable import ZoeUI

@MainActor final class ModelMonitorLifecycleTests: XCTestCase {
    private func setupChannel() async throws -> (FixtureMCPSocket, ClientWebSocketTransport, ModelMonitorChannel) {
        let socket = FixtureMCPSocket()
        let plan = SocketPlan([socket])
        let transport = ClientWebSocketTransport(api: try mcpTestAPI(), clock: ManualMCPClock(), factory: { plan.make($0) })
        return (socket, transport, await ModelMonitorChannel.attach(to: transport))
    }

    private func subscriptionID(_ socket: FixtureMCPSocket) async throws -> String {
        try await awaitFixture(socket, .sent(1))
        let frame = try JSONDecoder().decode(JSONValue.self, from: await socket.sent[0])
        guard case let .string(id)? = frame[mcp: "subscription_id"] else { throw NSError(domain: "missing subscription", code: 1) }
        return id
    }

    private func sendEvent(_ socket: FixtureMCPSocket, id: String, sequence: Int, model: ModelMonitorModel) async {
        let received = expectation(description: "event received")
        let subscription = model.$visibleEntries.dropFirst().filter { !$0.isEmpty }.first().sink { _ in received.fulfill() }
        await socket.push(Data(#"{"channel":"model_monitor","type":"event","subscription_id":"\#(id)","sequence":\#(sequence),"event":{"component":"worker","time":"2026-11-18T10:00:00Z","call_id":"c\#(sequence)","type":"request","payload":"a","truncated":false}}"#.utf8))
        await fulfillment(of: [received], timeout: 5)
        subscription.cancel()
    }

    func testEnableDisableAndWindowViewer() async throws {
        let (socket, transport, channel) = try await setupChannel()
        let model = ModelMonitorModel()
        let app = ZoeAppModel(defaults: UserDefaults(suiteName: UUID().uuidString)!)
        app.setModelMonitorEnabled(true)
        await model.follow(app.modelMonitorEnabled ? channel : nil)
        let id = try await subscriptionID(socket)
        await sendEvent(socket, id: id, sequence: 1, model: model)
        do {
            let viewer = ModelMonitorView(model: model, appModel: app)
            _ = viewer.body
        }
        await model.follow(channel)
        let sentCount = await socket.sent.count
        XCTAssertEqual(sentCount, 1)
        XCTAssertEqual(model.visibleEntries.count, 1)
        app.setModelMonitorEnabled(false)
        await model.follow(app.modelMonitorEnabled ? channel : nil)
        try await awaitFixture(socket, .sent(2))
        let sent = await socket.sent
        let frame = try JSONDecoder().decode(JSONValue.self, from: sent[1])
        XCTAssertEqual(frame[mcp: "type"], .string("unsubscribe"))
        XCTAssertTrue(model.visibleEntries.isEmpty)
        await transport.shutdown()
    }

    func testChannelReplacementAndDisconnectClearAndFollow() async throws {
        let (first, firstTransport, firstChannel) = try await setupChannel()
        let (second, secondTransport, secondChannel) = try await setupChannel()
        let model = ModelMonitorModel()
        await model.follow(firstChannel)
        let firstID = try await subscriptionID(first)
        await sendEvent(first, id: firstID, sequence: 1, model: model)
        await model.follow(secondChannel)
        XCTAssertTrue(model.visibleEntries.isEmpty)
        try await awaitFixture(first, .sent(2))
        let secondID = try await subscriptionID(second)
        await sendEvent(second, id: secondID, sequence: 1, model: model)
        await model.follow(nil)
        XCTAssertTrue(model.visibleEntries.isEmpty)
        try await awaitFixture(second, .sent(2))
        await firstTransport.shutdown()
        await secondTransport.shutdown()
    }

    func testEvictionWhileNoWindowExists() async throws {
        let (socket, transport, channel) = try await setupChannel()
        let model = ModelMonitorModel(feed: ModelMonitorFeed(limit: 4))
        await model.follow(channel)
        let id = try await subscriptionID(socket)
        await sendEvent(socket, id: id, sequence: 1, model: model)
        let received = expectation(description: "second event")
        let subscription = model.$visibleEntries.dropFirst().filter { entries in
            entries.contains { if case let .event(event) = $0.kind { return event.callID == "c2" }; return false }
        }.first().sink { _ in received.fulfill() }
        await socket.push(Data(#"{"channel":"model_monitor","type":"event","subscription_id":"\#(id)","sequence":2,"event":{"component":"worker","time":"2026-11-18T10:00:00Z","call_id":"c2","type":"request","payload":"b","truncated":false}}"#.utf8))
        await fulfillment(of: [received], timeout: 5)
        subscription.cancel()
        XCTAssertEqual(model.visibleEntries.count, 1)
        guard case let .event(event) = model.visibleEntries[0].kind else { return XCTFail("missing event") }
        XCTAssertEqual(event.callID, "c2")
        await model.follow(nil)
        await transport.shutdown()
    }
}
#endif

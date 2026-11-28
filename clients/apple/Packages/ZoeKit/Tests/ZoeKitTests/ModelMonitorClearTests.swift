import Foundation
import XCTest
@testable import ZoeKit

final class ModelMonitorClearTests: XCTestCase {
    private func request(_ id: Int, messages: [ModelMonitorMessage], delta: ModelMonitorRequestDelta? = nil) -> ModelMonitorEntry {
        ModelMonitorEntry(id: id, kind: .event(ModelMonitorEvent(
            component: "worker", callID: "call-\(id)", time: nil, kind: .request, payload: .string("p\(id)"), truncated: false,
            conversationID: "conv-1", requestMessages: messages, sequence: Int64(id), requestDelta: delta)))
    }

    private func msg(_ role: String, _ text: String) -> ModelMonitorMessage {
        ModelMonitorMessage(role: role, text: text)
    }

    func testClearEmptiesFeedAndDropCount() {
        var feed = ModelMonitorFeed(capacity: 2)
        for id in 1...3 {
            feed.append(request(id, messages: [msg("user", "\(id)")]))
        }
        XCTAssertEqual(feed.droppedCount(component: nil), 1)
        feed.clear()
        XCTAssertTrue(feed.visibleEntries(component: nil).isEmpty)
        XCTAssertEqual(feed.droppedCount(component: nil), 0)
    }

    func testClearEndsServerBaselineAndLaterEventsStillArrive() {
        var feed = ModelMonitorFeed()
        feed.append(request(1, messages: [msg("system", "s"), msg("user", "a")]))
        feed.clear()
        feed.append(request(2, messages: [msg("system", "s"), msg("user", "a"), msg("user", "b")],
                            delta: ModelMonitorRequestDelta(baseSequence: 1, skip: 2, kind: .messages)))
        let entries = feed.visibleEntries(component: nil)
        XCTAssertEqual(entries.map(\.id), [2])
        guard case let .event(event)? = entries.first?.kind else {
            return XCTFail("expected the post-clear event to arrive")
        }
        XCTAssertNil(event.appendedMessages)
    }
}

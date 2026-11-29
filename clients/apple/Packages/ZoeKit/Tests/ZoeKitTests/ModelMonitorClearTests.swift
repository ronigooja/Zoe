import Foundation
import XCTest
@testable import ZoeKit

final class ModelMonitorClearTests: XCTestCase {
    private func request(_ id: Int) -> ModelMonitorEntry {
        ModelMonitorEntry(id: id, kind: .event(ModelMonitorEvent(
            component: "worker", callID: "call-\(id)", time: nil, kind: .request, payload: .string("p\(id)"), truncated: false,
            conversationID: "conv-1")))
    }

    func testClearEmptiesFeedAndDropCount() {
        var feed = ModelMonitorFeed(capacity: 2)
        for id in 1...3 {
            feed.append(request(id))
        }
        XCTAssertEqual(feed.droppedCount(component: nil), 1)
        feed.clear()
        XCTAssertTrue(feed.visibleEntries(component: nil).isEmpty)
        XCTAssertEqual(feed.droppedCount(component: nil), 0)
    }

    func testClearKeepsLaterEventsAndTheirPayloadsAsReceived() {
        var feed = ModelMonitorFeed()
        feed.append(request(1))
        feed.clear()
        feed.append(request(2))
        feed.append(request(3))
        let entries = feed.visibleEntries(component: nil)
        XCTAssertEqual(entries.map(\.id), [2, 3])
        guard case let .event(event)? = entries.last?.kind else {
            return XCTFail("expected the post-clear event to arrive")
        }
        XCTAssertEqual(event.payload, .string("p3"))
    }
}

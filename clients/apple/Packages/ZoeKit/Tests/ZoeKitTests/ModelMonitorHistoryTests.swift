import Foundation
import XCTest
@testable import ZoeKit

final class ModelMonitorHistoryTests: XCTestCase {
    private func entry(_ id: Int, _ component: String, _ text: String) -> ModelMonitorEntry {
        ModelMonitorEntry(id: id, kind: .event(ModelMonitorEvent(component: component, callID: "\(id)", time: nil,
            kind: .request, payload: .string(text), truncated: false)))
    }

    func testGlobalEvictionAccountingAndSnapshot() throws {
        var feed = ModelMonitorFeed(limit: 8)
        feed.append(entry(1, "worker", "a"))
        feed.append(ModelMonitorEntry(id: 2, kind: .gap()))
        feed.append(entry(3, "opencode_context", "b"))
        XCTAssertEqual(feed.retainedPayloadBytes, 6)
        feed.append(entry(4, "worker", "c"))
        XCTAssertEqual(feed.retainedPayloadBytes, 6)
        XCTAssertEqual(feed.visibleEntries(component: "worker").map(\.id), [2, 4])
        XCTAssertEqual(feed.visibleEntries(component: "opencode_context").map(\.id), [2, 3])
        let snapshot = try XCTUnwrap(JSONSerialization.jsonObject(with: feed.localSnapshot()) as? [String: Any])
        let records = try XCTUnwrap(snapshot["entries"] as? [[String: Any]])
        XCTAssertEqual(records.compactMap { $0["id"] as? Int }, [2, 3, 4])
        feed.append(entry(5, "opencode_context", "long"))
        XCTAssertEqual(feed.retainedPayloadBytes, 6)
        XCTAssertEqual(feed.visibleEntries(component: "worker").map(\.id), [])
        XCTAssertEqual(feed.visibleEntries(component: "opencode_context").map(\.id), [5])
        feed.clear()
        XCTAssertEqual(feed.retainedPayloadBytes, 0)
        XCTAssertTrue(feed.visibleEntries(component: "opencode_context").isEmpty)
    }

    func testOversizedEntryEvictsItself() {
        var feed = ModelMonitorFeed(limit: 4)
        feed.append(entry(1, "worker", "a"))
        feed.append(entry(2, "opencode_context", "large"))
        XCTAssertEqual(feed.retainedPayloadBytes, 0)
        XCTAssertTrue(feed.visibleEntries(component: "worker").isEmpty)
        XCTAssertTrue(feed.visibleEntries(component: "opencode_context").isEmpty)
    }

    func testWirePayloadByteLength() {
        let payload = #"{ "text": "é\\\"x", "attachments": [{"data":"aGk="}] }"#
        let frame = #"{"other":{"payload":false},"event":{"payload": "# + payload + #", "type":"request"}}"#
        XCTAssertEqual(ModelMonitorPayloadBytes.count(Data(frame.utf8)), payload.utf8.count)
        XCTAssertNil(ModelMonitorPayloadBytes.count(Data(#"{"event":{}}"#.utf8)))
        XCTAssertEqual(ModelMonitorPayloadBytes.count(Data(#"{"event":{"payload":null}}"#.utf8)), 4)
    }
}

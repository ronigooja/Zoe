import Foundation
import XCTest
@testable import ZoeKit

final class ModelMonitorLocalSnapshotTests: XCTestCase {
    func testLocalSnapshotIncludesOriginalPayloadAcrossTabsInArrivalOrder() throws {
        var feed = ModelMonitorFeed()
        let raw = "user:\n{\"nested\":[1,2]}\n" + String(repeating: "x", count: 750)
        for (id, component) in [(1, "worker"), (3, "opencode_context")] {
            feed.append(ModelMonitorEntry(id: id, kind: .event(ModelMonitorEvent(
                component: component, callID: "fixture-\(id)", time: nil, kind: .request,
                payload: .object(["text": .string(raw)]), truncated: id == 3))))
            if id == 1 { feed.append(ModelMonitorEntry(id: 2, kind: .gap)) }
        }
        let result = try XCTUnwrap(JSONSerialization.jsonObject(with: feed.localSnapshot()) as? [String: Any])
        let entries = try XCTUnwrap(result["entries"] as? [[String: Any]])
        XCTAssertEqual(entries.compactMap { $0["id"] as? Int }, [1, 2, 3])
        XCTAssertEqual(entries.compactMap { $0["type"] as? String }, ["request", "gap", "request"])
        XCTAssertEqual(entries.compactMap { ($0["payload"] as? [String: String])?["text"] }, [raw, raw])
        XCTAssertEqual(entries.last?["truncated"] as? Bool, true)
        let selected = try XCTUnwrap(JSONSerialization.jsonObject(with: feed.localSnapshot(component: "opencode_context")) as? [String: Any])
        XCTAssertEqual((selected["entries"] as? [[String: Any]])?.compactMap { $0["id"] as? Int }, [2, 3])
        let worker = try XCTUnwrap(JSONSerialization.jsonObject(with: feed.localSnapshot(component: "worker")) as? [String: Any])
        XCTAssertEqual((worker["entries"] as? [[String: Any]])?.compactMap { $0["id"] as? Int }, [1, 2])

        feed.clear()
        let cleared = try XCTUnwrap(JSONSerialization.jsonObject(with: feed.localSnapshot()) as? [String: Any])
        XCTAssertEqual((cleared["entries"] as? [Any])?.count, 0)
        XCTAssertEqual(cleared["dropped_shared"] as? Int, 0)
        XCTAssertEqual(cleared["dropped_opencode"] as? Int, 0)
    }
}

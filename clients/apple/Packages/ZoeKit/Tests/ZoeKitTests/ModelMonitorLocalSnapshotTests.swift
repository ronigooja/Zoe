import Foundation
import XCTest
@testable import ZoeKit

final class ModelMonitorLocalSnapshotTests: XCTestCase {
    func testIncompleteReasonsSnapshotParity() throws {
        let reasons = ["opaque_reasoning", "future_reason"]
        let event = ModelMonitorEvent(component: "opencode_context", callID: "fixture", time: nil, kind: .request, payload: nil, truncated: false, incomplete: true, contextSources: [], incompleteReasons: reasons)
        var feed = ModelMonitorFeed()
        feed.append(ModelMonitorEntry(id: 1, kind: .event(event)))
        let snapshot = try XCTUnwrap(JSONSerialization.jsonObject(with: feed.localSnapshot()) as? [String: Any])
        let entry = try XCTUnwrap((snapshot["entries"] as? [[String: Any]])?.first)
        XCTAssertEqual(entry["incomplete_reasons"] as? [String], reasons)
    }
    func testUsageDisplayCopyAndSnapshotParity() throws {
        let json = Data(#"{"text":"ok","usage":{"input_tokens":12,"details":{"cached_tokens":3},"unknown":null}}"#.utf8)
        let payload = try JSONDecoder().decode(JSONValue.self, from: json)
        let event = ModelMonitorEvent(component: "opencode_context", callID: "fixture", time: nil, kind: .response, payload: payload, truncated: false)
        XCTAssertTrue(try XCTUnwrap(event.usageText).contains("input_tokens: 12"))
        XCTAssertTrue(try XCTUnwrap(event.usageText).contains("cached_tokens: 3"))
        XCTAssertEqual(try JSONDecoder().decode(JSONValue.self, from: Data(try XCTUnwrap(event.formattedPayload).utf8)), payload)
        var feed = ModelMonitorFeed()
        feed.append(ModelMonitorEntry(id: 1, kind: .event(event)))
        let snapshot = try XCTUnwrap(JSONSerialization.jsonObject(with: feed.localSnapshot()) as? [String: Any])
        let entry = try XCTUnwrap((snapshot["entries"] as? [[String: Any]])?.first)
        let encoded = try JSONSerialization.data(withJSONObject: try XCTUnwrap(entry["payload"]))
        XCTAssertEqual(try JSONDecoder().decode(JSONValue.self, from: encoded), payload)
        let absent = ModelMonitorEvent(component: "register", callID: "fixture", time: nil, kind: .response, payload: .object([:]), truncated: false)
        XCTAssertNil(absent.usageText)
    }
    func testLocalSnapshotRetainsAttachmentPayload() throws {
        var feed = ModelMonitorFeed()
        let payload: JSONValue = .object(["text": .string("[Image attachment]"), "attachments": .array([.object([
            "kind": .string("image"), "start": .integer(0), "end": .integer(18), "data": .string("aGk=")
        ])])])
        feed.append(ModelMonitorEntry(id: 1, kind: .event(ModelMonitorEvent(component: "opencode_context", callID: "fixture", time: nil, kind: .request, payload: payload, truncated: false))))
        let result = try XCTUnwrap(JSONSerialization.jsonObject(with: feed.localSnapshot()) as? [String: Any])
        let entry = try XCTUnwrap((result["entries"] as? [[String: Any]])?.first)
        let snapshot = try XCTUnwrap(entry["payload"] as? [String: Any])
        let attachments = try XCTUnwrap(snapshot["attachments"] as? [[String: Any]])
        XCTAssertEqual(attachments.first?["data"] as? String, "aGk=")
        XCTAssertEqual(snapshot["text"] as? String, "[Image attachment]")
    }

    func testLocalSnapshotIncludesOriginalPayloadAcrossTabsInArrivalOrder() throws {
        var feed = ModelMonitorFeed()
        let raw = "user:\n{\"nested\":[1,2]}\n" + String(repeating: "x", count: 750)
        for (id, component) in [(1, "worker"), (3, "opencode_context")] {
            feed.append(ModelMonitorEntry(id: id, kind: .event(ModelMonitorEvent(
                component: component, callID: "fixture-\(id)", time: nil, kind: .request,
                payload: .object(["text": .string(raw)]), truncated: id == 3))))
            if id == 1 { feed.append(ModelMonitorEntry(id: 2, kind: .gap())) }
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

    func testLocalSnapshotKeepsGapScopeAndReasonAndMergesOnlyIdenticalNeighbours() throws {
        var feed = ModelMonitorFeed()
        feed.append(ModelMonitorEntry(id: 1, kind: .gap(component: "worker", reason: "queue_overflow")))
        feed.append(ModelMonitorEntry(id: 2, kind: .gap(component: "worker", reason: "queue_overflow")))
        feed.append(ModelMonitorEntry(id: 3, kind: .gap(component: "worker", reason: nil)))
        feed.append(ModelMonitorEntry(id: 4, kind: .gap()))
        feed.append(ModelMonitorEntry(id: 5, kind: .gap(component: "opencode_context", reason: "queue_overflow")))

        func records(_ data: Data) throws -> [[String: Any]] {
            let object = try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [String: Any])
            return try XCTUnwrap(object["entries"] as? [[String: Any]])
        }

        let all = try records(feed.localSnapshot())
        XCTAssertEqual(all.compactMap { $0["id"] as? Int }, [1, 3, 4, 5])
        XCTAssertEqual(all[0]["component"] as? String, "worker")
        XCTAssertEqual(all[0]["reason"] as? String, "queue_overflow")
        XCTAssertEqual(all[1]["component"] as? String, "worker")
        XCTAssertNil(all[1]["reason"])
        XCTAssertNil(all[2]["component"])
        XCTAssertNil(all[2]["reason"])

        let worker = try records(feed.localSnapshot(component: "worker"))
        XCTAssertEqual(worker.compactMap { $0["id"] as? Int }, [1, 3, 4])

        let opencode = try records(feed.localSnapshot(component: "opencode_context"))
        XCTAssertEqual(opencode.compactMap { $0["id"] as? Int }, [4, 5])
    }
}

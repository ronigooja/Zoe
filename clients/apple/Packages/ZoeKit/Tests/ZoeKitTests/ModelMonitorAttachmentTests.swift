import Foundation
import XCTest
@testable import ZoeKit

final class ModelMonitorAttachmentTests: XCTestCase {
    func testUTF8OffsetsAndPayloadRetention() throws {
        let text = "你好\n\n[Image attachment]\n\nend"
        let start = "你好\n\n".utf8.count
        let attachment: JSONValue = .object([
            "kind": .string("image"), "start": .integer(Int64(start)),
            "end": .integer(Int64(start + "[Image attachment]".utf8.count)), "data": .string("aGk=")
        ])
        let payload: JSONValue = .object(["text": .string(text), "attachments": .array([attachment])])
        for fresh in [true, false] {
            let event = ModelMonitorEvent(component: "opencode_context", callID: "a", time: nil, kind: .request,
                                          payload: payload, truncated: false, conversationStart: fresh)
            XCTAssertEqual(event.attachments.first?.data, Data("hi".utf8))
            XCTAssertEqual(event.attachmentParts(in: text, offset: 0).count, 3)
            XCTAssertEqual(event.payload, payload)
            XCTAssertTrue(try XCTUnwrap(event.formattedPayload).contains("aGk="))
        }
    }

    func testInvalidAttachmentLeavesPlaceholderLiteral() {
        let text = "[Image attachment]"
        let payload: JSONValue = .object(["text": .string(text), "attachments": .array([.object([
            "kind": .string("image"), "start": .integer(0), "end": .integer(Int64(text.utf8.count)), "data": .string("aGk")
        ])])])
        let event = ModelMonitorEvent(component: "opencode_context", callID: "a", time: nil, kind: .request, payload: payload, truncated: false)
        XCTAssertTrue(event.attachments.isEmpty)
        XCTAssertEqual(event.attachmentParts(in: text, offset: 0), [.text(text)])
    }

    func testSectionRangesDistinguishIdenticalTextAndSupplementKeepsFields() throws {
        let text = "user:\n[Image attachment]\n\n[Image attachment]"
        let first = "user:\n".utf8.count
        let second = "user:\n[Image attachment]\n\n".utf8.count
        let size = "[Image attachment]".utf8.count
        let payload: JSONValue = .object(["text": .string(text), "options": .object(["temperature": .number(0.5)]),
            "tools": .array([.object(["name": .string("read")])]), "extra": .string("kept"),
            "attachments": .array([.object(["kind": .string("image"), "start": .integer(Int64(second)),
                                             "end": .integer(Int64(second + size)), "reference": .string("file-123")])])])
        let event = ModelMonitorEvent(component: "opencode_context", callID: "a", time: nil, kind: .request,
            payload: payload, truncated: false, conversationStart: true, requestSpans: [
                 .init(role: "user", start: first, end: first + size, complete: true)])
        let sections = try XCTUnwrap(event.requestSections(embeddedJSON: false))
        XCTAssertEqual(sections[0].textRange, first..<(first + size))
        XCTAssertEqual(sections[1].textRange, (first + size)..<(second + size))
        XCTAssertEqual(event.attachmentParts(in: first..<(first + size)), [.text("[Image attachment]")])
        XCTAssertEqual(event.attachmentParts(in: second..<(second + size)).count, 1)
        XCTAssertTrue(event.attachmentSupplement.contains("temperature"))
        XCTAssertTrue(event.attachmentSupplement.contains("read"))
        XCTAssertTrue(event.attachmentSupplement.contains("kept"))
    }

    func testUnsafeReferenceIsNotRendered() {
        let text = "[File attachment]"
        let payload: JSONValue = .object(["text": .string(text), "attachments": .array([.object([
            "kind": .string("file"), "start": .integer(0), "end": .integer(Int64(text.utf8.count)),
            "reference": .string("https://user:secret@example.com/file?token=secret")
        ])])])
        let event = ModelMonitorEvent(component: "opencode_context", callID: "a", time: nil, kind: .request, payload: payload, truncated: false)
        XCTAssertTrue(event.attachments.isEmpty)
    }
}

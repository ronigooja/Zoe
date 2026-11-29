import Foundation
import XCTest
@testable import ZoeKit

final class ModelMonitorRequestSectionTests: XCTestCase {
    private enum Part {
        case literal(String)
        case block(role: String, content: String, complete: Bool)
    }

    private let tools = JSONValue.array([.object(["name": .string("read")])])
    private let options = JSONValue.object(["max_tokens": .integer(512)])

    private func compose(_ parts: [Part]) -> (text: String, spans: [ModelMonitorSpan]) {
        var text = ""
        var spans: [ModelMonitorSpan] = []
        for part in parts {
            switch part {
            case let .literal(value):
                text += value
            case let .block(role, content, complete):
                let label = role == "tool_call" ? "Tool call" : role == "tool_result" ? "Tool result" : role
                text += label + ":\n"
                let start = text.utf8.count
                text += content
                spans.append(ModelMonitorSpan(role: role, start: start, end: text.utf8.count, complete: complete))
            }
        }
        return (text, spans)
    }

    private func request(_ text: String, spans: [ModelMonitorSpan]?, truncated: Bool = false, extra: [String: JSONValue] = [:],
                         component: String = "opencode_context", kind: ModelMonitorEventKind = .request,
                         conversationStart: Bool = true) -> ModelMonitorEvent {
        var payload = extra
        payload["text"] = .string(text)
        return ModelMonitorEvent(component: component, callID: "sections", time: nil, kind: kind, payload: .object(payload),
                                 truncated: truncated, conversationID: "conv", conversationStart: conversationStart, requestSpans: spans)
    }

    func testVerifiedBlocksBecomeSectionsAndGapsStayLiteral() throws {
        let built = compose([
            .literal("lead\n\n"),
            .block(role: "user", content: "hi", complete: true),
            .literal("\n\n"),
            .block(role: "assistant", content: "ok", complete: true),
            .literal("\n\ntail"),
        ])
        let sections = try XCTUnwrap(request(built.text, spans: built.spans).requestSections(embeddedJSON: false))
        XCTAssertEqual(sections.map(\.id), [0, 1, 2, 3])
        XCTAssertEqual(sections.map(\.kind), [
            .unindexed,
            .message(role: "user", complete: true),
            .message(role: "assistant", complete: true),
            .unindexed,
        ])
        XCTAssertEqual(sections.map(\.body), ["lead\n\n", "hi", "ok", "\n\ntail"])
        XCTAssertEqual(sections.map(\.title), ["", "user", "assistant", ""])
    }

    func testIncompleteFinalBlockStaysRaw() throws {
        let built = compose([
            .block(role: "user", content: "hi", complete: true),
            .literal("\n\n"),
            .block(role: "assistant", content: "pa", complete: false),
        ])
        let sections = try XCTUnwrap(request(built.text, spans: built.spans, truncated: true).requestSections(embeddedJSON: true))
        XCTAssertEqual(sections.map(\.kind), [.message(role: "user", complete: true), .message(role: "assistant", complete: false)])
        XCTAssertEqual(sections.map(\.body), ["hi", "pa"])
    }

    func testUnindexedTextWithoutSpansIsOneLiteralSection() throws {
        let text = "tool_result:\n{\"partial\":["
        let sections = try XCTUnwrap(request(text, spans: nil, truncated: true).requestSections(embeddedJSON: true))
        XCTAssertEqual(sections.count, 1)
        XCTAssertEqual(sections.first?.kind, .unindexed)
        XCTAssertEqual(sections.first?.body, text)
    }

    func testCompleteToolBlockDecodesOnlyItsOwnJSON() throws {
        let built = compose([.block(role: "tool_call", content: "read\n{\"path\":\"/a\"}", complete: true)])
        let embedded = try XCTUnwrap(request(built.text, spans: built.spans).requestSections(embeddedJSON: true))
        XCTAssertEqual(embedded.first?.title, "Tool call")
        XCTAssertEqual(embedded.first?.body, "read\npath: /a")
        let literal = try XCTUnwrap(request(built.text, spans: built.spans).requestSections(embeddedJSON: false))
        XCTAssertEqual(literal.first?.body, "read\n{\"path\":\"/a\"}")
    }

    func testStructureFieldsFollowTextAndModelIsExcluded() throws {
        let built = compose([.block(role: "user", content: "hi", complete: true)])
        let event = request(built.text, spans: built.spans, extra: [
            "model": .string("gpt-fixture"), "options": options, "tools": tools, "extra": .string("x"),
        ])
        let sections = try XCTUnwrap(event.requestSections(embeddedJSON: false))
        XCTAssertEqual(sections.map(\.title), ["user", "extra", "options", "tools"])
        XCTAssertEqual(sections.map(\.body), ["hi", "x", "max_tokens: 512", "- name: read"])
        XCTAssertEqual(sections.last?.kind, .field(key: "tools"))
        XCTAssertFalse(sections.contains { $0.body.contains("gpt-fixture") })
    }

    func testEmptyTextIsOmittedAndStructureRemains() throws {
        let sections = try XCTUnwrap(request("", spans: nil, extra: ["tools": tools]).requestSections(embeddedJSON: false))
        XCTAssertEqual(sections.map(\.title), ["tools"])
    }

    func testRequestWithoutTextOrStructureHasNoSections() {
        XCTAssertNil(request("", spans: nil).requestSections(embeddedJSON: false))
    }

    func testOtherComponentsAndResponsesHaveNoSections() {
        XCTAssertNil(request("user:\nhi", spans: nil, component: "worker").requestSections(embeddedJSON: false))
        XCTAssertNil(request("user:\nhi", spans: nil, kind: .response).requestSections(embeddedJSON: false))
    }

    func testUnverifiedStartUsesRegularPreview() {
        let event = request("user:\nhi", spans: nil, conversationStart: false)
        XCTAssertFalse(event.hasInitialContext)
        XCTAssertNil(event.requestSections(embeddedJSON: false))
        XCTAssertTrue(event.readableText(embeddedJSON: false).contains("hi"))
    }

    func testInitialContextGroupsVerifiedInstructionsAndNamesToolDefinitions() throws {
        let built = compose([
            .block(role: "system", content: "你好", complete: true),
            .literal("\n\n"),
            .block(role: "developer", content: "developer text", complete: true),
            .literal("\n\n"),
            .block(role: "user", content: "request", complete: true),
        ])
        let event = request(built.text, spans: built.spans, extra: ["tools": .array([
            .object(["type": .string("function"), "function": .object(["name": .string("code_mode")])]),
            .object(["type": .string("mcp"), "server_label": .string("remote")]),
        ])])
        XCTAssertTrue(event.hasInitialContext)
        let sections = try XCTUnwrap(event.requestSections(embeddedJSON: true))
        XCTAssertEqual(sections.map(\.title), ["instructions", "user", "tools"])
        XCTAssertEqual(sections[0].children.map(\.title), ["system", "developer"])
        XCTAssertEqual(sections[0].children[0].byteCount, 6)
        XCTAssertEqual(sections[2].children.map(\.title), ["code_mode", "remote"])
        XCTAssertTrue(sections[2].children[0].body.contains("code_mode"))
        XCTAssertEqual(sections[1].body, "request")
    }

    func testUnverifiedInstructionsAreNotAssignedASource() throws {
        let text = "system:\nnot an indexed instruction"
        let sections = try XCTUnwrap(request(text, spans: nil).requestSections(embeddedJSON: true))
        XCTAssertEqual(sections.map(\.kind), [.unindexed])
        XCTAssertEqual(sections.map(\.body), [text])
    }
}

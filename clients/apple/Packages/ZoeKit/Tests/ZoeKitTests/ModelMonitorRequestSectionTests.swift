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
                         conversationStart: Bool = true, contextSources: [ModelMonitorContextSource] = []) -> ModelMonitorEvent {
        var payload = extra
        payload["text"] = .string(text)
        return ModelMonitorEvent(component: component, callID: "sections", time: nil, kind: kind, payload: .object(payload),
                                 truncated: truncated, conversationID: "conv", conversationStart: conversationStart, requestSpans: spans,
                                 contextSources: contextSources)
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
        XCTAssertEqual(sections.map(\.title), ["user", "extra", "tools"])
        XCTAssertEqual(sections.map(\.body), ["hi", "x", "- name: read"])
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

    func testOptionsOnlyDoesNotFallBackToPreview() throws {
        let event = request("", spans: nil, extra: ["options": options])
        XCTAssertTrue(event.hasInitialContext)
        XCTAssertEqual(try XCTUnwrap(event.requestSections(embeddedJSON: false)), [])
        XCTAssertTrue(event.readableText(embeddedJSON: false).contains("max_tokens"))
    }

    func testLegacyFunctionsAndModernToolsRemainSeparate() throws {
        let definitions: JSONValue = .array([.object(["name": .string("read")]), .object(["name": .string("read")])])
        let event = request("", spans: nil, extra: ["tools": tools, "options": .object([
            "functions": definitions, "max_tokens": .integer(512),
        ])])
        let sections = try XCTUnwrap(event.requestSections(embeddedJSON: false))
        XCTAssertEqual(sections.map(\.title), ["tools"])
        XCTAssertEqual(sections[0].children.map(\.title), ["tools", "functions"])
        XCTAssertEqual(sections[0].children[0].children.map(\.title), ["read"])
        XCTAssertEqual(sections[0].children[1].children.map(\.title), ["read", "read"])
        XCTAssertEqual(sections[0].children[1].children.map(\.id), [0, 1])
        XCTAssertEqual(sections[0].toolDefinitionCount, 3)
        XCTAssertFalse(sections[0].body.contains("max_tokens"))
    }

    func testLegacyFunctionsOnlyAreNamedUnderTools() throws {
        let event = request("", spans: nil, extra: ["options": .object(["functions": tools])])
        let sections = try XCTUnwrap(event.requestSections(embeddedJSON: false))
        XCTAssertEqual(sections.map(\.title), ["tools"])
        XCTAssertEqual(sections[0].children.map(\.title), ["read"])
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
            .block(role: "system", content: "你好\n\ndeveloper text", complete: true),
            .literal("\n\n"),
            .block(role: "developer", content: "wire only", complete: true),
            .literal("\n\n"),
            .block(role: "user", content: "request", complete: true),
        ])
        let start = built.spans[0].start
        let end = built.spans[0].end
        let event = request(built.text, spans: built.spans, extra: ["tools": .array([
            .object(["type": .string("function"), "function": .object(["name": .string("code_mode")])]),
            .object(["type": .string("mcp"), "server_label": .string("remote")]),
        ])], contextSources: [.init(start: start, end: end, source: "instructions", items: [
            .init(start: start, end: start + 6, key: "core/codemode"),
            .init(start: start + 8, end: end, key: "api/fixture"),
        ])])
        XCTAssertTrue(event.hasInitialContext)
        let sections = try XCTUnwrap(event.requestSections(embeddedJSON: true))
        XCTAssertEqual(sections.map(\.title), ["instructions", "outbound system", "user", "tools"])
        XCTAssertEqual(sections[0].children.map(\.title), ["core/codemode", "api/fixture"])
        XCTAssertEqual(sections[0].children[0].byteCount, 6)
        XCTAssertEqual(sections[3].children.map(\.title), ["code_mode", "remote"])
        XCTAssertTrue(sections[3].children[0].body.contains("code_mode"))
        XCTAssertEqual(sections[1].body, "wire only")
        XCTAssertEqual(sections[2].body, "request")
    }

    func testBadInstructionBoundariesKeepWholeBlockLiteral() throws {
        let built = compose([.block(role: "system", content: "你好", complete: true)])
        let span = built.spans[0]
        let event = request(built.text, spans: built.spans, contextSources: [
            .init(start: span.start, end: span.end, source: "instructions", items: [
                .init(start: span.start, end: span.start + 1, key: "core/codemode"),
            ]),
        ])
        let sections = try XCTUnwrap(event.requestSections(embeddedJSON: true))
        XCTAssertEqual(sections[0].title, "instructions")
        XCTAssertTrue(sections[0].children.isEmpty)
        XCTAssertEqual(sections[0].body, "你好")
    }

    func testMergedSystemSpanShowsVerifiedSourcesAndWireOnlyRemainder() throws {
        let built = compose([.block(role: "system", content: "base\n\nextra\n\nidentity", complete: true)])
        let start = built.spans[0].start
        let event = request(built.text, spans: built.spans, contextSources: [
            .init(start: start, end: start + 4, source: "prompts/fixture.md", items: nil),
            .init(start: start + 13, end: built.spans[0].end, source: "model identity", items: nil),
        ])
        let sections = try XCTUnwrap(event.requestSections(embeddedJSON: false))
        XCTAssertEqual(sections.map(\.title), ["prompts/fixture.md", "outbound system", "model identity"])
        XCTAssertEqual(sections.map(\.body), ["base", "\n\nextra\n\n", "identity"])
    }

    func testFullyMatchedInitialSystemDoesNotShowOutboundSystem() throws {
        let built = compose([.block(role: "system", content: "base\nidentity\nplugin", complete: true)])
        let span = built.spans[0]
        let event = request(built.text, spans: built.spans, contextSources: [
            .init(start: span.start, end: span.start + 4, source: "built-in default", items: nil),
            .init(start: span.start + 5, end: span.start + 13, source: "model identity", items: nil),
            .init(start: span.start + 14, end: span.end, source: "plugin", items: nil),
        ])
        let sections = try XCTUnwrap(event.requestSections(embeddedJSON: false))
        XCTAssertEqual(sections.map(\.title), ["built-in default", "model identity", "plugin"])
        XCTAssertEqual(sections.map(\.body), ["base", "identity", "plugin"])
    }

    func testUnverifiedInstructionsAreNotAssignedASource() throws {
        let text = "system:\nnot an indexed instruction"
        let sections = try XCTUnwrap(request(text, spans: nil).requestSections(embeddedJSON: true))
        XCTAssertEqual(sections.map(\.kind), [.unindexed])
        XCTAssertEqual(sections.map(\.body), [text])
    }
}

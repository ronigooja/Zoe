import Foundation
import XCTest
@testable import ZoeKit

final class ModelMonitorRequestMetadataTests: XCTestCase {
    private let tools = JSONValue.array([.object(["name": .string("read")])])
    private let options = JSONValue.object(["max_tokens": .integer(512)])

    private func request(component: String = "opencode_context", kind: ModelMonitorEventKind = .request, payload: [String: JSONValue],
                         truncated: Bool = false, spans: [ModelMonitorSpan]? = nil) -> ModelMonitorEvent {
        ModelMonitorEvent(component: component, callID: "meta", time: nil, kind: kind, payload: .object(payload), truncated: truncated,
                          conversationID: "conv", requestSpans: spans)
    }

    private func effort(_ options: [String: JSONValue]) -> String? {
        request(payload: ["options": .object(options)]).reasoningEffort
    }

    func testModelAndStringThinkingLevelAreExposed() {
        let event = request(payload: ["model": .string("gpt-fixture"), "options": .object(["thinking_level": .string("high")])])
        XCTAssertEqual(event.model, "gpt-fixture")
        XCTAssertEqual(event.reasoningEffort, "high")
    }

    func testCamelCaseThinkingLevelIsExposed() {
        XCTAssertEqual(effort(["thinkingLevel": .string("low")]), "low")
    }

    func testGenerationConfigThinkingLevelIsExposedInBothSpellings() {
        XCTAssertEqual(effort(["generation_config": .object(["thinkingConfig": .object(["thinkingLevel": .string("medium")])])]), "medium")
        XCTAssertEqual(effort(["generationConfig": .object(["thinkingConfig": .object(["thinkingLevel": .string("minimal")])])]), "minimal")
    }

    func testReasoningEffortIsExposedFromBothForms() {
        XCTAssertEqual(effort(["reasoning_effort": .string("minimal")]), "minimal")
        XCTAssertEqual(effort(["reasoning": .object(["effort": .string("high")])]), "high")
    }

    func testOutputConfigEffortIsExposedInBothSpellings() {
        XCTAssertEqual(effort(["output_config": .object(["effort": .string("high")])]), "high")
        XCTAssertEqual(effort(["outputConfig": .object(["effort": .string("low")])]), "low")
    }

    func testNumericBudgetAndEnabledFlagAreNotEffort() {
        XCTAssertNil(effort([
            "thinking_budget": .integer(2048),
            "generation_config": .object(["thinkingConfig": .object(["thinkingBudget": .integer(1024), "enabled": .bool(true)])]),
            "thinkingConfig": .object(["enabled": .bool(true), "budget": .integer(1024)]),
        ]))
    }

    func testNonStringThinkingLevelIsIgnored() {
        XCTAssertNil(effort(["thinking_level": .integer(3)]))
    }

    func testEmptyOrAbsentEffortIsNil() {
        XCTAssertNil(effort([:]))
        XCTAssertNil(effort(["thinking_level": .string("")]))
        XCTAssertNil(request(payload: ["text": .string("hi")]).reasoningEffort)
    }

    func testMetadataIsLimitedToOpenCodeRequests() {
        let payload: [String: JSONValue] = ["model": .string("gpt-fixture"), "options": .object(["thinking_level": .string("high")])]
        let worker = request(component: "worker", payload: payload)
        let response = request(kind: .response, payload: payload)
        XCTAssertNil(worker.model)
        XCTAssertNil(worker.reasoningEffort)
        XCTAssertNil(response.model)
        XCTAssertNil(response.reasoningEffort)
    }

    func testStructureAndSpannedTextRenderWithoutRepeatingModel() {
        let event = request(payload: ["text": .string("user:\nhi"), "model": .string("gpt-fixture"), "tools": tools, "options": options],
                            spans: [ModelMonitorSpan(role: "user", start: 6, end: 8, complete: true)])
        XCTAssertEqual(event.readableText(embeddedJSON: false), "user:\nhi\n\noptions:\n  max_tokens: 512\ntools:\n  - name: read")
        XCTAssertFalse(event.readableText(embeddedJSON: false).contains("gpt-fixture"))
    }

    func testUnindexedLiteralRequestKeepsTextAndStructureWithoutModel() {
        let event = request(payload: ["text": .string("raw tail"), "model": .string("gpt-fixture"), "tools": tools, "options": options],
                            truncated: true)
        XCTAssertEqual(event.readableText(embeddedJSON: true), "text: raw tail\n\noptions:\n  max_tokens: 512\ntools:\n  - name: read")
    }

    func testSettingsRemainWhenRequestTextIsEmpty() {
        let event = request(payload: ["text": .string(""), "tools": tools])
        XCTAssertEqual(event.readableText(embeddedJSON: true), "tools:\n  - name: read")
    }

    func testToolChangesRenderWithoutReconstructingDefinitions() {
        let event = request(payload: ["text": .string("user:\nhi"), "tool_changes": .object(["removed": tools])],
                            spans: [ModelMonitorSpan(role: "user", start: 6, end: 8, complete: true)])
        XCTAssertEqual(event.readableText(embeddedJSON: true), "user:\nhi\n\ntool_changes:\n  removed:\n    - name: read")
    }

    func testRequestWithoutStructureKeepsExistingRendering() {
        let event = request(payload: ["text": .string("x")])
        XCTAssertEqual(event.readableText(embeddedJSON: false), ModelMonitorPayloadText.render(.object(["text": .string("x")])))
    }

    func testOtherComponentsKeepGenericRenderingOfMetadataKeys() {
        let worker = request(component: "worker", payload: ["text": .string("hi"), "model": .string("gpt-fixture"), "tools": tools])
        XCTAssertTrue(worker.readableText(embeddedJSON: false).contains("model: gpt-fixture"))
        XCTAssertTrue(worker.readableText(embeddedJSON: false).contains("tools:\n  - name: read"))
    }

    func testCopyKeepsCompleteMetadata() throws {
        let payload: [String: JSONValue] = ["text": .string("hi"), "model": .string("gpt-fixture"), "tools": tools, "options": options]
        let copy = try XCTUnwrap(request(payload: payload).formattedPayload)
        XCTAssertEqual(try JSONDecoder().decode(JSONValue.self, from: Data(copy.utf8)), .object(payload))
    }
}

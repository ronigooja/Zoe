import XCTest
@testable import ZoeUI

final class ModelMonitorReasonDisplayTests: XCTestCase {
    func testKnownReasonNamesAndUnknownIgnored() {
        let codes = ["source_unavailable", "unsupported_structure", "opaque_reasoning", "previous_context_reference", "attachment_unavailable", "attachment_omitted", "unfinished_content", "attachment_rejected", "future_reason"]
        XCTAssertEqual(modelMonitorIncompleteReasonNames(codes), ["source unavailable", "unsupported structure", "opaque reasoning", "previous context reference", "attachment unavailable", "attachment omitted", "unfinished content", "attachment rejected"])
        XCTAssertEqual(modelMonitorIncompleteReasonNames(["future_reason"]), [])
    }
}

import Foundation
import XCTest
@testable import ZoeUI

final class ModelMonitorLocalAPITests: XCTestCase {
    private func allowed(_ request: String) -> Bool {
        ModelMonitorLocalRequest.isAllowed(Data(request.utf8))
    }

    func testOnlyExactRequestAndLoopbackHostAreAccepted() {
        XCTAssertTrue(allowed("GET /v1/model-monitor HTTP/1.1\r\nHost: 127.0.0.1:47873\r\n\r\n"))
        for request in [
            "POST /v1/model-monitor HTTP/1.1\r\nHost: 127.0.0.1:47873\r\n\r\n",
            "GET /v1/model-monitor?x=1 HTTP/1.1\r\nHost: 127.0.0.1:47873\r\n\r\n",
            "GET /v1/model-monitor HTTP/1.0\r\nHost: 127.0.0.1:47873\r\n\r\n",
            "GET /v1/model-monitor HTTP/1.1\r\nHost: localhost:47873\r\n\r\n",
            "GET /v1/model-monitor HTTP/1.1\r\nHost: 127.0.0.1:47873\r\nHost: evil.test\r\n\r\n",
            "GET /v1/model-monitor HTTP/1.1\r\n\r\n",
            "GET /v1/model-monitor HTTP/1.1\r\nHost: 127.0.0.1:47873\r\nOrigin: http://127.0.0.1:47873\r\n\r\n",
            "GET /v1/model-monitor HTTP/1.1\r\nHost: 127.0.0.1:47873\r\nContent-Length: 0\r\n\r\n",
            "GET /v1/model-monitor HTTP/1.1\r\nHost: 127.0.0.1:47873\r\nTransfer-Encoding: chunked\r\n\r\n",
            "GET /v1/model-monitor HTTP/1.1\r\nHost: 127.0.0.1:47873\r\n bad\r\n\r\n",
            "GET /v1/model-monitor HTTP/1.1\r\nHost: 127.0.0.1:47873\r\n"
        ] {
            XCTAssertFalse(allowed(request), request)
        }
    }
}

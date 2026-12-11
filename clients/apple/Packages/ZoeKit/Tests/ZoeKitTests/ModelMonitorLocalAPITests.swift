import Foundation
import XCTest
@testable import ZoeUI

final class ModelMonitorLocalAPITests: XCTestCase {
    private func allowed(_ request: String) -> Bool {
        ModelMonitorLocalRequest.parse(Data(request.utf8)) != nil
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
            "GET /v1/model-monitor HTTP/1.1\r\nHost: 127.0.0.1:47873\r\nSec-Fetch-Site: cross-site\r\n\r\n",
            "GET /v1/model-monitor HTTP/1.1\r\nHost: 127.0.0.1:47873\r\nSec-Fetch-Site: same-site\r\n\r\n",
            "GET /v1/model-monitor HTTP/1.1\r\nHost: 127.0.0.1:47873\r\nContent-Length: 0\r\n\r\n",
            "GET /v1/model-monitor HTTP/1.1\r\nHost: 127.0.0.1:47873\r\nTransfer-Encoding: chunked\r\n\r\n",
            "GET /v1/model-monitor HTTP/1.1\r\nHost: 127.0.0.1:47873\r\n bad\r\n\r\n",
            "GET /v1/model-monitor HTTP/1.1\r\nHost: 127.0.0.1:47873\r\n"
        ] {
            XCTAssertFalse(allowed(request), request)
        }
    }

    func testAllowedFetchMetadata() {
        for value in ["none", "same-origin"] {
            XCTAssertTrue(allowed("GET /v1/model-monitor HTTP/1.1\r\nHost: 127.0.0.1:47873\r\nSec-Fetch-Site: \(value)\r\n\r\n"))
        }
    }

    func testComponentSelection() throws {
        func parse(_ target: String) -> ModelMonitorLocalRequest.Request? {
            ModelMonitorLocalRequest.parse(Data("GET \(target) HTTP/1.1\r\nHost: 127.0.0.1:47873\r\n\r\n".utf8))
        }
        XCTAssertNil(try XCTUnwrap(parse("/v1/model-monitor")).component)
        XCTAssertEqual(try XCTUnwrap(parse("/v1/model-monitor?component=worker_2")).component, "worker_2")
        XCTAssertNotNil(parse("/v1/model-monitor?component=" + String(repeating: "a", count: 128)))
        for query in ["?component=", "?component=2worker", "?component=Worker", "?component=worker-x", "?component=worker%5f2", "?component=worker&x=1", "?component=worker&component=x", "?x=1", "?component=" + String(repeating: "a", count: 129)] {
            XCTAssertNil(parse("/v1/model-monitor" + query), query)
        }
    }

    @MainActor
    func testSocketGetAndStop() async throws {
        let api = ModelMonitorLocalAPI(port: .any)
        api.start { component in Data((component ?? "none").utf8) }
        defer { api.stop() }
        let session = URLSession(configuration: .ephemeral)
        defer { session.invalidateAndCancel() }
        var selectedPort: UInt16?
        for _ in 0..<20 {
            if let bound = api.boundPort, bound.rawValue != 0 { selectedPort = bound.rawValue; break }
            XCTAssertFalse(api.listenerFailed)
            try await Task.sleep(nanoseconds: 50_000_000)
        }
        let port = try XCTUnwrap(selectedPort)
        XCTAssertNotEqual(port, 47873)
        let url = try XCTUnwrap(URL(string: "http://127.0.0.1:\(port)/v1/model-monitor"))
        let (data, response) = try await session.data(from: url)
        let http = try XCTUnwrap(response as? HTTPURLResponse)
        XCTAssertEqual(http.statusCode, 200)
        XCTAssertEqual(String(data: data, encoding: .utf8), "none")
        XCTAssertEqual(http.value(forHTTPHeaderField: "X-Content-Type-Options"), "nosniff")
        XCTAssertEqual(http.value(forHTTPHeaderField: "Cache-Control"), "no-store")
        let selectedURL = try XCTUnwrap(URL(string: "http://127.0.0.1:\(port)/v1/model-monitor?component=worker"))
        let (selected, selectedResponse) = try await session.data(from: selectedURL)
        XCTAssertEqual((selectedResponse as? HTTPURLResponse)?.statusCode, 200)
        XCTAssertEqual(String(data: selected, encoding: .utf8), "worker")
        api.stop()
        do {
            _ = try await session.data(from: url)
            XCTFail("Listener accepted a request after stop")
        } catch {}
    }
}

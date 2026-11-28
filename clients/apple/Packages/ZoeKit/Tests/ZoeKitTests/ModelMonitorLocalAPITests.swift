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

    @MainActor
    func testSocketGetAndStop() async throws {
        let api = ModelMonitorLocalAPI()
        api.start { Data("{\"ok\":true}".utf8) }
        defer { api.stop() }
        let session = URLSession(configuration: .ephemeral)
        defer { session.invalidateAndCancel() }
        var result: (Data, URLResponse)?
        for _ in 0..<20 {
            do {
                result = try await session.data(from: ModelMonitorLocalAPI.url)
                break
            } catch {
                if api.listenerFailed { throw error }
                try await Task.sleep(nanoseconds: 50_000_000)
            }
        }
        let (data, response) = try XCTUnwrap(result)
        let http = try XCTUnwrap(response as? HTTPURLResponse)
        XCTAssertEqual(http.statusCode, 200)
        XCTAssertEqual(String(data: data, encoding: .utf8), "{\"ok\":true}")
        XCTAssertEqual(http.value(forHTTPHeaderField: "X-Content-Type-Options"), "nosniff")
        XCTAssertEqual(http.value(forHTTPHeaderField: "Cache-Control"), "no-store")
        api.stop()
        do {
            _ = try await session.data(from: ModelMonitorLocalAPI.url)
            XCTFail("Listener accepted a request after stop")
        } catch {}
    }
}

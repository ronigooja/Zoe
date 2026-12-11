import XCTest
import Combine
@testable import ZoeKit
@testable import ZoeUI

private final class ReadinessKeyStore: InstanceKeyStoring, @unchecked Sendable {
    var key: InstanceKey?
    func load() throws -> InstanceKey? { key }
    func replace(_ key: InstanceKey) throws { self.key = key }
    func reset() throws { key = nil }
    func bearerToken() throws -> String {
        guard let key else { throw ZoeError.missingCredential }
        return try key.bearerToken()
    }
}

@MainActor
final class VoiceReadinessTests: XCTestCase {
    private func fixture(version: String = "v1") throws -> VoiceConfig {
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        return try decoder.decode(VoiceConfig.self, from: Data("""
        {"version":"\(version)","gateway_dial_origin":"https://gateway.example","defaults":{"voice":"default","voice_mode":"","language_code":"auto"},
         "voices":[],"voice_modes":[],"languages":[],
         "webrtc":{"data_channel":{"label":"zoe","negotiated":true,"id":0},
         "receive_audio":true,"receive_video":false}}
        """.utf8))
    }

    private func model() throws -> ZoeAppModel {
        let name = "VoiceReadinessTests-\(UUID().uuidString)"
        let defaults = UserDefaults(suiteName: name)!
        addTeardownBlock { defaults.removePersistentDomain(forName: name) }
        let model = ZoeAppModel(defaults: defaults)
        model.serverAddress = "https://readiness.example"
        let store = ReadinessKeyStore()
        try store.replace(InstanceKey(Data(repeating: 1, count: 32).base64EncodedString()
            .replacingOccurrences(of: "+", with: "-").replacingOccurrences(of: "/", with: "_")
            .replacingOccurrences(of: "=", with: "")))
        model.keyStoreOverrideForTesting = { _ in store }
        return model
    }

    func testConstructionRunsOffMainAndStaleResultIsDiscarded() async throws {
        let model = try model()
        let started = expectation(description: "construction started")
        let release = DispatchSemaphore(value: 0)
        model.connectionAPIOverrideForTesting = { url, key, installation in
            XCTAssertFalse(Thread.isMainThread)
            started.fulfill()
            release.wait()
            return try APIClient(serverURL: url, credentials: key, installationID: installation)
        }
        let config = try fixture()
        model.voiceConfigOverrideForTesting = { config }
        let task = Task { await model.refreshGeneralVoiceConfig() }
        await fulfillment(of: [started], timeout: 5)
        model.serverAddress = "https://changed.example"
        release.signal()
        await task.value
        XCTAssertNil(model.voiceConfig)
        model.connectionAPIOverrideForTesting = { url, key, installation in
            XCTAssertEqual(url.host, "changed.example")
            return try APIClient(serverURL: url, credentials: key, installationID: installation)
        }
        await model.refreshGeneralVoiceConfig()
        XCTAssertEqual(model.voiceConfig, config)
    }

    func testUnchangedRefreshDoesNotRepublishValues() async throws {
        let model = try model()
        let config = try fixture()
        model.voiceConfigOverrideForTesting = { config }
        await model.refreshSavedKeyText()
        await model.refreshGeneralVoiceConfig()
        var keyEmissions = 0
        var configEmissions = 0
        let keyObserver = model.$savedKeyText.dropFirst().sink { _ in keyEmissions += 1 }
        let configObserver = model.$voiceConfig.dropFirst().sink { _ in configEmissions += 1 }
        await model.refreshSavedKeyText()
        await model.refreshGeneralVoiceConfig()
        XCTAssertEqual(keyEmissions, 0)
        XCTAssertEqual(configEmissions, 0)
        withExtendedLifetime((keyObserver, configObserver)) {}
    }

    func testSuccessAndFailureDoNotChangeActiveOrConnectingMedia() async throws {
        let model = try model()
        let next = try fixture()
        model.voiceConfigOverrideForTesting = { next }
        await model.refreshGeneralVoiceConfig() // Configure the connection before installing media.
        XCTAssertEqual(model.voiceConfig, next)
        let api = try APIClient(serverURL: URL(string: model.serverAddress)!)
        let session = try voiceDialFixture("active", generation: 1)
        let epoch = model.installVoiceSessionForTesting(session, api: api)
        await model.refreshGeneralVoiceConfig()
        XCTAssertEqual(model.voiceStatus, .active(sessionID: "active", mediaGeneration: 1))
        model.voiceConfigOverrideForTesting = { throw ZoeError.invalidResponse }
        await model.refreshGeneralVoiceConfig()
        XCTAssertEqual(model.voiceStatus, .active(sessionID: "active", mediaGeneration: 1))
        XCTAssertTrue(model.canContinueVoiceAttemptForTesting(epoch))
        XCTAssertTrue(model.canEndVoiceSession)
        let connecting = try self.model()
        connecting.voiceConfigOverrideForTesting = { next }
        await connecting.refreshGeneralVoiceConfig()
        _ = connecting.beginVoiceAttemptForTesting()
        await connecting.refreshGeneralVoiceConfig()
        XCTAssertEqual(connecting.voiceStatus, .connecting)
        connecting.voiceConfigOverrideForTesting = { throw ZoeError.invalidResponse }
        await connecting.refreshGeneralVoiceConfig()
        XCTAssertEqual(connecting.voiceStatus, .connecting)
    }

    func testIdleFailureRetainsCacheAndLifecycle() async throws {
        let model = try model()
        let next = try fixture()
        model.voiceConfigOverrideForTesting = { next }
        await model.refreshGeneralVoiceConfig()
        // The first refresh configures the connection, which publishes .stopped.
        let before = model.voiceStatus
        model.voiceConfigOverrideForTesting = { throw ZoeError.invalidResponse }
        await model.refreshGeneralVoiceConfig()
        XCTAssertEqual(model.voiceStatus, before)
        XCTAssertEqual(model.voiceConfig, next)
        XCTAssertNil(model.voicePoolStatus)
    }

    func testRefreshCannotApplyAcrossMediaTransitionOrCancellation() async throws {
        for cancel in [false, true] {
            let model = try model()
            let next = try fixture()
            let started = expectation(description: "readiness suspended")
            var continuation: CheckedContinuation<VoiceConfig, Error>?
            model.voiceConfigOverrideForTesting = {
                try await withCheckedThrowingContinuation {
                    continuation = $0
                    started.fulfill()
                }
            }
            let task = Task { await model.refreshGeneralVoiceConfig() }
            await fulfillment(of: [started], timeout: 2)
            let before = model.voiceStatus
            if cancel { task.cancel() }
            else { _ = model.beginVoiceAttemptForTesting() }
            continuation?.resume(returning: next)
            await task.value
            XCTAssertNil(model.voiceConfig)
            XCTAssertNil(model.voicePoolStatus)
            XCTAssertEqual(model.voiceStatus, cancel ? before : .connecting)
        }
    }

    func testOlderRefreshCannotOverwriteNewerRefreshOrConnection() async throws {
        for switchConnection in [false, true] {
            let model = try model()
            let old = try fixture(version: "old")
            let next = try fixture(version: "new")
            let started = expectation(description: "old readiness suspended")
            var continuation: CheckedContinuation<VoiceConfig, Error>?
            model.voiceConfigOverrideForTesting = {
                try await withCheckedThrowingContinuation {
                    continuation = $0
                    started.fulfill()
                }
            }
            let task = Task { await model.refreshGeneralVoiceConfig() }
            await fulfillment(of: [started], timeout: 2)
            if switchConnection { model.serverAddress = "https://other-readiness.example" }
            model.voiceConfigOverrideForTesting = { next }
            await model.refreshGeneralVoiceConfig()
            continuation?.resume(returning: old)
            await task.value
            XCTAssertEqual(model.voiceConfig, next)
            XCTAssertNil(model.voicePoolStatus)
        }
    }

    func testRefreshCompletingAfterHangupCannotResetStoppedState() async throws {
        let model = try model()
        let initial = try fixture()
        model.voiceConfigOverrideForTesting = { initial }
        await model.refreshGeneralVoiceConfig()
        let api = try APIClient(serverURL: URL(string: model.serverAddress)!)
        _ = model.installVoiceSessionForTesting(
            try voiceDialFixture("ending", generation: 1), api: api)
        model.voiceHangupOverrideForTesting = { _ in }
        let started = expectation(description: "readiness suspended before hangup")
        var continuation: CheckedContinuation<VoiceConfig, Error>?
        model.voiceConfigOverrideForTesting = {
            try await withCheckedThrowingContinuation {
                continuation = $0
                started.fulfill()
            }
        }
        let task = Task { await model.refreshGeneralVoiceConfig() }
        await fulfillment(of: [started], timeout: 2)
        await model.endVoiceSession()
        let endedStatus = model.voiceStatus
        continuation?.resume(returning: try fixture(version: "stale"))
        await task.value
        XCTAssertFalse(model.canEndVoiceSession)
        XCTAssertEqual(model.voiceStatus, endedStatus)
        XCTAssertEqual(model.voiceConfig, initial)
    }
}

import AVFAudio
import Foundation
import WebRTC

/// Owns the local media peer connection. Signaling and durable voice turn handling remain server-backed.
public protocol WebRTCTransport: Sendable {
    func createOffer() async throws -> String
    func applyAnswer(_ answerSDP: String) async throws
    func sendData(_ data: Data) throws
    func close() async
}

public enum WebRTCTransportError: Error, LocalizedError, Sendable {
    case peerConnectionUnavailable
    case offerFailed(String)
    case descriptionFailed(String)
    case dataChannelUnavailable
    case iceGatheringTimedOut
    case connectionTimedOut

    public var errorDescription: String? {
        switch self {
        case .peerConnectionUnavailable: "WebRTC could not create a media peer connection."
        case let .offerFailed(message): "WebRTC could not create an SDP offer: \(message)"
        case let .descriptionFailed(message): "WebRTC could not apply the SDP description: \(message)"
        case .dataChannelUnavailable: "The voice data channel is not ready."
        case .iceGatheringTimedOut: "WebRTC did not finish gathering network candidates in time."
        case .connectionTimedOut: "WebRTC did not connect its audio peer and voice data channel in time."
        }
    }
}

/// A concrete libwebrtc peer connection with microphone capture, remote audio reception,
/// an ordered voice data channel, and non-trickle SDP for the selected gateway contract.
public final class LibWebRTCTransport: NSObject, WebRTCTransport, @unchecked Sendable {
    private let factory: RTCPeerConnectionFactory
    private let peerConnection: RTCPeerConnection
    private let localAudioTrack: RTCAudioTrack
    private let localAudioSender: RTCRtpSender?
    private let dataChannel: RTCDataChannel
    private let lock = NSLock()
    private var isClosed = false
    private let gatheringLock = NSLock()
    private var gatheringStartedAt: ContinuousClock.Instant?
    private var gatheringFinishedAt: ContinuousClock.Instant?
    private var gatheringTimedOut = false
    private var candidateStats: [String: (count: Int, firstMs: Int)] = [:]
#if DEBUG
    private var dataChannelStateOverrideForTesting: RTCDataChannelState?
#endif

    public var onDataMessage: (@Sendable (Data) -> Void)?
    public var onConnectionState: (@Sendable (RTCPeerConnectionState) -> Void)?
    public var onDataChannelState: (@Sendable (RTCDataChannelState) -> Void)?

    public init(dataChannelLabel: String = "oai-events") throws {
        RTCInitializeSSL()
        let encoder = RTCDefaultVideoEncoderFactory()
        let decoder = RTCDefaultVideoDecoderFactory()
        factory = RTCPeerConnectionFactory(encoderFactory: encoder, decoderFactory: decoder)

        let configuration = RTCConfiguration()
        configuration.iceServers = []
        configuration.sdpSemantics = .unifiedPlan
        configuration.bundlePolicy = .maxBundle
        configuration.rtcpMuxPolicy = .require

        let constraints = RTCMediaConstraints(mandatoryConstraints: nil, optionalConstraints: ["DtlsSrtpKeyAgreement": "true"])
        guard let connection = factory.peerConnection(with: configuration, constraints: constraints, delegate: nil) else {
            throw WebRTCTransportError.peerConnectionUnavailable
        }
        peerConnection = connection

        let audioSource = factory.audioSource(with: RTCMediaConstraints(mandatoryConstraints: nil, optionalConstraints: nil))
        localAudioTrack = factory.audioTrack(with: audioSource, trackId: "zoe-microphone")
        localAudioTrack.isEnabled = true
        localAudioSender = connection.add(localAudioTrack, streamIds: ["zoe-audio"])

        let channelConfig = RTCDataChannelConfiguration()
        channelConfig.isOrdered = true
        channelConfig.isNegotiated = true
        channelConfig.channelId = 0
        guard let channel = connection.dataChannel(forLabel: dataChannelLabel, configuration: channelConfig) else {
            connection.close()
            throw WebRTCTransportError.dataChannelUnavailable
        }
        dataChannel = channel
        super.init()
        connection.delegate = self
        channel.delegate = self
    }

    public func createOffer() async throws -> String {
        let constraints = RTCMediaConstraints(
            mandatoryConstraints: ["OfferToReceiveAudio": "true", "OfferToReceiveVideo": "false"],
            optionalConstraints: nil
        )
        let offer: RTCSessionDescription = try await withCheckedThrowingContinuation { continuation in
            peerConnection.offer(for: constraints) { description, error in
                if let error { continuation.resume(throwing: WebRTCTransportError.offerFailed(error.localizedDescription)) }
                else if let description { continuation.resume(returning: description) }
                else { continuation.resume(throwing: WebRTCTransportError.offerFailed("The SDK returned no description.")) }
            }
        }
        gatheringLock.lock()
        gatheringStartedAt = ContinuousClock.now
        gatheringLock.unlock()
        try await setLocalDescription(offer)
        try await waitForICEGathering()
        guard let sdp = peerConnection.localDescription?.sdp, !sdp.isEmpty else {
            throw WebRTCTransportError.offerFailed("The local description is empty.")
        }
        return sdp
    }

    public func applyAnswer(_ answerSDP: String) async throws {
        guard !answerSDP.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
            throw WebRTCTransportError.descriptionFailed("The answer is empty.")
        }
        let answer = RTCSessionDescription(type: .answer, sdp: answerSDP)
        try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
            peerConnection.setRemoteDescription(answer) { error in
                if let error { continuation.resume(throwing: WebRTCTransportError.descriptionFailed(error.localizedDescription)) }
                else { continuation.resume() }
            }
        }
    }

    public func sendData(_ data: Data) throws {
        guard dataChannel.readyState == .open else { throw WebRTCTransportError.dataChannelUnavailable }
        guard dataChannel.sendData(RTCDataBuffer(data: data, isBinary: false)) else {
            throw WebRTCTransportError.dataChannelUnavailable
        }
    }

    public func waitUntilConnected() async throws {
        let deadline = ContinuousClock.now + .seconds(30)
        while (peerConnection.iceConnectionState != .connected && peerConnection.iceConnectionState != .completed) || dataChannel.readyState != .open {
            if peerConnection.iceConnectionState == .disconnected || peerConnection.iceConnectionState == .failed || peerConnection.iceConnectionState == .closed || dataChannel.readyState == .closed {
                throw WebRTCTransportError.dataChannelUnavailable
            }
            guard ContinuousClock.now < deadline else { throw WebRTCTransportError.connectionTimedOut }
            try await Task.sleep(for: .milliseconds(100))
        }
    }

    public func close() async {
        closeImmediately()
    }

    public func mediaStatsSummary() async -> String? {
        lock.lock()
        let closed = isClosed
        lock.unlock()
        guard !closed else { return nil }
        let report: RTCStatisticsReport = await withCheckedContinuation { continuation in
            peerConnection.statistics { continuation.resume(returning: $0) }
        }
        return VoiceMediaStats(report: report).summary
    }

    func closeImmediately() {
        lock.lock()
        guard !isClosed else { lock.unlock(); return }
        isClosed = true
        localAudioTrack.isEnabled = false
        dataChannel.delegate = nil
        dataChannel.close()
        peerConnection.delegate = nil
        if let localAudioSender { _ = peerConnection.removeTrack(localAudioSender) }
        peerConnection.close()
        lock.unlock()
    }

    private func setLocalDescription(_ description: RTCSessionDescription) async throws {
        try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
            peerConnection.setLocalDescription(description) { error in
                if let error { continuation.resume(throwing: WebRTCTransportError.descriptionFailed(error.localizedDescription)) }
                else { continuation.resume() }
            }
        }
    }

    private func waitForICEGathering() async throws {
        let deadline = ContinuousClock.now + .seconds(20)
        while peerConnection.iceGatheringState != .complete {
            guard ContinuousClock.now < deadline else {
                gatheringLock.lock()
                gatheringTimedOut = true
                gatheringFinishedAt = ContinuousClock.now
                gatheringLock.unlock()
                // Non-trickle signaling normally waits for `complete`, but
                // gathering can remain incomplete while host candidates are
                // already usable. Continue with the
                // candidates that have been gathered instead of discarding a
                // valid offer solely because the state never settled.
                let hasCandidate = peerConnection.localDescription?.sdp.contains("a=candidate:") == true
                if hasCandidate { return }
                throw WebRTCTransportError.iceGatheringTimedOut
            }
            try await Task.sleep(for: .milliseconds(100))
        }
        gatheringLock.lock()
        gatheringFinishedAt = gatheringFinishedAt ?? ContinuousClock.now
        gatheringLock.unlock()
    }

    /// Timing and candidate-type counts for the last offer; addresses are never recorded.
    public var iceGatheringReport: (timedOut: Bool, summary: String) {
        gatheringLock.lock()
        defer { gatheringLock.unlock() }
        let now = ContinuousClock.now
        let elapsed = gatheringStartedAt.map { Self.milliseconds($0.duration(to: gatheringFinishedAt ?? now)) } ?? 0
        let result = gatheringTimedOut ? "timeout" : (gatheringFinishedAt == nil ? "pending" : "complete")
        let types = candidateStats.keys.sorted().map { "\($0)=\(candidateStats[$0]!.count)@\(candidateStats[$0]!.firstMs)ms" }
        return (gatheringTimedOut, (["result=\(result)", "ms=\(elapsed)"] + types).joined(separator: " "))
    }

    private static func milliseconds(_ duration: Duration) -> Int {
        let parts = duration.components
        return Int(parts.seconds * 1000 + parts.attoseconds / 1_000_000_000_000_000)
    }

    private func recordCandidate(_ sdp: String) {
        guard let range = sdp.range(of: " typ ") else { return }
        let type = String(sdp[range.upperBound...].prefix { $0.isLetter })
        guard !type.isEmpty else { return }
        gatheringLock.lock()
        defer { gatheringLock.unlock() }
        let elapsed = gatheringStartedAt.map { Self.milliseconds($0.duration(to: ContinuousClock.now)) } ?? 0
        let current = candidateStats[type]
        candidateStats[type] = (count: (current?.count ?? 0) + 1, firstMs: current?.firstMs ?? elapsed)
    }

    fileprivate func noteGatheringState(_ state: RTCIceGatheringState) {
        guard state == .complete else { return }
        gatheringLock.lock()
        gatheringFinishedAt = gatheringFinishedAt ?? ContinuousClock.now
        gatheringLock.unlock()
    }
}

extension LibWebRTCTransport: RTCPeerConnectionDelegate {
    public func peerConnection(_ peerConnection: RTCPeerConnection, didChange stateChanged: RTCSignalingState) {}
    public func peerConnection(_ peerConnection: RTCPeerConnection, didAdd stream: RTCMediaStream) {}
    public func peerConnection(_ peerConnection: RTCPeerConnection, didRemove stream: RTCMediaStream) {}
    public func peerConnectionShouldNegotiate(_ peerConnection: RTCPeerConnection) {}
    public func peerConnection(_ peerConnection: RTCPeerConnection, didChange newState: RTCIceConnectionState) {}
    public func peerConnection(_ peerConnection: RTCPeerConnection, didChange newState: RTCIceGatheringState) {
        noteGatheringState(newState)
    }
    public func peerConnection(_ peerConnection: RTCPeerConnection, didGenerate candidate: RTCIceCandidate) {
        recordCandidate(candidate.sdp)
    }
    public func peerConnection(_ peerConnection: RTCPeerConnection, didRemove candidates: [RTCIceCandidate]) {}
    public func peerConnection(_ peerConnection: RTCPeerConnection, didOpen dataChannel: RTCDataChannel) {}
    public func peerConnection(_ peerConnection: RTCPeerConnection, didChange stateChanged: RTCPeerConnectionState) {
        onConnectionState?(stateChanged)
    }
    public func peerConnection(_ peerConnection: RTCPeerConnection, didStartReceivingOn transceiver: RTCRtpTransceiver) {}
}

extension LibWebRTCTransport: RTCDataChannelDelegate {
    public func dataChannelDidChangeState(_ dataChannel: RTCDataChannel) {
        #if DEBUG
        onDataChannelState?(dataChannelStateOverrideForTesting ?? dataChannel.readyState)
        #else
        onDataChannelState?(dataChannel.readyState)
        #endif
    }

#if DEBUG
    func driveDataChannelStateForTesting(_ state: RTCDataChannelState) {
        dataChannelStateOverrideForTesting = state
        dataChannelDidChangeState(dataChannel)
        dataChannelStateOverrideForTesting = nil
    }

    func driveConnectionStateForTesting(_ state: RTCPeerConnectionState) {
        peerConnection(self.peerConnection, didChange: state)
    }
#endif
    public func dataChannel(_ dataChannel: RTCDataChannel, didReceiveMessageWith buffer: RTCDataBuffer) {
        onDataMessage?(buffer.data)
    }
}

struct VoiceMediaStats {
    struct Snapshot: Equatable {
        var received = 0.0, lost = 0.0, jitterMS = 0.0, concealed = 0.0, samples = 0.0
        var bufferDelay = 0.0, emitted = 0.0, discarded = 0.0, rttMS: Double?
        var network = "", local = "", remote = ""
    }

    let snapshot: Snapshot

    init(report: RTCStatisticsReport) {
        var s = Snapshot()
        var selectedPair: [String: NSObject]?
        var candidates: [String: [String: NSObject]] = [:]
        for stat in report.statistics.values {
            let values = stat.values
            func number(_ key: String) -> Double? { (values[key] as? NSNumber)?.doubleValue }
            switch stat.type {
            case "inbound-rtp" where (values["kind"] as? String) == "audio":
                s.received += number("packetsReceived") ?? 0
                s.lost += number("packetsLost") ?? 0
                s.jitterMS = max(s.jitterMS, (number("jitter") ?? 0) * 1000)
                s.concealed += number("concealedSamples") ?? 0
                s.samples += number("totalSamplesReceived") ?? 0
                s.bufferDelay += number("jitterBufferDelay") ?? 0
                s.emitted += number("jitterBufferEmittedCount") ?? 0
                s.discarded += number("packetsDiscarded") ?? 0
            case "candidate-pair" where (values["nominated"] as? NSNumber)?.boolValue == true:
                if let rtt = number("currentRoundTripTime") { s.rttMS = rtt * 1000 }
                selectedPair = values
            case "local-candidate", "remote-candidate":
                candidates[stat.id] = values
            default:
                break
            }
        }
        if let pair = selectedPair {
            func kind(_ idKey: String) -> (String, String) {
                let values = (pair[idKey] as? String).flatMap { candidates[$0] }
                return ((values?["candidateType"] as? String) ?? "", (values?["networkType"] as? String) ?? "")
            }
            let local = kind("localCandidateId"), remote = kind("remoteCandidateId")
            s.local = local.0
            s.remote = remote.0
            s.network = local.1
        }
        snapshot = s
    }

    init(snapshot: Snapshot) { self.snapshot = snapshot }

    var summary: String {
        let s = snapshot
        let concealedPercent = s.samples > 0 ? s.concealed * 100 / s.samples : 0
        let bufferMS = s.emitted > 0 ? s.bufferDelay * 1000 / s.emitted : 0
        let rtt = s.rttMS.map { String(Int($0.rounded())) } ?? "na"
        return "rx=\(Int(s.received)) lost=\(Int(s.lost)) disc=\(Int(s.discarded)) jit=\(Int(s.jitterMS.rounded()))ms conceal=\(String(format: "%.1f", concealedPercent))% buf=\(Int(bufferMS.rounded()))ms rtt=\(rtt)ms net=\(s.network.isEmpty ? "na" : s.network) path=\(s.local.isEmpty ? "na" : s.local)/\(s.remote.isEmpty ? "na" : s.remote)"
    }
}

public protocol VoiceAudioSessionAdapter: AnyObject {
    var onLifecycleEvent: (@Sendable (VoiceAudioLifecycleEvent) -> Void)? { get set }
    func activate() throws
    func deactivate() throws
}

public enum VoiceAudioLifecycleEvent: Sendable {
    case interrupted
    case routeUnavailable
}

public final class AppleDesktopAudioSessionAdapter: VoiceAudioSessionAdapter {
    public var onLifecycleEvent: (@Sendable (VoiceAudioLifecycleEvent) -> Void)?
    public init() {}

    public func activate() throws {}

    public func deactivate() throws {}
}


public enum VoiceIntegrationStatus: Equatable, Sendable {
    case unavailable(reason: String)
    case idle
    case connecting
    case active(sessionID: String, mediaGeneration: Int64)
    case interrupted(reason: String)
    case reconnecting(reason: String)
    case stopped
}

enum VoiceMediaLoss {
    case connection(RTCPeerConnectionState)
    case audio(VoiceAudioLifecycleEvent)
    case dataChannel(RTCDataChannelState)

    var message: String? {
        switch self {
        case let .connection(state):
            switch state {
            case .disconnected: "The WebRTC connection was lost."
            case .failed: "The WebRTC connection failed."
            case .closed: "The WebRTC connection closed."
            default: nil
            }
        case .audio(.interrupted): "The system interrupted the voice audio session."
        case .audio(.routeUnavailable): "The previous voice audio route became unavailable."
        case .dataChannel(.closing), .dataChannel(.closed): "The voice data channel was lost."
        case .dataChannel: nil
        }
    }
}

struct VoiceMediaEpochFence {
    private(set) var current: UInt64 = 0

    mutating func beginAttempt() -> UInt64 {
        current &+= 1
        return current
    }

    func accepts(_ epoch: UInt64) -> Bool {
        epoch == current
    }

    mutating func stop(_ epoch: UInt64) -> Bool {
        guard accepts(epoch) else { return false }
        current &+= 1
        return true
    }
}

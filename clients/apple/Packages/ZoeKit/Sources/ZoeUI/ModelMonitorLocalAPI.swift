import Combine
import Foundation
import Network

@MainActor
public final class ModelMonitorLocalAPI: ObservableObject {
    public static let url = URL(string: "http://127.0.0.1:47873/v1/model-monitor")!
    @Published public private(set) var listenerFailed = false

    private var listener: NWListener?
    private let port: NWEndpoint.Port
    var boundPort: NWEndpoint.Port? { listener?.port }
    private var connections: [UUID: NWConnection] = [:]
    private var generation = UUID()
    private let headerLimit = 8192
    private let connectionLimit = 16

    public init(port: NWEndpoint.Port = 47873) { self.port = port }

    public func start(snapshot: @escaping @MainActor (String?) -> Data) {
        guard listener == nil else { return }
        listenerFailed = false
        let generation = UUID()
        self.generation = generation
        let parameters = NWParameters.tcp
        parameters.requiredLocalEndpoint = .hostPort(host: "127.0.0.1", port: port)
        do {
            let listener = try NWListener(using: parameters)
            self.listener = listener
            listener.stateUpdateHandler = { [weak self] state in
                Task { @MainActor in
                    guard let self, self.generation == generation else { return }
                    if case .failed = state {
                        self.stop()
                        self.listenerFailed = true
                    }
                }
            }
            listener.newConnectionHandler = { [weak self] connection in
                Task { @MainActor in
                    guard let self, self.generation == generation else {
                        connection.cancel()
                        return
                    }
                    self.accept(connection, snapshot: snapshot)
                }
            }
            listener.start(queue: .main)
        } catch {
            listenerFailed = true
        }
    }

    public func stop() {
        generation = UUID()
        listener?.cancel()
        listener = nil
        for connection in connections.values { connection.cancel() }
        connections.removeAll()
    }

    private func accept(_ connection: NWConnection, snapshot: @escaping @MainActor (String?) -> Data) {
        guard case let .hostPort(host, _) = connection.endpoint,
              host == NWEndpoint.Host("127.0.0.1"),
              connections.count < connectionLimit else {
            connection.cancel()
            return
        }
        let id = UUID()
        connections[id] = connection
        connection.start(queue: .main)
        DispatchQueue.main.asyncAfter(deadline: .now() + 5) { [weak self] in
            Task { @MainActor in self?.close(id) }
        }
        receive(id, data: Data(), snapshot: snapshot)
    }

    private func receive(_ id: UUID, data: Data, snapshot: @escaping @MainActor (String?) -> Data) {
        guard let connection = connections[id] else { return }
        connection.receive(minimumIncompleteLength: 1, maximumLength: headerLimit - data.count) { [weak self] chunk, _, complete, error in
            Task { @MainActor in
                guard let self, self.connections[id] != nil else { return }
                var data = data
                if let chunk { data.append(chunk) }
                if data.range(of: Data("\r\n\r\n".utf8)) != nil {
                    if let port = self.listener?.port, let request = ModelMonitorLocalRequest.parse(data, port: port) {
                        self.respond(id, status: "200 OK", body: snapshot(request.component))
                    } else {
                        self.respond(id, status: "400 Bad Request", body: Data())
                    }
                } else if data.count >= self.headerLimit || complete || error != nil {
                    self.close(id)
                } else {
                    self.receive(id, data: data, snapshot: snapshot)
                }
            }
        }
    }

    private func respond(_ id: UUID, status: String, body: Data) {
        guard let connection = connections[id] else { return }
        let header = "HTTP/1.1 \(status)\r\nContent-Type: application/json\r\nX-Content-Type-Options: nosniff\r\nContent-Length: \(body.count)\r\nCache-Control: no-store\r\nConnection: close\r\n\r\n"
        var response = Data(header.utf8)
        response.append(body)
        connection.send(content: response, completion: .contentProcessed { [weak self] _ in
            Task { @MainActor in self?.close(id) }
        })
    }

    private func close(_ id: UUID) {
        connections.removeValue(forKey: id)?.cancel()
    }
}

enum ModelMonitorLocalRequest {
    struct Request {
        let component: String?
    }

    static func parse(_ data: Data, port: NWEndpoint.Port = 47873) -> Request? {
        guard let end = data.range(of: Data("\r\n\r\n".utf8)),
              let text = String(data: data[..<end.lowerBound], encoding: .ascii) else { return nil }
        let lines = text.components(separatedBy: "\r\n")
        guard let first = lines.first, first.hasPrefix("GET /v1/model-monitor"), first.hasSuffix(" HTTP/1.1") else { return nil }
        let target = first.dropFirst("GET /v1/model-monitor".count).dropLast(" HTTP/1.1".count)
        var component: String?
        if !target.isEmpty {
            guard target.hasPrefix("?component=") else { return nil }
            let name = target.dropFirst("?component=".count)
            let bytes = name.utf8
            guard (1...128).contains(bytes.count), let firstByte = bytes.first,
                  (97...122).contains(firstByte), bytes.dropFirst().allSatisfy({
                      (97...122).contains($0) || (48...57).contains($0) || $0 == 95
                  }) else { return nil }
            component = String(name)
        }
        var hosts = 0
        for line in lines.dropFirst() {
            guard let colon = line.firstIndex(of: ":") else { return nil }
            let name = line[..<colon].lowercased()
            let value = line[line.index(after: colon)...].trimmingCharacters(in: .whitespaces)
            guard !name.isEmpty, name.utf8.allSatisfy({ byte in
                (byte >= 97 && byte <= 122) || (byte >= 48 && byte <= 57) || byte == 45
            }), !value.unicodeScalars.contains(where: { $0.value < 32 || $0.value == 127 }) else { return nil }
            if name == "origin" || name == "transfer-encoding" || name == "content-length" { return nil }
            if name == "sec-fetch-site" && value.lowercased() != "same-origin" && value.lowercased() != "none" { return nil }
            if name == "host" {
                hosts += 1
                if value.lowercased() != "127.0.0.1:\(port.rawValue)" { return nil }
            }
        }
        return hosts == 1 ? Request(component: component) : nil
    }
}

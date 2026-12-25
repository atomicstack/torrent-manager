import Foundation

struct Transfer: Decodable, Identifiable {
    let hash, name, directory: String
    let running, complete: Bool
    let size, completed, down, up: Int64
    let addedAt: TimeInterval?
    var id: String { hash }
    var progress: Double {
        complete ? 1 : min(1, max(0, Double(completed) / Double(max(1, size))))
    }
    var status: String {
        running ? (complete ? "seeding" : "downloading") : "stopped"
    }
}

struct Snapshot: Decodable {
    let transfers: [Transfer]
    let roots: [String]
}

// The first SSE message contains roots and the entire list. Each subsequent
// message replaces individual transfers by hash and lists any removals.
struct TransferStream {
    private struct Update: Decodable {
        let transfers: [Transfer]
        let roots, removed: [String]?
    }

    private var roots: [String]?
    private var rows: [String: Transfer] = [:]

    mutating func consume(_ line: String) throws -> Snapshot? {
        guard line.hasPrefix("data: ") else { return nil }
        let update = try Client.decode(Update.self, from: Data(line.dropFirst(6).utf8))
        if let initial = update.roots {
            roots = initial
            rows.removeAll(keepingCapacity: true)
        }
        guard let roots else { throw URLError(.cannotParseResponse) }
        for hash in update.removed ?? [] { rows[hash] = nil }
        for item in update.transfers { rows[item.hash] = item }
        return Snapshot(transfers: Array(rows.values), roots: roots)
    }
}

struct FeedItem: Decodable, Identifiable {
    let id: Int64
    let title, feedName: String
    let category, showDir: String?
    let firstSeenAt: TimeInterval
    let publishedAt: TimeInterval?
    let totalBytes: Int64?
    let enqueued: Bool?
    let enqueueSource, enqueueSaveDir, matchedRule, infoHash: String?
}

struct FeedPage: Decodable {
    let items: [FeedItem]
    let roots: [String]?
    let sources: [String: String]?
    let total: Int?
}

enum FeedSort: String, CaseIterable {
    case relevance, published = "date published"

    var query: [String: String] {
        self == .published ? ["sort_field": "published_at", "sort_dir": "desc"] : [:]
    }
}

enum FeedFilter: String, CaseIterable {
    case all = "all", available = "", queued = "enqueued"
}

final class Client {
    let server: URL
    private let session: URLSession
    private let events: URLSession
    private let authentication: Authentication

    init(_ pairing: Pairing) throws {
        server = try pairing.profile.endpoint()
        let config = URLSessionConfiguration.ephemeral
        config.tlsMinimumSupportedProtocolVersion = .TLSv13
        config.urlCredentialStorage = nil
        config.httpShouldSetCookies = false
        config.urlCache = nil
        config.timeoutIntervalForRequest = 20
        config.timeoutIntervalForResource = 65
        authentication = try Authentication(pairing)
        session = URLSession(configuration: config, delegate: authentication, delegateQueue: nil)
        config.timeoutIntervalForResource = 24 * 60 * 60
        events = URLSession(configuration: config, delegate: authentication, delegateQueue: nil)
    }

    deinit {
        events.invalidateAndCancel()
        session.invalidateAndCancel()
    }

    static func decode<T: Decodable>(_ type: T.Type, from data: Data) throws -> T {
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        return try decoder.decode(type, from: data)
    }

    private func request(_ path: String, query: [String: String] = [:],
                         post: Bool = false, file: Data? = nil) async throws -> Data {
        var url = server.appending(path: path)
        if !query.isEmpty {
            url.append(queryItems: query.map { URLQueryItem(name: $0.key, value: $0.value) })
            // Go's ParseQuery treats a literal plus as a space.
            var parts = URLComponents(url: url, resolvingAgainstBaseURL: false)
            let escaped = parts?.percentEncodedQuery?.replacingOccurrences(of: "+", with: "%2B")
            parts?.percentEncodedQuery = escaped
            guard let encoded = parts?.url else { throw URLError(.badURL) }
            url = encoded
        }
        var request = URLRequest(url: url)
        if post { request.httpMethod = "POST"; request.timeoutInterval = 60 }
        if let file {
            request.httpBody = file
            request.setValue("application/x-bittorrent", forHTTPHeaderField: "Content-Type")
        }
        let data: Data
        let response: URLResponse
        do {
            (data, response) = try await session.data(for: request)
        } catch let error as URLError where !Task.isCancelled && [
            .cancelled, .secureConnectionFailed, .serverCertificateUntrusted,
            .clientCertificateRejected, .clientCertificateRequired
        ].contains(error.code) {
            throw RemoteError("TLS authentication failed. check the hostname, CA and certificate lifetimes.")
        }
        try Self.check(response, path: path)
        return data
    }

    private static func check(_ response: URLResponse, path: String) throws {
        guard let http = response as? HTTPURLResponse else { throw URLError(.badServerResponse) }
        switch http.statusCode {
        case 200...299: return
        case 404: throw RemoteError("endpoint unavailable. check the seedctl version and address.")
        case 413: throw RemoteError("choose a .torrent file under 8 MiB.")
        case 503 where path.hasSuffix("/enqueue"):
            throw RemoteError("tmweb is offline or busy. try again in a moment.")
        case 504: throw RemoteError("the tracker took too long to respond. try again.")
        case 400 where path.hasSuffix("/enqueue"), 422 where path.hasSuffix("/enqueue"):
            throw RemoteError("could not load this release. check the destination or try another entry.")
        case 400, 422: throw RemoteError("seedctl rejected the request. check the file and destination.")
        case 502, 503: throw RemoteError("seedctl could not reach rTorrent or complete the command.")
        default: throw RemoteError("seedctl returned HTTP \(http.statusCode).")
        }
    }

    func followTransfers(_ receive: @MainActor (Snapshot) -> Void) async throws {
        let path = "v1/transfers/stream"
        var request = URLRequest(url: server.appending(path: path))
        request.setValue("text/event-stream", forHTTPHeaderField: "Accept")
        // AsyncBytes must receive the delegate explicitly for private CA and
        // client identity challenges, even with a session delegate installed.
        let (bytes, response) = try await events.bytes(for: request, delegate: authentication)
        defer { bytes.task.cancel() }
        try Self.check(response, path: path)
        guard response.mimeType == "text/event-stream" else { throw URLError(.badServerResponse) }
        var stream = TransferStream()
        for try await line in bytes.lines {
            try Task.checkCancellation()
            if let snapshot = try stream.consume(line) { await receive(snapshot) }
        }
        throw URLError(.networkConnectionLost)
    }

    func snapshot() async throws -> Snapshot {
        try Self.decode(Snapshot.self, from: await request("v1/transfers"))
    }

    func setRunning(_ transfer: Transfer, _ running: Bool) async throws {
        let action = running ? "start" : "stop"
        _ = try await request("v1/torrents/\(transfer.hash)/\(action)", post: true)
    }

    func disk() async throws -> DiskUsage {
        try Self.decode(DiskUsage.self, from: await request("v1/disk"))
    }

    static let pageSize = 50

    func feed(_ text: String, _ filter: FeedFilter, source: FeedSelection, offset: Int, sort: FeedSort) async throws -> FeedPage {
        try Self.decode(FeedPage.self, from: await request("v1/items", query: sort.query.merging([
            "q": text, "enqueued_filter": filter.rawValue,
            "source": source.url, "feed": source.name,
            "limit": String(Self.pageSize), "offset": String(offset)
        ]) { _, value in value }))
    }

    func directories(_ root: String, sub: String) async throws -> [String] {
        struct Listing: Decodable { let dirs: [String] }
        return try Self.decode(Listing.self, from: await request("v1/dirs", query: [
            "root": root, "sub": sub
        ])).dirs
    }

    func layout(_ item: FeedItem) async throws -> TorrentLayout {
        try Self.decode(TorrentLayout.self, from: await request("v1/items/\(item.id)/layout", post: true))
    }

    func enqueue(_ item: FeedItem, root: String, sub: String, create: Bool = false) async throws -> Bool {
        struct Result: Decodable { let added: Bool }
        return try Self.decode(Result.self, from: await request("v1/items/\(item.id)/enqueue",
            query: ["root": root, "sub": sub, "create": create ? "1" : "0"], post: true)).added
    }

    func add(_ file: Data, root: String, sub: String) async throws -> Bool {
        struct Result: Decodable { let added: Bool }
        return try Self.decode(Result.self, from: await request("v1/import",
            query: ["root": root, "sub": sub], post: true, file: file)).added
    }
}

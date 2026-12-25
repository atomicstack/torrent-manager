import XCTest
@testable import SeedRemote

final class ClientTests: XCTestCase {
    func testPrivateDeliveryIsConsumedOnce() throws {
        let directory = URL.temporaryDirectory.appending(path: UUID().uuidString)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let file = directory.appending(path: "seed-pairing.json")
        let profile = Profile(server: "https://example.invalid", ca: Data(), identity: Data())
        let pairing = Pairing(profile: profile, password: "example")
        try JSONEncoder().encode(pairing).write(to: file)
        XCTAssertEqual(try Pairing.takeDelivery(from: directory)?.profile.server, profile.server)
        XCTAssertNil(try Pairing.takeDelivery(from: directory))
        try Data("invalid".utf8).write(to: file)
        XCTAssertThrowsError(try Pairing.takeDelivery(from: directory))
        XCTAssertFalse(FileManager.default.fileExists(atPath: file.path))
    }

    func testCustomTrustIsScopedToOneExpandedHost() throws {
        let ats = try XCTUnwrap(Bundle.main.object(forInfoDictionaryKey: "NSAppTransportSecurity") as? [String: Any])
        XCTAssertNil(ats["NSAllowsArbitraryLoads"])
        let domains = try XCTUnwrap(ats["NSExceptionDomains"] as? [String: [String: Bool]])
        XCTAssertEqual(domains.count, 1)
        let host = try XCTUnwrap(domains.keys.first)
        XCTAssertTrue(host.contains("."))
        XCTAssertFalse(host.contains("$"))
        XCTAssertEqual(domains[host], ["NSExceptionAllowsInsecureHTTPLoads": true])
    }

    func testDateSortAcrossStatesAndUnknownDates() {
        func row(_ name: String, _ time: TimeInterval?, _ running: Bool) -> Transfer {
            Transfer(hash: name, name: name, directory: "/", running: running, complete: false,
                     size: 1, completed: 0, down: 0, up: 0, addedAt: time)
        }
        let rows = [row("a", nil, true), row("b", 1, true), row("d", 3, false), row("c", 3, true)]
        XCTAssertEqual(rows.sorted(by: TransferSort.added.before).map(\.name), ["c", "d", "b", "a"])
        XCTAssertEqual(rows.sorted(by: TransferSort.name.before).map(\.name), ["a", "b", "c", "d"])
    }

    func testCompletionRefreshesWithoutTabChange() throws {
        var stream = TransferStream()
        let row = #"{"hash":"A","name":"example","directory":"/tv","running":true,"complete":false,"size":2,"completed":1,"down":1,"up":0}"#
        let finished = row.replacingOccurrences(of: "false", with: "true")
        let other = row.replacingOccurrences(of: "A", with: "B")
        let initial = try XCTUnwrap(stream.consume(#"data: {"roots":["tv"],"transfers":[\#(row),\#(other)]}"#))
        XCTAssertEqual(initial.transfers.map(\.status), ["downloading", "downloading"])
        XCTAssertNil(try stream.consume(": keepalive"))
        let next = try XCTUnwrap(stream.consume(#"data: {"transfers":[\#(finished)]}"#))
        XCTAssertEqual(next.transfers.first { $0.hash == "A" }?.status, "seeding")
        XCTAssertEqual(next.roots, ["tv"])
        XCTAssertEqual(next.transfers.count, 2)
        let removed = try stream.consume(#"data: {"transfers":[],"removed":["B"]}"#)
        XCTAssertEqual(removed?.transfers.map(\.hash), ["A"])
        let reconnected = try stream.consume(#"data: {"roots":[],"transfers":[]}"#)
        XCTAssertEqual(reconnected?.transfers.count, 0)
        var fresh = TransferStream()
        XCTAssertThrowsError(try fresh.consume(#"data: {"transfers":[]}"#))
    }

    func testZeroRate() {
        XCTAssertEqual(bytes(0), "0 B")
    }

    func testOriginOnly() throws {
        func endpoint(_ server: String) throws -> URL {
            try Profile(server: server, ca: Data(), identity: Data()).endpoint()
        }
        XCTAssertEqual(try endpoint("https://seed.example:18443/").port, 18443)
        for url in ["http://seed", "https://", "https://user@seed", "https://seed/path",
                    "https://seed?query", "https://seed#fragment", "https://seed:99999"] {
            XCTAssertThrowsError(try endpoint(url), url)
        }
    }

    func testTransferSnapshot() throws {
        let data = Data(#"{"transfers":[{"hash":"ABC","name":"example","directory":"/tv","running":true,"complete":false,"size":8000000000,"completed":6000000000,"down":123,"up":0}],"roots":["tv"]}"#.utf8)
        let result = try Client.decode(Snapshot.self, from: data)
        XCTAssertEqual(result.roots, ["tv"])
        let item = try XCTUnwrap(result.transfers.first)
        XCTAssertEqual(item.progress, 0.75)
        XCTAssertEqual(item.status, "downloading")
    }

    func testPublicationSort() throws {
        XCTAssertTrue(FeedSort.relevance.query.isEmpty)
        XCTAssertEqual(FeedSort.published.query, ["sort_field": "published_at", "sort_dir": "desc"])
        let data = Data(#"{"id":42,"feed_name":"one","title":"example","first_seen_at":123,"published_at":100}"#.utf8)
        XCTAssertEqual(try Client.decode(FeedItem.self, from: data).publishedAt, 100)
    }

    func testFeedOmittedFields() throws {
        let data = Data(#"{"items":[{"id":42,"feed_name":"one","title":"example","first_seen_at":123,"link":"https://unused.invalid/"}]}"#.utf8)
        let page = try Client.decode(FeedPage.self, from: data)
        XCTAssertNil(page.total)
        XCTAssertNil(page.items.first?.enqueued)
        XCTAssertEqual(page.items.first?.feedName, "one")
        XCTAssertEqual(page.items.first?.firstSeenAt, 123)
    }

    func testDiskDecodeAndLevels() throws {
        let gib: Int64 = 1 << 30
        func usage(free: Int64) throws -> DiskUsage {
            try Client.decode(DiskUsage.self, from: Data(
                #"{"total_bytes":10000000000000,"free_bytes":\#(free),"checked_at":1700000000}"#.utf8))
        }
        let full = try usage(free: 4 * gib)
        XCTAssertEqual(full.totalBytes, 10_000_000_000_000)
        XCTAssertEqual(full.freeBytes, 4 * gib)
        XCTAssertEqual(full.checkedAt, 1_700_000_000)
        XCTAssertEqual(full.level, .crit)
        XCTAssertGreaterThan(full.usedFraction, 0.99)
        XCTAssertLessThanOrEqual(full.usedFraction, 1)
        XCTAssertEqual(try usage(free: 25 * gib - 1).level, .crit)
        XCTAssertEqual(try usage(free: 25 * gib).level, .warn)
        XCTAssertEqual(try usage(free: 100 * gib - 1).level, .warn)
        XCTAssertEqual(try usage(free: 100 * gib).level, .ok)
    }

    func testDiskFractionClamped() {
        XCTAssertEqual(DiskUsage(totalBytes: 100, freeBytes: 200, checkedAt: 0).usedFraction, 0)
        XCTAssertEqual(DiskUsage(totalBytes: 0, freeBytes: 0, checkedAt: 0).usedFraction, 0)
        XCTAssertEqual(DiskUsage(totalBytes: 100, freeBytes: -5, checkedAt: 0).usedFraction, 1)
        XCTAssertEqual(DiskUsage(totalBytes: 100, freeBytes: 25, checkedAt: 0).usedFraction, 0.75)
    }

    func testDiskFreshness() {
        let now = Date(timeIntervalSince1970: 1_700_000_000)
        func usage(age: TimeInterval, total: Int64 = 100) -> DiskUsage {
            DiskUsage(totalBytes: total, freeBytes: 10, checkedAt: now.timeIntervalSince1970 - age)
        }
        XCTAssertTrue(usage(age: 240).isUsable(at: now))
        XCTAssertFalse(usage(age: 360).isUsable(at: now))
        XCTAssertFalse(usage(age: 0, total: 0).isUsable(at: now))
    }
}

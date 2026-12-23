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

    func testFeedOmittedFields() throws {
        let data = Data(#"{"items":[{"id":42,"feed_name":"one","title":"example","first_seen_at":123,"link":"https://unused.invalid/"}]}"#.utf8)
        let page = try Client.decode(FeedPage.self, from: data)
        XCTAssertNil(page.total)
        XCTAssertNil(page.items.first?.enqueued)
        XCTAssertEqual(page.items.first?.feedName, "one")
        XCTAssertEqual(page.items.first?.firstSeenAt, 123)
    }
}

import XCTest
@testable import SeedRemote

final class ClientTests: XCTestCase {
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

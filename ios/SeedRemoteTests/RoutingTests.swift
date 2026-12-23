import XCTest
@testable import SeedRemote

final class RoutingTests: XCTestCase {
    func testCategoryComesFromFeed() throws {
        let data = Data(#"{"id":10,"feed_name":"one","title":"Show.S01E02","first_seen_at":0,"category":"movies"}"#.utf8)
        let item = try Client.decode(FeedItem.self, from: data)
        XCTAssertEqual(item.automaticRoot(in: ["movies", "tv"]), "movies")
        XCTAssertNil(item.automaticRoot(in: ["tv"]))
    }

    func testOlderServerCategoryAndFolders() throws {
        func legacy(_ feed: String) throws -> String? {
            let data = Data(#"{"id":10,"feed_name":"\#(feed)","title":"episode","first_seen_at":0}"#.utf8)
            return try Client.decode(FeedItem.self, from: data).automaticRoot(in: ["movies", "tv"])
        }
        XCTAssertEqual(try legacy("first - TV"), "tv")
        XCTAssertEqual(try legacy("second_movies"), "movies")
        XCTAssertNil(try legacy("movies and TV"))
        XCTAssertNil(try legacy("other"))
        XCTAssertEqual(TVRouting.seasonNumber("Season 03"), 3)
        XCTAssertEqual(TVRouting.seasonNumber("season10"), 10)
        XCTAssertNil(TVRouting.seasonNumber("season3.extra"))
    }

    func testTVFolderSelection() {
        let episode = TorrentLayout(name: "Example.S03E01.mkv", singleFile: true, files: [])
        let wrapper = TorrentLayout(name: "Example.S03.1080p", singleFile: false, files: ["03x01.mkv"])
        let flat = TorrentLayout(name: "Example", singleFile: false, files: ["Example.S03E01.mkv","Example.S03E02.mkv"])
        let pack = TorrentLayout(name: "Example", singleFile: false, files: ["Season 1/a.mkv", "Season 2/b.mkv"])
        func resolve(_ layout: TorrentLayout, _ rule: String? = nil, _ title: String = "Example.S03E01") -> String? {
            TVRouting.resolve(title: title, rule: rule, layout: layout, directories: ["Example"], prediction: nil)?.path
        }
        XCTAssertEqual(resolve(episode), "Example/season3")
        XCTAssertEqual(resolve(episode,"example.us"), "example.us/season3")
        XCTAssertEqual(resolve(wrapper,nil,"Example.S03"), "Example")
        XCTAssertEqual(resolve(flat,nil,"Example"), "Example/season3")
        XCTAssertEqual(resolve(pack,nil,"Example"), "Example")
        XCTAssertEqual(TVRouting.resolve(title: "X-Men.97.S01E02.1080p", rule: nil, layout: nil,
                                         directories: [], prediction: nil)?.path, "x-men.97/season1")
    }

    func testModelSuggestionsAreConstrained() {
        let pick = TVRouting.resolve(title: "The Bear - episode 4", rule: nil, layout: nil,
                                     directories: ["the.bear"], prediction: ShowPrediction(name: "The Bear", season: 2))
        XCTAssertEqual(pick?.path, "the.bear/season2")
        XCTAssertNil(TVRouting.resolve(title: "Unknown", rule: nil, layout: nil, directories: [],
                                       prediction: ShowPrediction(name: "../../escape", season: 4)))
        XCTAssertNil(TVRouting.resolve(title: "Unknown", rule: nil, layout: nil, directories: [], prediction: nil))
        XCTAssertEqual(TVRouting.resolve(title: "The.Bear.S02E04", rule: nil, layout: nil, directories: ["the.bear"],
                                         prediction: ShowPrediction(name: "unrelated", season: 9))?.path, "the.bear/season2")
    }
}

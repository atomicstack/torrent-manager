package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/atomicstack/torrent-manager/internal/api"
	"github.com/atomicstack/torrent-manager/internal/feed"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRun_PostItemMeta_RowExistsBeforeMetaUpdate pins the ordering invariant
// that meta-update calls (POST /v1/items/meta) must arrive AFTER the per-tick
// rss-snapshot upsert (POST /v1/items) for the matching item, otherwise the
// seedctl UPDATE finds zero rows and silently no-ops — the bug that left
// taskmaster s05e04 with NULL total_bytes / file_count / dir_count in items.db
// after the 2026-05-28 02:30 auto-enqueue, and the subsequent cache_hit fast
// path means it's never retried.
func TestRun_PostItemMeta_RowExistsBeforeMetaUpdate(t *testing.T) {
	feedXMLRaw, err := os.ReadFile("../../internal/feed/testdata/valid.xml")
	require.NoError(t, err)

	// build a real .torrent payload so torrent.Parse in processItem succeeds
	// and the postItemMeta branch actually runs.
	info := metainfo.Info{
		PieceLength: 16384,
		Pieces:      make([]byte, 20),
		Name:        "Severance.S02E01.1080p.WEB-DL.mkv",
		Length:      123_456_789,
	}
	infoBytes, err := bencode.Marshal(info)
	require.NoError(t, err)
	torrentBytes, err := bencode.Marshal(metainfo.MetaInfo{InfoBytes: infoBytes})
	require.NoError(t, err)

	var feedSrvURL string
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".torrent") {
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(torrentBytes)
			return
		}
		rewritten := strings.ReplaceAll(string(feedXMLRaw),
			"https://tracker.example/torrent/dl/",
			feedSrvURL+"/dl/")
		_, _ = w.Write([]byte(rewritten))
	}))
	defer feedSrv.Close()
	feedSrvURL = feedSrv.URL

	var (
		mu               sync.Mutex
		gotItemsUpsert   bool
		metaSeenBeforeItems bool
		metaCalls        int
	)
	seedctl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/torrents/"):
			http.Error(w, "nf", 404)
		case r.Method == "POST" && r.URL.Path == "/v1/torrents":
			_, _ = w.Write([]byte(`{"info_hash":"AABBCCDDEEFF00112233445566778899AABBCCDD","added":true}`))
		case r.Method == "POST" && r.URL.Path == "/v1/items":
			mu.Lock()
			gotItemsUpsert = true
			mu.Unlock()
			w.WriteHeader(200)
		case r.Method == "POST" && r.URL.Path == "/v1/items/meta":
			mu.Lock()
			if !gotItemsUpsert {
				metaSeenBeforeItems = true
			}
			metaCalls++
			mu.Unlock()
			w.WriteHeader(204)
		default:
			http.Error(w, "bad", 400)
		}
	}))
	defer seedctl.Close()

	cfg := Config{
		SeedctlURL: seedctl.URL,
		Feeds:      []Feed{{Name: "test-feed-a", URL: feedSrv.URL}},
		Roots:      Roots{TV: "/tv-root"},
		Shows: []feed.ShowRule{
			{Name: "severance", Regex: regexp.MustCompile(`(?i)Severance.*1080p`), Category: "tv", Directory: "severance"},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := Run(ctx, cfg, &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}})
	require.NoError(t, err)
	require.Equal(t, 1, res.Added, "expected the matched item to be enqueued")
	require.Equal(t, 1, metaCalls, "post_item_meta should have been called once for the matched item")
	assert.False(t, metaSeenBeforeItems,
		"items meta-update arrived BEFORE the items upsert — the UPDATE will hit zero rows and the row stays meta-less")
}

// TestRun_PostItemMeta_GuidlessFeedUsesLinkKey pins that the meta-update for
// an item from a feed with no <guid> (TrackerA-style: only a unique per-item
// <link>) is keyed exactly like the items upsert row — i.e. guid falls back
// to <link> in both places. before the fix the upsert used the link but the
// meta call sent the raw empty guid, seedctl answered 400 "feed_name and guid
// required", and every auto-enqueue from such a feed stayed meta-less.
func TestRun_PostItemMeta_GuidlessFeedUsesLinkKey(t *testing.T) {
	info := metainfo.Info{
		PieceLength: 16384,
		Pieces:      make([]byte, 20),
		Name:        "Severance.S02E01.1080p.WEB-DL.mkv",
		Length:      123_456_789,
	}
	infoBytes, err := bencode.Marshal(info)
	require.NoError(t, err)
	torrentBytes, err := bencode.Marshal(metainfo.MetaInfo{InfoBytes: infoBytes})
	require.NoError(t, err)

	const hash = "aabbccddeeff00112233445566778899aabbccdd"
	var feedSrvURL string
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/d.php" {
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(torrentBytes)
			return
		}
		// TrackerA shape: no <guid> and no <enclosure> — the unique per-item
		// <link> is both the identity and the torrent download url.
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><title>t</title>
<item>
  <title>Severance.S02E01.1080p.WEB-DL.DDP5.1.H.264-GROUP</title>
  <link>` + feedSrvURL + `/d.php?r=` + hash + `</link>
</item>
</channel></rss>`))
	}))
	defer feedSrv.Close()
	feedSrvURL = feedSrv.URL

	type key struct{ feed, guid string }
	var (
		mu       sync.Mutex
		upserted = map[key]bool{}
		metas    []api.ItemMetaRequest
		metaOK   int
	)
	seedctl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/torrents/"):
			http.Error(w, "nf", 404)
		case r.Method == "POST" && r.URL.Path == "/v1/torrents":
			_, _ = w.Write([]byte(`{"info_hash":"AABBCCDDEEFF00112233445566778899AABBCCDD","added":true}`))
		case r.Method == "POST" && r.URL.Path == "/v1/items":
			zr, err := gzip.NewReader(r.Body)
			require.NoError(t, err)
			var req api.ItemsUpsertRequest
			require.NoError(t, json.NewDecoder(zr).Decode(&req))
			mu.Lock()
			for _, it := range req.Items {
				upserted[key{it.FeedName, it.GUID}] = true
			}
			mu.Unlock()
			w.WriteHeader(200)
		case r.Method == "POST" && r.URL.Path == "/v1/items/meta":
			var req api.ItemMetaRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			mu.Lock()
			defer mu.Unlock()
			metas = append(metas, req)
			// mirror seedctl's setItemMeta validation.
			if req.FeedName == "" || req.GUID == "" {
				http.Error(w, "feed_name and guid required", 400)
				return
			}
			metaOK++
			w.WriteHeader(204)
		default:
			http.Error(w, "bad", 400)
		}
	}))
	defer seedctl.Close()

	cfg := Config{
		SeedctlURL: seedctl.URL,
		Feeds:      []Feed{{Name: "TrackerA (TV)", URL: feedSrv.URL}},
		Roots:      Roots{TV: "/tv-root"},
		Shows: []feed.ShowRule{
			{Name: "severance", Regex: regexp.MustCompile(`(?i)Severance.*1080p`), Category: "tv", Directory: "severance"},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := Run(ctx, cfg, &http.Client{})
	require.NoError(t, err)
	require.Equal(t, 1, res.Added, "expected the matched item to be enqueued")
	require.Len(t, metas, 1, "post_item_meta should have been called once")
	assert.Equal(t, feedSrvURL+"/d.php?r="+hash, metas[0].GUID,
		"meta guid must fall back to <link> like the items upsert does")
	assert.True(t, upserted[key{metas[0].FeedName, metas[0].GUID}],
		"meta request must target a row that the items upsert created")
	assert.Equal(t, 1, metaOK, "seedctl should accept the meta update")
}

// TestRun_HappyPath builds a fake rss server and a fake seedctl, points Run()
// at them, and asserts: matched item is POSTed, unmatched is skipped, dedup
// short-circuit on 200 from GET /v1/torrents/{hash}.
func TestRun_HappyPath(t *testing.T) {
	feedXMLRaw, err := os.ReadFile("../../internal/feed/testdata/valid.xml")
	require.NoError(t, err)

	// fakeTorrentBytes is a minimal stand-in — seedctl stub accepts anything.
	fakeTorrentBytes := []byte("fake-torrent-content")

	// feedSrv serves both the rss xml (with rewritten enclosure URLs) and torrent downloads.
	var feedSrvURL string
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "pass=abc", r.Header.Get("Cookie"))
		if strings.HasSuffix(r.URL.Path, ".torrent") {
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(fakeTorrentBytes)
			return
		}
		// rewrite enclosure URLs to point at this test server
		rewritten := strings.ReplaceAll(string(feedXMLRaw),
			"https://tracker.example/torrent/dl/",
			feedSrvURL+"/dl/")
		_, _ = w.Write([]byte(rewritten))
	}))
	defer feedSrv.Close()
	feedSrvURL = feedSrv.URL

	var posted []string
	seedctl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/torrents/"):
			// pretend none are present
			http.Error(w, "nf", 404)
		case r.Method == "POST" && r.URL.Path == "/v1/torrents":
			posted = append(posted, r.Header.Get("X-Info-Hash"))
			_, _ = w.Write([]byte(`{"info_hash":"X","added":true}`))
		default:
			http.Error(w, "bad", 400)
		}
	}))
	defer seedctl.Close()

	cfg := Config{
		SeedctlURL: seedctl.URL,
		Feeds:      []Feed{{Name: "test-feed-a", URL: feedSrv.URL, Cookie: "pass=abc"}},
		Roots:      Roots{TV: "/tv-root", Movies: "/movies-root"},
		Shows: []feed.ShowRule{
			{Name: "severance", Regex: regexp.MustCompile(`(?i)Severance.*1080p`), Category: "tv", Directory: "severance"},
		},
	}

	// 5s < 30s so the jitter sleep at the top of Run is skipped.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := Run(ctx, cfg, &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Matched)
	assert.Equal(t, 1, res.Added)
	require.Len(t, posted, 1)
	assert.Contains(t, posted[0], "AABBCCDDEEFF") // hash extracted from feed
}

// TestRun_DedupSkip verifies that when seedctl returns 200 for GET /v1/torrents/{hash}
// the item is not re-added.
func TestRun_DedupSkip(t *testing.T) {
	feedXML, err := os.ReadFile("../../internal/feed/testdata/valid.xml")
	require.NoError(t, err)

	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(feedXML)
	}))
	defer feedSrv.Close()

	var posted []string
	seedctl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/torrents/"):
			// pretend all are already present
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"status":"seeding"}`))
		case r.Method == "POST" && r.URL.Path == "/v1/torrents":
			posted = append(posted, r.Header.Get("X-Info-Hash"))
			_, _ = w.Write([]byte(`{"info_hash":"X","added":true}`))
		default:
			http.Error(w, "bad", 400)
		}
	}))
	defer seedctl.Close()

	cfg := Config{
		SeedctlURL: seedctl.URL,
		Feeds:      []Feed{{Name: "test-feed-a", URL: feedSrv.URL, Cookie: "pass=abc"}},
		Roots:      Roots{TV: "/tv-root"},
		Shows: []feed.ShowRule{
			{Name: "severance", Regex: regexp.MustCompile(`(?i)Severance.*1080p`), Category: "tv", Directory: "severance"},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := Run(ctx, cfg, &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Matched)
	assert.Equal(t, 1, res.Skipped) // dedup short-circuit
	assert.Equal(t, 0, res.Added)
	assert.Equal(t, 0, res.Errors)
	assert.Len(t, posted, 0) // no POST made
}

// TestRun_PerFeedCookieIsolation verifies that when two feeds are configured,
// only the feed with a cookie sends a Cookie header. the feed without a cookie
// must NOT send any Cookie header.
func TestRun_PerFeedCookieIsolation(t *testing.T) {
	feedXMLRaw, err := os.ReadFile("../../internal/feed/testdata/valid.xml")
	require.NoError(t, err)

	fakeTorrentBytes := []byte("fake-torrent-content")

	// cookieSrv: expects the Cookie header to be present.
	var cookieSrvURL string
	cookieSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "tracker_a=secret", r.Header.Get("Cookie"),
			"cookie feed should always send its cookie")
		if strings.HasSuffix(r.URL.Path, ".torrent") {
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(fakeTorrentBytes)
			return
		}
		rewritten := strings.ReplaceAll(string(feedXMLRaw),
			"https://tracker.example/torrent/dl/",
			cookieSrvURL+"/dl/")
		_, _ = w.Write([]byte(rewritten))
	}))
	defer cookieSrv.Close()
	cookieSrvURL = cookieSrv.URL

	// noCookieSrv: must NOT receive any Cookie header.
	var noCookieSrvURL string
	noCookieSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Cookie"),
			"no-cookie feed must not send a Cookie header")
		if strings.HasSuffix(r.URL.Path, ".torrent") {
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(fakeTorrentBytes)
			return
		}
		rewritten := strings.ReplaceAll(string(feedXMLRaw),
			"https://tracker.example/torrent/dl/",
			noCookieSrvURL+"/dl/")
		_, _ = w.Write([]byte(rewritten))
	}))
	defer noCookieSrv.Close()
	noCookieSrvURL = noCookieSrv.URL

	seedctl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/torrents/"):
			http.Error(w, "nf", 404)
		case r.Method == "POST" && r.URL.Path == "/v1/torrents":
			_, _ = w.Write([]byte(`{"info_hash":"X","added":true}`))
		default:
			http.Error(w, "bad", 400)
		}
	}))
	defer seedctl.Close()

	cfg := Config{
		SeedctlURL: seedctl.URL,
		Feeds: []Feed{
			{Name: "test-feed-a", URL: cookieSrv.URL, Cookie: "tracker_a=secret"},
			{Name: "test-feed-b", URL: noCookieSrv.URL, Cookie: ""},
		},
		Roots: Roots{TV: "/tv-root"},
		Shows: []feed.ShowRule{
			{Name: "severance", Regex: regexp.MustCompile(`(?i)Severance.*1080p`), Category: "tv", Directory: "severance"},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := Run(ctx, cfg, &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}})
	require.NoError(t, err)
	// both feeds match one item each, but they share the same hash → second feed's item
	// will be deduped by seedctl returning 200 on second query OR both get added.
	// what matters: matched=2 (one per feed), errors=0.
	assert.Equal(t, 2, res.Matched)
	assert.Equal(t, 0, res.Errors)
}

// TestRun_TvCategoryComputesSaveDir asserts that a tv category item with a valid
// SxxExx title produces the correct X-Save-Directory header on the POST.
func TestRun_TvCategoryComputesSaveDir(t *testing.T) {
	feedXMLRaw, err := os.ReadFile("../../internal/feed/testdata/valid.xml")
	require.NoError(t, err)

	fakeTorrentBytes := []byte("fake-torrent-content")

	var feedSrvURL string
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".torrent") {
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(fakeTorrentBytes)
			return
		}
		rewritten := strings.ReplaceAll(string(feedXMLRaw),
			"https://tracker.example/torrent/dl/",
			feedSrvURL+"/dl/")
		_, _ = w.Write([]byte(rewritten))
	}))
	defer feedSrv.Close()
	feedSrvURL = feedSrv.URL

	var capturedSaveDir string
	seedctl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/torrents/"):
			http.Error(w, "nf", 404)
		case r.Method == "POST" && r.URL.Path == "/v1/torrents":
			capturedSaveDir = r.Header.Get("X-Save-Directory")
			_, _ = w.Write([]byte(`{"info_hash":"X","added":true}`))
		default:
			http.Error(w, "bad", 400)
		}
	}))
	defer seedctl.Close()

	cfg := Config{
		SeedctlURL: seedctl.URL,
		Feeds:      []Feed{{Name: "test-feed-a", URL: feedSrv.URL}},
		Roots:      Roots{TV: "/tv-root"},
		Shows: []feed.ShowRule{
			{Name: "severance", Regex: regexp.MustCompile(`(?i)Severance.*1080p`), Category: "tv", Directory: "severance"},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := Run(ctx, cfg, &http.Client{})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Added)
	assert.Equal(t, "/tv-root/severance/season2", capturedSaveDir)
}

// TestRun_MoviesCategoryUsesMoviesRoot asserts that a movies category item
// gets the movies root as its X-Save-Directory.
func TestRun_MoviesCategoryUsesMoviesRoot(t *testing.T) {
	feedXMLRaw, err := os.ReadFile("../../internal/feed/testdata/valid.xml")
	require.NoError(t, err)

	fakeTorrentBytes := []byte("fake-torrent-content")

	var feedSrvURL string
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".torrent") {
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(fakeTorrentBytes)
			return
		}
		rewritten := strings.ReplaceAll(string(feedXMLRaw),
			"https://tracker.example/torrent/dl/",
			feedSrvURL+"/dl/")
		_, _ = w.Write([]byte(rewritten))
	}))
	defer feedSrv.Close()
	feedSrvURL = feedSrv.URL

	var capturedSaveDir string
	seedctl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/torrents/"):
			http.Error(w, "nf", 404)
		case r.Method == "POST" && r.URL.Path == "/v1/torrents":
			capturedSaveDir = r.Header.Get("X-Save-Directory")
			_, _ = w.Write([]byte(`{"info_hash":"X","added":true}`))
		default:
			http.Error(w, "bad", 400)
		}
	}))
	defer seedctl.Close()

	cfg := Config{
		SeedctlURL: seedctl.URL,
		Feeds:      []Feed{{Name: "test-feed-a", URL: feedSrv.URL}},
		Roots:      Roots{TV: "/tv-root", Movies: "/movies-root"},
		Shows: []feed.ShowRule{
			// match the severance item but treat it as a movie for this test
			{Name: "severance", Regex: regexp.MustCompile(`(?i)Severance.*1080p`), Category: "movies"},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := Run(ctx, cfg, &http.Client{})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Added)
	assert.Equal(t, "/movies-root", capturedSaveDir)
}

// TestRun_ObserveMode verifies that in observe mode the pipeline does NOT
// touch the torrent download URL and does NOT call seedctl at all — it only
// logs what it would do. Matched items are still counted.
func TestRun_ObserveMode(t *testing.T) {
	feedXML, err := os.ReadFile("../../internal/feed/testdata/valid.xml")
	require.NoError(t, err)

	var torrentDownloadHits int32
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".torrent") {
			torrentDownloadHits++
			http.Error(w, "must not be called", 500)
			return
		}
		_, _ = w.Write(feedXML)
	}))
	defer feedSrv.Close()

	var pipelineHits int32 // torrent-pipeline hits (excludes /v1/items snapshot upsert)
	seedctl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// the per-tick items upsert is unrelated to the torrent pipeline; allow it.
		if r.URL.Path == "/v1/items" {
			w.WriteHeader(200)
			return
		}
		pipelineHits++
		http.Error(w, "must not be called", 500)
	}))
	defer seedctl.Close()

	cfg := Config{
		Mode:       ModeObserve,
		SeedctlURL: seedctl.URL,
		Feeds:      []Feed{{Name: "obs-feed", URL: feedSrv.URL, Cookie: "pass=abc"}},
		Roots:      Roots{TV: "/tv-root"},
		Shows: []feed.ShowRule{
			{Name: "severance", Regex: regexp.MustCompile(`(?i)Severance.*1080p`), Category: "tv", Directory: "severance"},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := Run(ctx, cfg, &http.Client{})
	require.NoError(t, err)
	assert.Greater(t, res.Matched, 0, "should still recognise matches")
	assert.Equal(t, 0, res.Queried, "must not query seedctl in observe mode")
	assert.Equal(t, 0, res.Added)
	assert.Zero(t, torrentDownloadHits, "must not download torrent bytes in observe mode")
	assert.Zero(t, pipelineHits, "must not touch torrent pipeline in observe mode")
}

// TestRun_FetchMode verifies that fetch mode performs the dedup-check against
// seedctl but NEVER POSTs a torrent. Torrent bytes ARE downloaded so the hash
// can be computed when the feed doesn't supply one.
func TestRun_FetchMode(t *testing.T) {
	feedXMLRaw, err := os.ReadFile("../../internal/feed/testdata/valid.xml")
	require.NoError(t, err)

	var feedSrvURL string
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".torrent") {
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write([]byte("fake-torrent-content"))
			return
		}
		rewritten := strings.ReplaceAll(string(feedXMLRaw),
			"https://tracker.example/torrent/dl/",
			feedSrvURL+"/dl/")
		_, _ = w.Write([]byte(rewritten))
	}))
	defer feedSrv.Close()
	feedSrvURL = feedSrv.URL

	var gets, posts int32
	seedctl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/torrents/"):
			gets++
			http.Error(w, "nf", 404) // not yet present
		case r.Method == "POST" && r.URL.Path == "/v1/items":
			// per-tick rss snapshot upsert — unrelated to the torrent pipeline.
			w.WriteHeader(200)
		case r.Method == "POST":
			posts++
			http.Error(w, "must not POST in fetch mode", 500)
		default:
			http.Error(w, "bad", 400)
		}
	}))
	defer seedctl.Close()

	cfg := Config{
		Mode:       ModeFetch,
		SeedctlURL: seedctl.URL,
		Feeds:      []Feed{{Name: "fetch-feed", URL: feedSrv.URL, Cookie: "pass=abc"}},
		Roots:      Roots{TV: "/tv-root"},
		Shows: []feed.ShowRule{
			{Name: "severance", Regex: regexp.MustCompile(`(?i)Severance.*1080p`), Category: "tv", Directory: "severance"},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := Run(ctx, cfg, &http.Client{})
	require.NoError(t, err)
	assert.Greater(t, res.Matched, 0)
	assert.Equal(t, res.Matched, res.Queried, "fetch mode must dedup-check every matched item")
	assert.Equal(t, 0, res.Added)
	assert.Greater(t, gets, int32(0), "seedctl GET must be called")
	assert.Zero(t, posts, "seedctl POST must NOT be called in fetch mode")
}

// TestRun_TitleExtractStripsWrapper: with a feed-level title_extract regex,
// a wrapped title that the show regex would otherwise reject must match after
// the extract step.
func TestRun_TitleExtractStripsWrapper(t *testing.T) {
	rss := `<?xml version="1.0"?><rss version="2.0"><channel><title>x</title><link>http://x</link>` +
		`<description>x</description>` +
		`<item><title> File: Last.Week.Tonight.With.John.Oliver.S13E12.REPACK.1080p.HMAX.WEB-DL.mkv Thread: Last Week Tonight - Season 13</title>` +
		`<link>https://tracker.example/d.php?r=aabbccdd</link></item>` +
		`</channel></rss>`
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(rss))
	}))
	defer feedSrv.Close()

	// regex with the user's typical anchored shape — fails on the wrapped title
	rule := feed.ShowRule{
		Name:      "last week tonight",
		Regex:     regexp.MustCompile(`(?i)^last.week.tonight.*1080p.*$`),
		Category:  "tv",
		Directory: "last.week.tonight",
	}
	extract := regexp.MustCompile(`^\s*File:\s+(.+?)\s+Thread:`)

	cfg := Config{
		Mode:       ModeObserve,
		SeedctlURL: "http://127.0.0.1:1",
		Feeds:      []Feed{{Name: "TrackerA (TV)", URL: feedSrv.URL, TitleExtract: extract}},
		Roots:      Roots{TV: "/tv-root"},
		Shows:      []feed.ShowRule{rule},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := Run(ctx, cfg, &http.Client{})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Matched, "wrapped title should match after title_extract")
}

// TestRun_TitleExtractMissFallsBackToRaw: an item whose title doesn't match
// the extract pattern is still passed through to the matcher as-is.
func TestRun_TitleExtractMissFallsBackToRaw(t *testing.T) {
	rss := `<?xml version="1.0"?><rss version="2.0"><channel><title>x</title><link>http://x</link>` +
		`<description>x</description>` +
		`<item><title>Bobs.Burgers.S16E14.1080p.WEB.h264-EDITH.mkv</title>` +
		`<link>https://tracker.example/d.php?r=aabbccdd</link></item>` +
		`</channel></rss>`
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(rss))
	}))
	defer feedSrv.Close()

	rule := feed.ShowRule{
		Name:      "bob burger",
		Regex:     regexp.MustCompile(`(?i)bobs.burgers.*1080`),
		Category:  "tv",
		Directory: "bobs.burgers",
	}
	// extract pattern won't match this title — fallback to raw must let the
	// rule still hit.
	extract := regexp.MustCompile(`^\s*File:\s+(.+?)\s+Thread:`)

	cfg := Config{
		Mode:       ModeObserve,
		SeedctlURL: "http://127.0.0.1:1",
		Feeds:      []Feed{{Name: "clean-feed", URL: feedSrv.URL, TitleExtract: extract}},
		Roots:      Roots{TV: "/tv-root"},
		Shows:      []feed.ShowRule{rule},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := Run(ctx, cfg, &http.Client{})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Matched, "unwrapped title should still match when extract misses")
}

// TestRun_FeedLogsUseName verifies that when a named feed fails to fetch,
// the error log record carries the feed's Name rather than the raw URL.
func TestRun_FeedLogsUseName(t *testing.T) {
	// feed server always returns 500 so feed.Fetch fails
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "internal error", http.StatusInternalServerError)
	}))
	defer feedSrv.Close()

	// capture slog output into a buffer
	var buf bytes.Buffer
	handler := slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError})
	orig := slog.Default()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() { slog.SetDefault(orig) })

	cfg := Config{
		SeedctlURL: "http://127.0.0.1:1", // unreachable; never reached
		Feeds:      []Feed{{Name: "my-named-feed", URL: feedSrv.URL}},
		Shows:      []feed.ShowRule{},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := Run(ctx, cfg, &http.Client{})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Errors)

	logged := buf.String()
	assert.Contains(t, logged, "my-named-feed", "error log should contain the feed name")
	assert.NotContains(t, logged, feedSrv.URL, "error log should not contain the raw URL when a name is set")
}

// TestPostItems_PostsBatch verifies that postItems serialises the request body
// as json, gzip-encodes it, and POSTs it to /v1/items with the right headers.
func TestPostItems_PostsBatch(t *testing.T) {
	var got api.ItemsUpsertRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/items" {
			http.Error(w, "404", 404)
			return
		}
		if r.Method != "POST" {
			http.Error(w, "405", 405)
			return
		}
		require.Equal(t, "application/json", r.Header.Get("Content-Type"))
		require.Equal(t, "gzip", r.Header.Get("Content-Encoding"))
		zr, err := gzip.NewReader(r.Body)
		require.NoError(t, err)
		defer zr.Close()
		require.NoError(t, json.NewDecoder(zr).Decode(&got))
		w.WriteHeader(200)
	}))
	defer srv.Close()
	err := postItems(context.Background(), srv.Client(), srv.URL, []api.ItemRecord{
		{FeedName: "TrackerA (TV)", GUID: "g1", Title: "Foo"},
	})
	require.NoError(t, err)
	require.Len(t, got.Items, 1)
	assert.Equal(t, "g1", got.Items[0].GUID)
}

// TestPostItems_EmptyIsNoOp confirms postItems short-circuits on an empty
// batch and never touches the network.
func TestPostItems_EmptyIsNoOp(t *testing.T) {
	// a nil http.Client would crash on a real call; this proves we short-circuit.
	err := postItems(context.Background(), nil, "http://invalid.invalid", nil)
	require.NoError(t, err)
}

// TestBootstrapFromExport_PopulatesCache verifies that the cache-bootstrap
// helper hits /v1/items/export, decodes the items list, and produces a
// hashcache.Entry slice with items lacking an info_hash skipped.
func TestBootstrapFromExport_PopulatesCache(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/items/export" {
			http.Error(w, "404", 404)
			return
		}
		body := api.ItemsListResponse{Items: []api.ItemRecord{
			{FeedName: "f", GUID: "1", Title: "Foo S01E01", InfoHash: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", FirstSeenAt: 1, LastSeenAt: 1},
			{FeedName: "f", GUID: "2", Title: "Bar", InfoHash: "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB", FirstSeenAt: 1, LastSeenAt: 1},
			// an item without info_hash must be skipped — these have no dedup value.
			{FeedName: "f", GUID: "3", Title: "Hashless", FirstSeenAt: 1, LastSeenAt: 1},
		}}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}))
	defer srv.Close()

	got, err := bootstrapFromExport(context.Background(), srv.Client(), srv.URL)
	require.NoError(t, err)
	require.Len(t, got, 2, "hashless items must be skipped")
	assert.Equal(t, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", got[0].Hash)
	assert.Equal(t, "Foo S01E01", got[0].Name)
}

// TestBootstrapFromExport_StatusNon200 verifies that a non-200 response from
// the export endpoint produces an error rather than a silent empty slice.
func TestBootstrapFromExport_StatusNon200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	_, err := bootstrapFromExport(context.Background(), srv.Client(), srv.URL)
	require.Error(t, err)
}

func TestRun_SnapshotPublishesRSSDate(t *testing.T) {
	rss := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<rss version="2.0"><channel><title>demo</title>
  <item><guid>a</guid><title>one</title><pubDate>Wed, 23 Dec 2026 10:30:00 +0200</pubDate></item>
  <item><guid>b</guid><title>two</title></item></channel></rss>`))
	}))
	defer rss.Close()
	var snapshot struct {
		Items []struct {
			Published int64 `json:"published_at"`
		} `json:"items"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reader, err := gzip.NewReader(r.Body)
		if !assert.NoError(t, err) {
			w.WriteHeader(400)
			return
		}
		defer reader.Close()
		assert.NoError(t, json.NewDecoder(reader).Decode(&snapshot))
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := Run(ctx, Config{Mode: ModeObserve, SeedctlURL: server.URL, Feeds: []Feed{{Name: "example", URL: rss.URL}}}, server.Client())
	require.NoError(t, err)
	require.Len(t, snapshot.Items, 2)
	assert.Equal(t, time.Date(2026, 12, 23, 8, 30, 0, 0, time.UTC).Unix(), snapshot.Items[0].Published)
	assert.Zero(t, snapshot.Items[1].Published)
}

// TestRun_RefusedEnqueueIsSkippedNotAdded: seedctl answers added:false when
// it declines an auto enqueue (the torrent is already loaded, or it was
// downloaded before and removed since). that is a skip, not an add, and no
// meta is posted for it.
func TestRun_RefusedEnqueueIsSkippedNotAdded(t *testing.T) {
	feedXMLRaw, err := os.ReadFile("../../internal/feed/testdata/valid.xml")
	require.NoError(t, err)
	infoBytes, err := bencode.Marshal(metainfo.Info{
		PieceLength: 16384, Pieces: make([]byte, 20),
		Name: "Severance.S02E01.1080p.WEB-DL.mkv", Length: 123_456_789,
	})
	require.NoError(t, err)
	torrentBytes, err := bencode.Marshal(metainfo.MetaInfo{InfoBytes: infoBytes})
	require.NoError(t, err)

	var feedSrvURL string
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".torrent") {
			_, _ = w.Write(torrentBytes)
			return
		}
		_, _ = w.Write([]byte(strings.ReplaceAll(string(feedXMLRaw),
			"https://tracker.example/torrent/dl/", feedSrvURL+"/dl/")))
	}))
	defer feedSrv.Close()
	feedSrvURL = feedSrv.URL

	var mu sync.Mutex
	posts, metaCalls := 0, 0
	seedctl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/torrents/"):
			http.Error(w, "nf", 404)
		case r.Method == "POST" && r.URL.Path == "/v1/torrents":
			posts++
			_, _ = w.Write([]byte(`{"info_hash":"AABBCCDDEEFF00112233445566778899AABBCCDD","added":false}`))
		case r.Method == "POST" && r.URL.Path == "/v1/items":
			w.WriteHeader(200)
		case r.Method == "POST" && r.URL.Path == "/v1/items/meta":
			metaCalls++
			w.WriteHeader(204)
		default:
			http.Error(w, "bad", 400)
		}
	}))
	defer seedctl.Close()

	cfg := Config{
		SeedctlURL: seedctl.URL,
		Feeds:      []Feed{{Name: "test-feed-a", URL: feedSrv.URL}},
		Roots:      Roots{TV: "/tv-root"},
		Shows: []feed.ShowRule{
			{Name: "severance", Regex: regexp.MustCompile(`(?i)Severance.*1080p`), Category: "tv", Directory: "severance"},
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := Run(ctx, cfg, &http.Client{})
	require.NoError(t, err)
	assert.Equal(t, 1, posts, "the enqueue was attempted")
	assert.Zero(t, res.Added)
	assert.Equal(t, 1, res.Skipped)
	assert.Zero(t, res.Errors)
	assert.Zero(t, metaCalls)
}

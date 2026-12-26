package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/atomicstack/torrent-manager/internal/api"
	"github.com/atomicstack/torrent-manager/internal/itemsdb"
	"github.com/atomicstack/torrent-manager/internal/rtorrent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func listStub(list func() ([]rtorrent.TorrentMetadata, error)) *stubClient {
	return &stubClient{list: list}
}

func hashesIn(hashes ...string) func() ([]rtorrent.TorrentMetadata, error) {
	return func() ([]rtorrent.TorrentMetadata, error) {
		out := make([]rtorrent.TorrentMetadata, 0, len(hashes))
		for _, h := range hashes {
			out = append(out, rtorrent.TorrentMetadata{Hash: h})
		}
		return out, nil
	}
}

func removedAt(t *testing.T, db *itemsdb.DB, hash string) time.Time {
	t.Helper()
	hist, err := db.History(context.Background(), hash)
	require.NoError(t, err)
	require.NotEmpty(t, hist)
	return hist[0].RemovedAt
}

// a hash missing from rtorrent is only closed on the second consecutive
// check, so a torrent loaded between the two reads is never mis-marked.
func TestRemovalDetector_ClosesAfterTwoMisses(t *testing.T) {
	ctx := context.Background()
	db := completionsDB(t, "KEEP", "GONE")
	at := time.Unix(1_760_000_000, 0)
	d := &removalDetector{c: listStub(hashesIn("KEEP", "UNRELATED")), items: db, now: func() time.Time { return at }}

	d.checkOnce(ctx)
	assert.True(t, removedAt(t, db, "GONE").IsZero(), "one miss is not enough")
	d.checkOnce(ctx)
	assert.Equal(t, at.Unix(), removedAt(t, db, "GONE").Unix())
	assert.True(t, removedAt(t, db, "KEEP").IsZero())
}

func TestRemovalDetector_ReappearingResetsTheCount(t *testing.T) {
	ctx := context.Background()
	db := completionsDB(t, "FLAP")
	present := false
	d := &removalDetector{c: listStub(func() ([]rtorrent.TorrentMetadata, error) {
		if present {
			return hashesIn("FLAP")()
		}
		return hashesIn("OTHER")()
	}), items: db, now: time.Now}

	d.checkOnce(ctx) // miss 1
	present = true
	d.checkOnce(ctx) // back
	present = false
	d.checkOnce(ctx) // miss 1 again
	assert.True(t, removedAt(t, db, "FLAP").IsZero())
	d.checkOnce(ctx) // miss 2
	assert.False(t, removedAt(t, db, "FLAP").IsZero())
}

// rtorrent being down, or answering with no torrents at all, says nothing
// about what was deleted.
func TestRemovalDetector_IgnoresUnusableListings(t *testing.T) {
	ctx := context.Background()
	for name, list := range map[string]func() ([]rtorrent.TorrentMetadata, error){
		"error": func() ([]rtorrent.TorrentMetadata, error) { return nil, errors.New("scgi: connection refused") },
		"empty": hashesIn(),
	} {
		t.Run(name, func(t *testing.T) {
			db := completionsDB(t, "AAAA")
			d := &removalDetector{c: listStub(list), items: db, now: time.Now}
			d.checkOnce(ctx)
			d.checkOnce(ctx)
			d.checkOnce(ctx)
			assert.True(t, removedAt(t, db, "AAAA").IsZero())
		})
	}
}

func postTorrentAs(t *testing.T, h http.Handler, hash, source string) api.AddTorrentResponse {
	t.Helper()
	req := httptest.NewRequest("POST", "/v1/torrents", strings.NewReader("fake-bytes"))
	req.Header.Set("X-Info-Hash", hash)
	req.Header.Set(api.HeaderEnqueueSource, source)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var out api.AddTorrentResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
	return out
}

// tmgr must never bring back something that was downloaded and then
// deleted; a person re-adding it by hand starts a second round.
func TestPostTorrent_OnlyManualStartsASecondRound(t *testing.T) {
	ctx := context.Background()
	hash := "DEADBEEF" + strings.Repeat("0", 32)
	db := completionsDB(t, hash)
	require.NoError(t, db.MarkRemoved(ctx, hash, time.Now()))

	loads := 0
	h := newHandler(&stubClient{
		status: func(string) (api.TorrentStatus, error) { return api.TorrentStatus{}, rtorrent.ErrNotFound },
		load:   func(_ []byte, got, _ string) (string, error) { loads++; return got, nil },
	}, db, nil, nil)

	auto := postTorrentAs(t, h, hash, api.EnqueueSourceAuto)
	assert.False(t, auto.Added)
	assert.Zero(t, loads, "refused before rtorrent is touched")
	hist, err := db.History(ctx, hash)
	require.NoError(t, err)
	assert.Len(t, hist, 1)

	manual := postTorrentAs(t, h, hash, api.EnqueueSourceManual)
	assert.True(t, manual.Added)
	assert.Equal(t, 1, loads)
	hist, err = db.History(ctx, hash)
	require.NoError(t, err)
	require.Len(t, hist, 2)
	assert.Equal(t, itemsdb.SourceManual, hist[0].Source)
	assert.True(t, hist[0].RemovedAt.IsZero())
}

func TestEnqueueHistoryRoute(t *testing.T) {
	ctx := context.Background()
	db := completionsDB(t)
	t0 := time.Unix(1_700_000_000, 0)
	require.NoError(t, db.Upsert(ctx, []itemsdb.Item{{FeedName: "f", GUID: "1", Title: "film", InfoHash: "AAAA", FirstSeenAt: t0, LastSeenAt: t0}}))
	require.NoError(t, db.RecordEnqueue(ctx, itemsdb.Enqueue{InfoHash: "AAAA", SaveDir: "/t/one", Source: itemsdb.SourceAuto, EnqueuedAt: t0}))
	_, err := db.MarkCompleted(ctx, "AAAA", "film", t0.Add(time.Hour))
	require.NoError(t, err)
	require.NoError(t, db.MarkRemoved(ctx, "AAAA", t0.Add(2*time.Hour)))
	require.NoError(t, db.RecordEnqueue(ctx, itemsdb.Enqueue{InfoHash: "AAAA", SaveDir: "/t/two", Source: itemsdb.SourceManual, EnqueuedAt: t0.Add(3 * time.Hour)}))
	h := newHandler(&stubClient{}, db, nil, nil)

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/v1/enqueues?hash=aaaa", nil))
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var out api.EnqueueHistoryResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
	require.Len(t, out.Rounds, 2)
	assert.Equal(t, api.EnqueueRecord{
		ID: out.Rounds[0].ID, InfoHash: "AAAA", SaveDir: "/t/two", Source: "manual", EnqueuedAt: t0.Add(3 * time.Hour).Unix(),
	}, out.Rounds[0])
	assert.Equal(t, api.EnqueueRecord{
		ID: out.Rounds[1].ID, InfoHash: "AAAA", SaveDir: "/t/one", Source: "auto", EnqueuedAt: t0.Unix(),
		CompletedAt: t0.Add(time.Hour).Unix(), RemovedAt: t0.Add(2 * time.Hour).Unix(),
	}, out.Rounds[1])

	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/v1/enqueues", nil))
	assert.Equal(t, http.StatusBadRequest, rr.Code)

	// the items listing carries the summary the ui needs for its badge.
	require.NoError(t, db.MarkRemoved(ctx, "AAAA", t0.Add(4*time.Hour)))
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/v1/items?enqueued_filter=all", nil))
	require.Equal(t, http.StatusOK, rr.Code)
	var items api.ItemsListResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &items))
	require.Len(t, items.Items, 1)
	assert.False(t, items.Items[0].Enqueued)
	assert.Equal(t, 2, items.Items[0].Downloads)
	assert.Equal(t, t0.Add(4*time.Hour).Unix(), items.Items[0].RemovedAt)
}

// a torrent seedctl believes removed that is listed by rtorrent again (it
// was re-added by hand in rutorrent) gets a new open round, so the ui stops
// offering to download it.
func TestRemovalDetector_ReopensWhatIsBackInRtorrent(t *testing.T) {
	ctx := context.Background()
	db := completionsDB(t, "BACK", "KEEP")
	require.NoError(t, db.MarkRemoved(ctx, "BACK", time.Unix(1_000, 0)))
	at := time.Unix(1_760_000_000, 0)
	d := &removalDetector{c: listStub(func() ([]rtorrent.TorrentMetadata, error) {
		return []rtorrent.TorrentMetadata{
			{Hash: "KEEP"}, {Hash: "BACK", Directory: "/t/movies/back"}, {Hash: "STRANGER", Directory: "/t/x"},
		}, nil
	}), items: db, now: func() time.Time { return at }}
	d.checkOnce(ctx)

	hist, err := db.History(ctx, "BACK")
	require.NoError(t, err)
	require.Len(t, hist, 2)
	assert.True(t, hist[0].RemovedAt.IsZero())
	assert.Equal(t, "/t/movies/back", hist[0].SaveDir)
	assert.Equal(t, itemsdb.SourceManual, hist[0].Source)
	assert.Equal(t, at.Unix(), hist[0].EnqueuedAt.Unix())

	stranger, err := db.History(ctx, "STRANGER")
	require.NoError(t, err)
	assert.Empty(t, stranger, "torrents seedctl never enqueued stay untracked")
	d.checkOnce(ctx)
	hist, err = db.History(ctx, "BACK")
	require.NoError(t, err)
	assert.Len(t, hist, 2, "idempotent")
}

// re-enqueueing something rtorrent already has, while seedctl thinks it was
// removed, records the round instead of answering "nothing to do" forever.
func TestPostTorrent_PresentButClosedRoundIsReopened(t *testing.T) {
	ctx := context.Background()
	hash := "DEADBEEF" + strings.Repeat("0", 32)
	db := completionsDB(t, hash)
	require.NoError(t, db.MarkRemoved(ctx, hash, time.Now()))
	h := newHandler(&stubClient{
		status: func(string) (api.TorrentStatus, error) { return api.TorrentStatus{InfoHash: hash}, nil },
		load:   func([]byte, string, string) (string, error) { t.Fatal("must not load"); return "", nil },
	}, db, nil, nil)

	out := postTorrentAs(t, h, hash, api.EnqueueSourceManual)
	assert.False(t, out.Added)
	rows, _, err := db.List(ctx, itemsdb.ListQuery{EnqueuedFilter: itemsdb.FilterEnqueued, InfoHash: hash, Limit: 5})
	require.NoError(t, err)
	_ = rows
	active, err := db.ActiveHashes(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{hash}, active)
}

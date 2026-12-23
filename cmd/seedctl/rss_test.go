package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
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

func TestRSSRemoteEnqueue(t *testing.T) {
	_, db := newTestItemsHandler(t)
	now := time.Now()
	require.NoError(t, db.Upsert(t.Context(), []itemsdb.Item{{FeedName: "test", Title: "entry", GUID: "private", Link: "https://tracker.invalid/example", FirstSeenAt: now, LastSeenAt: now}}))
	const torrent = "d4:infod6:lengthi1e4:name1:x12:piece lengthi16384e6:pieces20:12345678901234567890ee"
	root := t.TempDir()
	h := newHandler(&stubClient{
		status: func(string) (api.TorrentStatus, error) { return api.TorrentStatus{}, rtorrent.ErrNotFound },
		load: func(data []byte, hash, dir string) (string, error) {
			assert.Equal(t, torrent, string(data))
			assert.Equal(t, root, dir)
			return hash, nil
		},
	}, db, nil, map[string]string{"tv": root})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	call := func(method, path, body string, phone bool) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		if phone {
			r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{Subject: pkix.Name{CommonName: "ios-test"}}}}
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	require.Equal(t, 403, call("GET", "/v1/fetch/next", "", true).Code)
	require.Equal(t, 403, call("POST", "/v1/fetch/abc", "", true).Code)
	require.Equal(t, 404, call("POST", "/v1/items/888/enqueue", "", true).Code)
	require.Equal(t, 400, call("POST", "/v1/items/1/enqueue?root=tv&sub=..", "", true).Code)
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() { result <- call("POST", "/v1/items/1/enqueue?root=tv", "", true) }()
	job := call("GET", "/v1/fetch/next", "", false)
	require.Equal(t, 200, job.Code)
	var payload struct{ ID, Feed, Link string }
	require.NoError(t, json.Unmarshal(job.Body.Bytes(), &payload))
	require.Equal(t, "test", payload.Feed)
	require.Equal(t, "https://tracker.invalid/example", payload.Link)
	require.NotEmpty(t, payload.ID)
	require.Equal(t, 204, call("POST", "/v1/fetch/"+payload.ID, torrent, false).Code)
	w := <-result
	require.Equal(t, 200, w.Code)
	assert.Contains(t, w.Body.String(), `"added":true`)
	assert.NotContains(t, w.Body.String(), "tracker")
	assert.Equal(t, 404, call("POST", "/v1/fetch/"+payload.ID, torrent, false).Code)
	rows, _, err := db.List(ctx, itemsdb.ListQuery{EnqueuedFilter: itemsdb.FilterEnqueued})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, itemsdb.SourceManual, rows[0].EnqueueSource)
	assert.Equal(t, root, rows[0].EnqueueSaveDir)
	assert.Len(t, rows[0].InfoHash, 40)
}

func TestSourceFilter(t *testing.T) {
	_, db := newTestItemsHandler(t)
	for _, name := range []string{"tv", "movies", "other"} {
		require.NoError(t, db.Upsert(t.Context(), []itemsdb.Item{{Title: "release " + name, FeedName: name, GUID: "1", FirstSeenAt: time.Now(), LastSeenAt: time.Now()}}))
	}
	h := newHandler(&stubClient{}, db, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	reg := httptest.NewRequestWithContext(ctx, "POST", "/v1/fetch/next", strings.NewReader(`{"tv":"https://one.invalid/rss","movies":"https://one.invalid/rss","other":"https://two.invalid"}`))
	h.ServeHTTP(httptest.NewRecorder(), reg)
	req := httptest.NewRequest("GET", "/v1/items?source=https%3A%2F%2Fone.invalid%2Frss&limit=1&q=release", nil)
	req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{Subject: pkix.Name{CommonName: "ios-test"}}}}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	require.Equal(t, 200, w.Code)
	var page api.ItemsListResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
	assert.Equal(t, 2, page.Total)
	require.Len(t, page.Items, 1)
	assert.NotEqual(t, "other", page.Items[0].FeedName)
	assert.Len(t, page.Sources, 3)
}

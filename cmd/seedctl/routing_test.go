package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/atomicstack/torrent-manager/internal/api"
	"github.com/atomicstack/torrent-manager/internal/itemsdb"
	"github.com/atomicstack/torrent-manager/internal/rtorrent"
	"github.com/stretchr/testify/require"
)

func TestPhoneRouting(t *testing.T) {
	_, db := newTestItemsHandler(t)
	now := time.Now()
	require.NoError(t, db.Upsert(t.Context(), []itemsdb.Item{{Title: "Example.S03E01", FeedName: "one", MatchedRule: "Example", GUID: "secret", Link: "https://tracker.invalid/secret", FirstSeenAt: now, LastSeenAt: now}}))
	tv := t.TempDir()
	var loaded string
	h := newHandler(&stubClient{
		status: func(string) (api.TorrentStatus, error) { return api.TorrentStatus{}, rtorrent.ErrNotFound },
		load:   func(data []byte, hash, dir string) (string, error) { loaded = dir; return hash, nil },
	}, db, nil, map[string]string{"tv": tv, "movies": t.TempDir()})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	call := func(method, path, data string, phone bool) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(data))
		if phone {
			r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{Subject: pkix.Name{CommonName: "ios-test"}}}}
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	t.Run("catalog", func(t *testing.T) {
		stopped, stop := context.WithCancel(ctx)
		stop()
		req := httptest.NewRequestWithContext(stopped, "POST", "/v1/fetch/next?catalog=1", strings.NewReader(`{"sources":{"one":"https://tracker.invalid/rss"},"categories":{"one":"tv"},"shows":{"Example":"example.show"}}`))
		h.ServeHTTP(httptest.NewRecorder(), req)
		w := call("GET", "/v1/items", "", true)
		require.Contains(t, w.Body.String(), `"roots":["movies","tv"]`)
		require.Contains(t, w.Body.String(), `"category":"tv"`)
		require.Contains(t, w.Body.String(), `"show_dir":"example.show"`)
		require.NotContains(t, w.Body.String(), "secret")
	})
	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(tv, "link")))
	for _, q := range []string{"root=movies&sub=one", "root=tv&sub=../escape", "root=tv&sub=bad%20name", "root=tv&sub=one/season-1", "root=tv&sub=one/season3/extra", "root=tv&sub=link/season3"} {
		require.Equal(t, 400, call("POST", "/v1/items/1/enqueue?create=1&"+q, "", true).Code, q)
	}
	require.Equal(t, 400, call("POST", "/v1/import?root=tv&sub=example.show/season3&create=1", "", true).Code)
	const body = "d4:infod6:lengthi1e4:name1:x12:piece lengthi16384e6:pieces20:12345678901234567890ee"
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() { result <- call("POST", "/v1/items/1/layout", "", true) }()
	job := call("GET", "/v1/fetch/next", "", false)
	var payload api.FetchRequest
	require.NoError(t, json.Unmarshal(job.Body.Bytes(), &payload))
	require.Equal(t, 204, call("POST", "/v1/fetch/"+payload.ID, body, false).Code)
	preview := <-result
	require.Equal(t, 200, preview.Code)
	require.JSONEq(t, `{"name":"x","single_file":true,"files":["x"]}`, preview.Body.String())
	require.Empty(t, loaded)
	require.NoDirExists(t, filepath.Join(tv, "example.show"))
	w := call("POST", "/v1/items/1/enqueue?root=tv&sub=example.show/season3&create=1", "", true)
	require.Equal(t, 200, w.Code)
	require.Equal(t, filepath.Join(tv, "example.show", "season3"), loaded)
	require.DirExists(t, loaded)
}

package main

import (
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/atomicstack/torrent-manager/internal/api"
	"github.com/atomicstack/torrent-manager/internal/itemsdb"
	"github.com/atomicstack/torrent-manager/internal/rtorrent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type remoteStub struct {
	*stubClient
	calls []string
}

func (s *remoteStub) SetRunning(hash string, running bool) error {
	action := "stop"
	if running {
		action = "start"
	}
	s.calls = append(s.calls, action+" "+hash)
	return nil
}

func TestTransferControl(t *testing.T) {
	c := &remoteStub{stubClient: &stubClient{}}
	h := newHandler(c, nil, nil, nil)
	hash := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name, method, path string
		code               int
	}{
		{"start", "POST", hash + "/start", 204},
		{"stop", "POST", hash + "/stop", 204},
		{"read only", "GET", hash + "/stop", 405},
		{"unknown command", "POST", hash + "/erase", 404},
		{"invalid target", "POST", strings.Repeat("x", 40) + "/stop", 400},
		{"short target", "POST", "ab/start", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(tc.method, "/v1/torrents/"+tc.path, nil))
			assert.Equal(t, tc.code, w.Code)
		})
	}
	assert.Equal(t, []string{"start " + strings.ToUpper(hash), "stop " + strings.ToUpper(hash)}, c.calls)
}

func TestManualImport(t *testing.T) {
	_, db := newTestItemsHandler(t)
	const torrent = "d4:infod6:lengthi1e4:name1:x12:piece lengthi16384e6:pieces20:12345678901234567890ee"
	var loaded string
	h := newHandler(&stubClient{
		status: func(hash string) (api.TorrentStatus, error) {
			if hash == loaded {
				return api.TorrentStatus{}, nil
			}
			return api.TorrentStatus{}, rtorrent.ErrNotFound
		},
		load: func(data []byte, hash, dir string) (string, error) {
			require.Equal(t, torrent, string(data))
			require.Len(t, hash, 40)
			require.Empty(t, loaded)
			loaded = hash
			return hash, nil
		},
	}, db, nil, nil)
	for _, tc := range []struct {
		name, body string
		code       int
		want       string
	}{
		{"malformed", "invalid", 400, ""},
		{"missing info", "de", 400, ""},
		{"oversized", strings.Repeat("x", (8<<20)+1), 413, ""},
		{"new", torrent, 200, `"added":true`},
		{"duplicate", torrent, 200, `"added":false`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/import", strings.NewReader(tc.body)))
			require.Equal(t, tc.code, w.Code)
			assert.Contains(t, w.Body.String(), tc.want)
		})
	}
}

func (*stubClient) SetRunning(string, bool) error { panic("unexpected transfer control") }
func (*stubClient) Transfers() ([]api.Transfer, error) {
	return []api.Transfer{{Hash: "ABC", Running: true}}, nil
}

func TestTransfers(t *testing.T) {
	h := newHandler(&stubClient{}, nil, nil, map[string]string{"tv": "/data/tv", "disabled": "", "movies": "/data/movies"})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/v1/transfers", nil))
	require.Equal(t, 200, w.Code)
	assert.Contains(t, w.Body.String(), `"roots":["movies","tv"]`)
	assert.Contains(t, w.Body.String(), `"running":true`)
}

func TestPhoneScope(t *testing.T) {
	h, db := newTestItemsHandler(t)
	require.NoError(t, db.Upsert(t.Context(), []itemsdb.Item{{FeedName: "one", FirstSeenAt: time.Now(), LastSeenAt: time.Now(), Title: "example", GUID: "private-guid", Link: "https://private.invalid/"}}))
	for _, tc := range []struct {
		name, method, path string
		code               int
	}{
		{"no restart", "POST", "/v1/admin/restart", 403},
		{"no export", "GET", "/v1/items/export", 403},
		{"no upsert", "POST", "/v1/items", 403},
		{"no raw upload", "POST", "/v1/torrents", 403},
		{"safe listing", "GET", "/v1/items", 200},
		{"no traversal", "POST", "/v1/import?root=tv&sub=..", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, nil)
			r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{Subject: pkix.Name{CommonName: "ios-test"}}}}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			assert.Equal(t, tc.code, w.Code)
			if tc.path == "/v1/items" && tc.method == "GET" {
				assert.Contains(t, w.Body.String(), "example")
				assert.NotContains(t, w.Body.String(), "private")
			}
		})
	}
}

func TestPhoneSymlink(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(root, "outside")))
	h := newHandler(&stubClient{}, nil, nil, map[string]string{"tv": root})
	r := httptest.NewRequest("GET", "/v1/dirs?root=tv&sub=outside", nil)
	r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{Subject: pkix.Name{CommonName: "ios-test"}}}}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	assert.Equal(t, 400, w.Code)
}

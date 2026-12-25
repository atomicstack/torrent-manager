package main

import (
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/atomicstack/torrent-manager/internal/api"
	"github.com/atomicstack/torrent-manager/internal/itemsdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fsStat struct {
	total, free uint64
	err         error
}

func stubMonitor(stats map[string]fsStat, paths ...string) *diskMonitor {
	return &diskMonitor{
		paths: paths,
		statfs: func(p string) (uint64, uint64, error) {
			s := stats[p]
			return s.total, s.free, s.err
		},
		now: func() time.Time { return time.Unix(1700000000, 0) },
	}
}

func TestDiskMonitor_UnsampledHasNoReading(t *testing.T) {
	_, ok := stubMonitor(nil, "/a").current()
	assert.False(t, ok)
}

func TestDiskMonitor_PicksLeastFree(t *testing.T) {
	m := stubMonitor(map[string]fsStat{"/a": {total: 100, free: 50}, "/b": {total: 200, free: 10}}, "/a", "/b")
	m.sample()
	got, ok := m.current()
	require.True(t, ok)
	assert.Equal(t, api.DiskUsage{TotalBytes: 200, FreeBytes: 10, CheckedAt: 1700000000}, got)
}

func TestDiskMonitor_SkipsFailingPath(t *testing.T) {
	m := stubMonitor(map[string]fsStat{"/a": {err: errors.New("gone")}, "/b": {total: 100, free: 10}}, "/a", "/b")
	m.sample()
	got, ok := m.current()
	require.True(t, ok)
	assert.Equal(t, int64(10), got.FreeBytes)
}

func TestDiskMonitor_AllFailKeepsLast(t *testing.T) {
	stats := map[string]fsStat{"/a": {total: 100, free: 50}}
	m := stubMonitor(stats, "/a")
	m.sample()
	stats["/a"] = fsStat{err: errors.New("gone")}
	m.now = func() time.Time { return time.Unix(1700000999, 0) }
	m.sample()
	got, ok := m.current()
	require.True(t, ok)
	assert.Equal(t, api.DiskUsage{TotalBytes: 100, FreeBytes: 50, CheckedAt: 1700000000}, got)
}

func TestStatfsBytes_RealDir(t *testing.T) {
	total, free, err := statfsBytes(t.TempDir())
	require.NoError(t, err)
	assert.Positive(t, total)
	assert.LessOrEqual(t, free, total)
	_, _, err = statfsBytes(filepath.Join(t.TempDir(), "missing"))
	assert.Error(t, err)
}

func TestDiskRoute(t *testing.T) {
	db, err := itemsdb.Open(filepath.Join(t.TempDir(), "items.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	m := stubMonitor(map[string]fsStat{"/a": {total: 100, free: 10}}, "/a")
	h := newHandlerWithHub(&stubClient{}, db, nil, nil, newCompletionHub(), m)
	get := func(phone bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/v1/disk", nil)
		if phone {
			r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{Subject: pkix.Name{CommonName: "ios-test"}}}}
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	assert.Equal(t, 503, get(false).Code, "no sample yet")

	m.sample()
	for _, phone := range []bool{false, true} {
		w := get(phone)
		require.Equal(t, 200, w.Code, "phone=%v", phone)
		var got api.DiskUsage
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		assert.Equal(t, api.DiskUsage{TotalBytes: 100, FreeBytes: 10, CheckedAt: 1700000000}, got)
	}

	// a handler built without a monitor (tests, odd configs) answers 503 too.
	bare := newHandler(&stubClient{}, db, nil, nil)
	w := httptest.NewRecorder()
	bare.ServeHTTP(w, httptest.NewRequest("GET", "/v1/disk", nil))
	assert.Equal(t, 503, w.Code)
}

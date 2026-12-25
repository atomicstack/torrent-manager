package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/atomicstack/torrent-manager/internal/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	gib = int64(1) << 30
	tib = int64(1) << 40
)

func TestDiskView_Levels(t *testing.T) {
	now := time.Unix(1700000000, 0)
	for _, tc := range []struct {
		free  int64
		level string
	}{
		{200 * gib, "ok"},
		{100 * gib, "ok"},
		{100*gib - 1, "warn"},
		{50 * gib, "warn"},
		{25 * gib, "warn"},
		{25*gib - 1, "crit"},
		{4 * gib, "crit"},
		{0, "crit"},
	} {
		bar, ok := diskView(api.DiskUsage{TotalBytes: 9 * tib, FreeBytes: tc.free, CheckedAt: now.Unix()}, now)
		require.True(t, ok, "free=%d", tc.free)
		assert.Equal(t, tc.level, bar.Level, "free=%d", tc.free)
	}
}

func TestDiskView_NearlyFullDisk(t *testing.T) {
	now := time.Unix(1700000000, 0)
	bar, ok := diskView(api.DiskUsage{TotalBytes: 9 * tib, FreeBytes: 4 * gib, CheckedAt: now.Unix()}, now)
	require.True(t, ok)
	assert.GreaterOrEqual(t, bar.UsedPct, 99)
	assert.LessOrEqual(t, bar.UsedPct, 100)
	assert.Equal(t, "4.00 GiB", bar.Free)
}

func TestDiskView_StaleOrBroken(t *testing.T) {
	now := time.Unix(1700000000, 0)
	fresh := now.Unix()

	_, ok := diskView(api.DiskUsage{TotalBytes: tib, FreeBytes: gib, CheckedAt: now.Add(-6 * time.Minute).Unix()}, now)
	assert.False(t, ok, "reading older than 5 minutes is hidden")

	_, ok = diskView(api.DiskUsage{TotalBytes: tib, FreeBytes: gib, CheckedAt: now.Add(-4 * time.Minute).Unix()}, now)
	assert.True(t, ok, "reading younger than 5 minutes is shown")

	_, ok = diskView(api.DiskUsage{TotalBytes: 0, FreeBytes: 0, CheckedAt: fresh}, now)
	assert.False(t, ok, "zero-size filesystem is hidden")

	bar, ok := diskView(api.DiskUsage{TotalBytes: gib, FreeBytes: 2 * gib, CheckedAt: fresh}, now)
	require.True(t, ok)
	assert.Equal(t, 0, bar.UsedPct, "free > total clamps to 0% used")

	bar, ok = diskView(api.DiskUsage{TotalBytes: gib, FreeBytes: -5, CheckedAt: fresh}, now)
	require.True(t, ok)
	assert.Equal(t, 100, bar.UsedPct, "negative free clamps to 100% used")
}

func TestAPIDisk_RendersBar(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v1/disk", r.URL.Path)
		_ = json.NewEncoder(w).Encode(api.DiskUsage{TotalBytes: 9 * tib, FreeBytes: 4 * gib, CheckedAt: time.Now().Unix()})
	}))
	defer stub.Close()
	mux := muxFor(t, stub.URL, stub.Client(), nil)

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/disk", nil))
	require.Equal(t, 200, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, "disk-crit")
	assert.Contains(t, body, "4.00 GiB free")
	assert.Contains(t, body, "width:99%")
}

func TestAPIDisk_EmptyWhenSeedctlHasNoReading(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"503":               func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no disk reading yet", 503) },
		"404 (old seedctl)": func(w http.ResponseWriter, _ *http.Request) { http.NotFound(w, nil) },
		"stale": func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(api.DiskUsage{TotalBytes: tib, FreeBytes: gib, CheckedAt: time.Now().Add(-time.Hour).Unix()})
		},
	} {
		stub := httptest.NewServer(handler)
		mux := muxFor(t, stub.URL, stub.Client(), nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/disk", nil))
		assert.Equal(t, 200, w.Code, name)
		assert.Empty(t, w.Body.String(), name)
		stub.Close()
	}
}

func TestLayout_HasDiskPlaceholder(t *testing.T) {
	mux := muxFor(t, "http://127.0.0.1:1", http.DefaultClient, nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	require.Equal(t, 200, w.Code)
	assert.Contains(t, w.Body.String(), `hx-get="/api/disk"`)
}

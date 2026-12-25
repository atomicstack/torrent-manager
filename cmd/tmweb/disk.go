package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/atomicstack/torrent-manager/internal/api"
	"github.com/atomicstack/torrent-manager/internal/torrent"
)

// thresholds are on free bytes, not percent: the seedbox disk is ~9 TiB and
// normally sits near 99% full, so "97% used" still means hundreds of GiB.
const (
	diskWarnFree = 100 << 30 // amber below 100 GiB free
	diskCritFree = 25 << 30  // red below 25 GiB free
	// diskStaleAfter hides a reading seedctl stopped refreshing, rather than
	// presenting old numbers as current.
	diskStaleAfter = 5 * time.Minute
)

// diskBar feeds _disk.html.
type diskBar struct {
	UsedPct int    // 0-100, clamped
	Free    string // e.g. "4.00 GiB"
	Level   string // ok | warn | crit
}

// diskView turns a seedctl reading into what the header shows. ok is false
// when there is nothing trustworthy to show (stale or zero-size reading).
func diskView(d api.DiskUsage, now time.Time) (diskBar, bool) {
	if d.TotalBytes <= 0 || now.Sub(time.Unix(d.CheckedAt, 0)) > diskStaleAfter {
		return diskBar{}, false
	}
	free := min(max(d.FreeBytes, 0), d.TotalBytes)
	level := "ok"
	switch {
	case free < diskCritFree:
		level = "crit"
	case free < diskWarnFree:
		level = "warn"
	}
	return diskBar{
		UsedPct: int((d.TotalBytes - free) * 100 / d.TotalBytes),
		Free:    torrent.HumanBytes(free),
		Level:   level,
	}, true
}

// Disk calls GET /v1/disk. seedctl answers 503 until its first sample.
func (s *Seedctl) Disk(ctx context.Context) (api.DiskUsage, error) {
	u := s.base + "/v1/disk"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return api.DiskUsage{}, fmt.Errorf("seedctl GET %s: build request: %w", u, err)
	}
	resp, err := s.hc.Do(req)
	if err != nil {
		return api.DiskUsage{}, fmt.Errorf("seedctl GET %s: %w", u, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return api.DiskUsage{}, fmt.Errorf("seedctl GET %s: status %d", u, resp.StatusCode)
	}
	var out api.DiskUsage
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return api.DiskUsage{}, fmt.Errorf("seedctl GET %s: decode: %w", u, err)
	}
	return out, nil
}

// disk renders the header's disk bar fragment. The header polls it via htmx,
// so page loads never wait on seedctl. Any failure renders an empty 200: the
// bar disappears instead of showing an error in the page chrome.
func (h *handler) disk(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	d, err := h.seedctl.Disk(ctx)
	if err != nil {
		slog.Debug("disk_fetch", "err", err)
		return
	}
	bar, ok := diskView(d, time.Now())
	if !ok {
		return
	}
	if err := h.r.disk.Execute(w, bar); err != nil {
		slog.Error("render_disk", "err", err)
	}
}

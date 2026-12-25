package main

import (
	"context"
	"log/slog"
	"net/http"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/atomicstack/torrent-manager/internal/api"
)

// diskPollInterval is how often seedctl re-reads filesystem usage. statfs is
// a single cheap syscall per path, so a minute keeps the bar fresh for free.
const diskPollInterval = 60 * time.Second

// diskMonitor keeps the latest usage reading for the filesystems seedctl
// depends on (download roots + the items db). A full disk takes both
// rtorrent and the sqlite index down, so when the paths span several
// filesystems the one with the least free space is what gets reported.
type diskMonitor struct {
	paths  []string
	statfs func(path string) (total, free uint64, err error)
	now    func() time.Time
	cur    atomic.Pointer[api.DiskUsage]
}

func newDiskMonitor(paths []string) *diskMonitor {
	return &diskMonitor{paths: paths, statfs: statfsBytes, now: time.Now}
}

// statfsBytes reports the size of the filesystem holding path and the bytes
// an unprivileged process can still write to it (bavail, not bfree).
func statfsBytes(path string) (total, free uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	bsize := uint64(st.Bsize)
	return uint64(st.Blocks) * bsize, uint64(st.Bavail) * bsize, nil
}

// sample reads every path and stores the tightest reading. Paths that fail
// are skipped; if all fail the previous reading stays, with its old
// checked_at, so clients can see it going stale.
func (m *diskMonitor) sample() {
	var best *api.DiskUsage
	for _, p := range m.paths {
		total, free, err := m.statfs(p)
		if err != nil {
			slog.Warn("disk_statfs", "path", p, "err", err)
			continue
		}
		if best == nil || int64(free) < best.FreeBytes {
			best = &api.DiskUsage{TotalBytes: int64(total), FreeBytes: int64(free)}
		}
	}
	if best == nil {
		return
	}
	best.CheckedAt = m.now().Unix()
	m.cur.Store(best)
}

// run samples immediately, then every interval until ctx is done.
func (m *diskMonitor) run(ctx context.Context, every time.Duration) {
	m.sample()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.sample()
		}
	}
}

func (m *diskMonitor) current() (api.DiskUsage, bool) {
	if m == nil {
		return api.DiskUsage{}, false
	}
	d := m.cur.Load()
	if d == nil {
		return api.DiskUsage{}, false
	}
	return *d, true
}

func (h *handler) diskUsage(w http.ResponseWriter, _ *http.Request) {
	d, ok := h.disk.current()
	if !ok {
		http.Error(w, "no disk reading yet", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

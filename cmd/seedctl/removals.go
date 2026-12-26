package main

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/atomicstack/torrent-manager/internal/api"
	"github.com/atomicstack/torrent-manager/internal/itemsdb"
)

// download history: every enqueue is one round in itemsdb's enqueues table,
// open while rtorrent has the torrent. the removal detector closes a round
// once the torrent is gone, which is what makes the item available again
// and lets a later re-enqueue start a new round instead of overwriting.

const (
	// removalPollInterval is how often open rounds are compared with
	// rtorrent's torrent list: one multicall per tick.
	removalPollInterval = 60 * time.Second
	// removalMisses is how many consecutive checks a hash must be missing
	// before its round is closed. two, so a torrent loaded between reading
	// the open rounds and listing rtorrent is never mistaken for a removal.
	removalMisses = 2
)

type removalDetector struct {
	c      rtorrentClient
	items  *itemsdb.DB
	now    func() time.Time
	misses map[string]int // only touched by the run goroutine
}

func (d *removalDetector) run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		d.checkOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// checkOnce closes the open round of every hash rtorrent has not listed for
// removalMisses checks in a row. a failed or empty listing is ignored: it
// means rtorrent is down or still starting, not that everything was deleted.
func (d *removalDetector) checkOnce(ctx context.Context) {
	open, err := d.items.ActiveHashes(ctx)
	if err != nil {
		slog.Error("removal_open_rounds_query", "err", err)
		return
	}
	if len(open) == 0 {
		d.misses = nil
		return
	}
	listed, err := d.c.ListTorrents()
	if err != nil {
		slog.Warn("removal_list_torrents", "err", err)
		return
	}
	if len(listed) == 0 {
		slog.Warn("removal_empty_listing_ignored", "open_rounds", len(open))
		return
	}
	present := make(map[string]struct{}, len(listed))
	for _, t := range listed {
		present[strings.ToUpper(t.Hash)] = struct{}{}
	}
	misses := make(map[string]int)
	closed := 0
	for _, h := range open {
		if _, ok := present[strings.ToUpper(h)]; ok {
			continue
		}
		n := d.misses[h] + 1
		if n < removalMisses {
			misses[h] = n
			continue
		}
		if err := d.items.MarkRemoved(ctx, h, d.now()); err != nil {
			slog.Error("removal_mark_removed", "hash", h, "err", err)
			misses[h] = n
			continue
		}
		closed++
	}
	d.misses = misses
	if closed > 0 {
		slog.Info("removal_rounds_closed", "count", closed, "open_rounds", len(open)-closed)
	}
}

// enqueueHistory serves GET /v1/enqueues?hash=: every download round of one
// info hash, newest first.
func (h *handler) enqueueHistory(w http.ResponseWriter, r *http.Request) {
	hash := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("hash")))
	if hash == "" {
		http.Error(w, "missing hash", http.StatusBadRequest)
		return
	}
	if h.items == nil {
		http.Error(w, "history unavailable", http.StatusServiceUnavailable)
		return
	}
	rounds, err := h.items.History(r.Context(), hash)
	if err != nil {
		slog.Error("enqueue_history", "hash", hash, "err", err)
		http.Error(w, "internal", http.StatusInternalServerError)
		return
	}
	out := api.EnqueueHistoryResponse{Rounds: make([]api.EnqueueRecord, 0, len(rounds))}
	for _, e := range rounds {
		rec := api.EnqueueRecord{
			ID: e.ID, InfoHash: e.InfoHash, SaveDir: e.SaveDir,
			Source: string(e.Source), EnqueuedAt: e.EnqueuedAt.Unix(),
		}
		if !e.CompletedAt.IsZero() {
			rec.CompletedAt = e.CompletedAt.Unix()
		}
		if !e.RemovedAt.IsZero() {
			rec.RemovedAt = e.RemovedAt.Unix()
		}
		out.Rounds = append(out.Rounds, rec)
	}
	writeJSON(w, http.StatusOK, out)
}

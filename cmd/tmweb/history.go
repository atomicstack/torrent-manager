// Download history in the enqueue dialogs. seedctl keeps one round per
// download of an info hash (enqueued, maybe completed, removed once rtorrent
// no longer has it); the dialogs list those rounds so a torrent that was
// downloaded and deleted is recognisable, and can be enqueued again.
package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/atomicstack/torrent-manager/internal/api"
)

// historyRow is one download round, pre-formatted for _history.html. Dates
// are utc days; SaveDir is relative to the common root like every other
// path in the dialogs. Removed is "when seedctl noticed", which for rounds
// that were already stale when history tracking started is that start date.
type historyRow struct {
	Enqueued  string
	Source    string
	SaveDir   string
	Completed string // empty when the round never finished (or predates tracking)
	Removed   string // empty while Open
	Open      bool   // rtorrent still has the torrent
}

// enqueueRounds fetches the rounds for an item that has any. History is
// decoration: a failure is logged and the dialog renders without the list.
func (h *handler) enqueueRounds(ctx context.Context, it api.ItemRecord) []api.EnqueueRecord {
	if it.InfoHash == "" || (!it.Enqueued && it.Downloads == 0) {
		return nil
	}
	rounds, err := h.seedctl.EnqueueHistory(ctx, it.InfoHash)
	if err != nil {
		slog.Warn("enqueue_history_failed", "hash", it.InfoHash, "err", err)
		return nil
	}
	return rounds
}

func (h *handler) historyRows(rounds []api.EnqueueRecord) []historyRow {
	out := make([]historyRow, 0, len(rounds))
	for _, r := range rounds {
		out = append(out, historyRow{
			Enqueued:  utcDay(r.EnqueuedAt),
			Source:    r.Source,
			SaveDir:   h.stripPrefix(r.SaveDir),
			Completed: utcDay(r.CompletedAt),
			Removed:   utcDay(r.RemovedAt),
			Open:      r.RemovedAt == 0,
		})
	}
	return out
}

// previousSaveDir is where a removed item lived in its latest round, or ""
// when it is enqueued now, was never downloaded, or that round had no
// explicit save dir.
func previousSaveDir(it api.ItemRecord, rounds []api.EnqueueRecord) string {
	if it.Enqueued || len(rounds) == 0 || rounds[0].RemovedAt == 0 {
		return ""
	}
	return rounds[0].SaveDir
}

func utcDay(ts int64) string {
	if ts == 0 {
		return ""
	}
	return time.Unix(ts, 0).UTC().Format("2006-01-02")
}

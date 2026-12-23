package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/atomicstack/torrent-manager/internal/api"
	"github.com/atomicstack/torrent-manager/internal/itemsdb"
	"github.com/atomicstack/torrent-manager/internal/torrent"
)

// tmweb waits on an outbound mTLS request. The phone never sees the link,
// and a disconnected or expired request cannot enqueue a late reply.
type fetchRelay struct {
	sources atomic.Pointer[map[string]string] // immutable snapshot from tmweb
	next    chan api.FetchRequest
	replies sync.Map // random request ID -> buffered chan []byte
}

func (f *fetchRelay) nextFetch(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var sources map[string]string
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10)).Decode(&sources); err != nil {
			http.Error(w, "invalid source list", 400)
			return
		}
		f.sources.Store(&sources)
	}
	select {
	case <-r.Context().Done():
	case <-time.After(25 * time.Second):
		w.WriteHeader(http.StatusNoContent)
	case job := <-f.next:
		writeJSON(w, http.StatusOK, job)
	}
}

func (f *fetchRelay) finishFetch(w http.ResponseWriter, r *http.Request) {
	ch, ok := f.replies.LoadAndDelete(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
	if err != nil {
		body = nil
	}
	ch.(chan []byte) <- body
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) enqueueItem(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid item", 400)
		return
	}
	dir, ok := h.destination(r)
	if !ok {
		http.Error(w, "invalid destination", 400)
		return
	}
	rows, _, err := h.items.List(r.Context(), itemsdb.ListQuery{ID: id, EnqueuedFilter: itemsdb.FilterAll, Limit: 1})
	if err != nil {
		http.Error(w, "item lookup failed", 500)
		return
	}
	if len(rows) != 1 {
		http.NotFound(w, r)
		return
	}
	item := rows[0]
	if item.Enqueued {
		writeJSON(w, 200, api.AddTorrentResponse{InfoHash: item.InfoHash})
		return
	}
	if item.Link == "" {
		http.Error(w, "missing torrent link", 422)
		return
	}

	job := api.FetchRequest{ID: rand.Text(), Feed: item.FeedName, Link: item.Link}
	reply := make(chan []byte, 1)
	h.fetch.replies.Store(job.ID, reply)
	defer h.fetch.replies.Delete(job.ID)
	select {
	case <-r.Context().Done():
		return
	case <-time.After(5 * time.Second):
		http.Error(w, "tmweb unavailable", 503)
		return
	case h.fetch.next <- job:
	}
	select {
	case <-r.Context().Done():
		return
	case <-time.After(32 * time.Second):
		http.Error(w, "tracker timeout", 504)
		return
	case data := <-reply:
		if r.Context().Err() != nil {
			return
		}
		h.addFile(w, r, data, dir, &item)
	}
}

func (h *handler) saveFeedMeta(ctx context.Context, item *itemsdb.Item, hash string, data []byte) error {
	meta, err := torrent.Parse(data)
	if err != nil {
		return err
	}
	return h.items.SetMeta(ctx, api.ItemMetaRequest{FeedName: item.FeedName, GUID: item.GUID, InfoHash: strings.ToUpper(hash), TotalBytes: meta.TotalBytes, FileCount: meta.FileCount, DirCount: meta.DirCount()})
}

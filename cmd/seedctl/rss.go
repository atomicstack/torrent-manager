package main

import (
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/atomicstack/torrent-manager/internal/api"
	"github.com/atomicstack/torrent-manager/internal/itemsdb"
)

// tmweb waits on an outbound mTLS request. The phone never sees the link,
// and a disconnected or expired request cannot enqueue a late reply.
type fetchRelay struct {
	preview atomic.Pointer[previewFile]
	catalog atomic.Pointer[api.FeedCatalog] // immutable snapshot from tmweb
	next    chan api.FetchRequest
	replies sync.Map // random request ID -> buffered chan []byte
}

func (f *fetchRelay) nextFetch(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var catalog api.FeedCatalog
		var target any = &catalog.Sources // legacy tmweb sends a plain source map
		if r.URL.Query().Get("catalog") == "1" {
			target = &catalog
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10)).Decode(target); err != nil {
			http.Error(w, "invalid source list", 400)
			return
		}
		f.catalog.Store(&catalog)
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

// Keep at most one preview (8 MiB max) so confirming a release normally
// reuses the already validated .torrent without a second tracker request.
type previewFile struct {
	id      int64
	link    string
	data    []byte
	expires time.Time
}

func (h *handler) feedItem(w http.ResponseWriter, r *http.Request, preview bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid item", 400)
		return
	}
	var dir string
	if !preview {
		var ok bool
		dir, ok = h.destination(r, true)
		if !ok {
			http.Error(w, "invalid destination", 400)
			return
		}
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
	if !preview && r.URL.Query().Get("create") == "1" {
		catalog := h.fetch.catalog.Load()
		if catalog == nil || catalog.Categories[item.FeedName] != "tv" {
			http.Error(w, "TV feed required", 400)
			return
		}
	}
	if item.Enqueued && !preview {
		writeJSON(w, 200, api.AddTorrentResponse{InfoHash: item.InfoHash})
		return
	}
	if item.Link == "" {
		http.Error(w, "missing torrent link", 422)
		return
	}

	if cached := h.fetch.preview.Load(); cached != nil && cached.id == id && cached.link == item.Link && time.Now().Before(cached.expires) {
		h.addFile(w, r, cached.data, dir, &item, preview)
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
		h.addFile(w, r, data, dir, &item, preview)
	}
}

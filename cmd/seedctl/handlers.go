// Package main runs the seedctl mtls server.
package main

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/atomicstack/torrent-manager/internal/api"
	"github.com/atomicstack/torrent-manager/internal/itemsdb"
	"github.com/atomicstack/torrent-manager/internal/rtorrent"
)

type rtorrentClient interface {
	Transfers() ([]api.Transfer, error)
	SetRunning(hash string, running bool) error
	Ping() (string, error)
	LoadTorrent(bytes []byte, knownHash, saveDir string) (string, error)
	GetStatus(hash string) (api.TorrentStatus, error)
	ListTorrents() ([]rtorrent.TorrentMetadata, error)
}

type handler struct {
	c     rtorrentClient
	items *itemsdb.DB
	// restartCh is the signal channel the /v1/admin/restart endpoint pokes when
	// a remote restart is requested. The main goroutine selects on it, does a
	// graceful srv.Shutdown(), then syscall.Execs the on-disk binary so the
	// new build takes over inside the same tmux pane.
	restartCh chan<- struct{}
	// roots maps a category name (e.g. "tv", "movies") to the absolute path
	// whose immediate subdirectories are listable via GET /v1/dirs. Nil or
	// empty map disables the endpoint — all roots respond 404.
	roots map[string]string
	// hub fans completions found by the detector out to stream subscribers.
	hub   *completionHub
	live  transferHub
	fetch fetchRelay
	// disk is the cached filesystem usage reading served at GET /v1/disk.
	// nil (tests, callers without a monitor) makes that route answer 503.
	disk *diskMonitor
}

func newHandler(c rtorrentClient, items *itemsdb.DB, restartCh chan<- struct{}, roots map[string]string) http.Handler {
	return newHandlerWithHub(c, items, restartCh, roots, newCompletionHub(), nil)
}

// newHandlerWithHub is newHandler sharing a completion hub with the detector
// goroutine main runs alongside the server.
func newHandlerWithHub(c rtorrentClient, items *itemsdb.DB, restartCh chan<- struct{}, roots map[string]string, hub *completionHub, disk *diskMonitor) http.Handler {
	mux := http.NewServeMux()
	h := &handler{c: c, items: items, restartCh: restartCh, roots: roots, hub: hub, disk: disk}
	h.fetch.next = make(chan api.FetchRequest)
	mux.HandleFunc("GET /v1/fetch/next", h.fetch.nextFetch)
	mux.HandleFunc("POST /v1/fetch/next", h.fetch.nextFetch)
	mux.HandleFunc("POST /v1/fetch/{id}", h.fetch.finishFetch)
	mux.HandleFunc("GET /healthz", h.healthz)
	h.registerRemote(mux)
	mux.HandleFunc("GET /v1/torrents", h.listTorrents)
	mux.HandleFunc("GET /v1/torrents/{hash}", h.getTorrent)
	mux.HandleFunc("POST /v1/torrents", h.postTorrent)
	mux.HandleFunc("POST /v1/items", h.upsertItems)
	mux.HandleFunc("POST /v1/items/meta", h.setItemMeta)
	mux.HandleFunc("GET /v1/items/export", h.exportItems)
	mux.HandleFunc("GET /v1/enqueues", h.enqueueHistory)
	mux.HandleFunc("GET /v1/completions/stream", h.completionStream)
	mux.HandleFunc("POST /v1/completions/ack", h.completionAck)
	mux.HandleFunc("POST /v1/admin/restart", h.adminRestart)
	phone := http.NewServeMux()
	h.registerRemote(phone)
	phone.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable to device certificates", http.StatusForbidden)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isPhone(r) {
			phone.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (h *handler) listTorrents(w http.ResponseWriter, _ *http.Request) {
	rows, err := h.c.ListTorrents()
	if err != nil {
		http.Error(w, "internal", 500)
		return
	}
	entries := make([]api.TorrentEntry, 0, len(rows))
	for _, r := range rows {
		entries = append(entries, api.TorrentEntry{Hash: r.Hash, Name: r.Name})
	}
	writeJSON(w, 200, api.TorrentListResponse{Torrents: entries})
}

func (h *handler) healthz(w http.ResponseWriter, _ *http.Request) {
	v, err := h.c.Ping()
	if err != nil {
		writeJSON(w, 503, api.HealthResponse{OK: false})
		return
	}
	writeJSON(w, 200, api.HealthResponse{OK: true, RTorrentVersion: v})
}

func (h *handler) getTorrent(w http.ResponseWriter, r *http.Request) {
	hash := strings.ToUpper(r.PathValue("hash"))
	st, err := h.c.GetStatus(hash)
	if errors.Is(err, rtorrent.ErrNotFound) {
		http.Error(w, "not found", 404)
		return
	}
	if err != nil {
		http.Error(w, "internal", 500)
		return
	}
	writeJSON(w, 200, st)
}

// isUnderAnyRoot reports whether saveDir resolves to the same path as one of
// the configured roots, or to a path nested below it. Both saveDir and each
// root are cleaned and resolved to absolute form before comparison so that
// trailing slashes, "." segments, or relative paths don't allow escape.
func isUnderAnyRoot(saveDir string, roots map[string]string) bool {
	abs, err := filepath.Abs(saveDir)
	if err != nil {
		return false
	}
	abs = filepath.Clean(abs)
	sep := string(os.PathSeparator)
	for _, root := range roots {
		if root == "" {
			continue
		}
		rootAbs, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		rootAbs = filepath.Clean(rootAbs)
		if abs == rootAbs || strings.HasPrefix(abs, rootAbs+sep) {
			return true
		}
	}
	return false
}

func (h *handler) postTorrent(w http.ResponseWriter, r *http.Request) {
	hash := strings.ToUpper(r.Header.Get("X-Info-Hash"))
	if hash == "" {
		http.Error(w, "missing X-Info-Hash header", 400)
		return
	}
	// short-circuit duplicates without reading body — saves ~1 round-trip when the
	// client neglected to check first.
	if _, err := h.c.GetStatus(hash); err == nil {
		// rtorrent has it. if the index believes it was removed (it came
		// back by another route), record that it is present again so the
		// ui stops offering to download it.
		if h.items != nil {
			if _, err := h.items.ReopenIfClosed(r.Context(), itemsdb.Enqueue{
				InfoHash:   hash,
				SaveDir:    r.Header.Get("X-Save-Directory"),
				Source:     itemsdb.ParseSource(r.Header.Get(api.HeaderEnqueueSource)),
				EnqueuedAt: time.Now(),
			}); err != nil {
				slog.Warn("reopen round", "hash", hash, "err", err)
			}
		}
		writeJSON(w, 200, api.AddTorrentResponse{InfoHash: hash, Added: false})
		return
	} else if !errors.Is(err, rtorrent.ErrNotFound) {
		http.Error(w, "internal", 500)
		return
	}
	// a torrent that was downloaded before and has since been removed is
	// only ever brought back by a person. tmgr sees the same answer as for
	// a duplicate and remembers the hash, so it stops asking.
	source := itemsdb.ParseSource(r.Header.Get(api.HeaderEnqueueSource))
	if source == itemsdb.SourceAuto && h.items != nil {
		seen, err := h.items.HasHistory(r.Context(), hash)
		if err != nil {
			slog.Error("enqueue history lookup", "hash", hash, "err", err)
			http.Error(w, "internal", 500)
			return
		}
		if seen {
			slog.Info("auto_enqueue_refused_downloaded_before", "hash", hash)
			writeJSON(w, 200, api.AddTorrentResponse{InfoHash: hash, Added: false})
			return
		}
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body", 400)
		return
	}
	saveDir := r.Header.Get("X-Save-Directory")
	// rtorrent 0.9.8 silently wedges a torrent (state=1, is_active=0, no
	// d.message) if load.raw_start_verbose is called with d.directory.set
	// pointing at a path whose parent chain doesn't exist. Once wedged,
	// only erase + re-add unsticks it. Mkdir here so rtorrent always sees
	// the dir on insert. Validate against configured roots first to keep
	// the mkdir's blast radius bounded.
	if saveDir != "" && len(h.roots) > 0 {
		if !isUnderAnyRoot(saveDir, h.roots) {
			http.Error(w, "save dir outside configured roots", 400)
			return
		}
		if isPhone(r) && r.URL.Query().Get("create") == "1" {
			// Recheck after the asynchronous tracker fetch and confine creation
			// to the open TV root even if its contents change concurrently.
			sub := r.URL.Query().Get("sub")
			root := h.roots["tv"]
			if !validTVPath(root, sub) || filepath.Join(root, sub) != saveDir {
				http.Error(w, "invalid TV destination", 400)
				return
			}
			base, err := os.OpenRoot(root)
			if err != nil {
				http.Error(w, "TV root unavailable", 500)
				return
			}
			defer base.Close()
			if err := base.MkdirAll(sub, 0o775); err != nil || !existingSubdir(root, sub) {
				http.Error(w, "could not create TV folder", 500)
				return
			}
		} else if err := os.MkdirAll(saveDir, 0o775); err != nil {
			slog.Error("mkdir save_dir", "dir", saveDir, "err", err)
			http.Error(w, "mkdir save_dir failed", 500)
			return
		}
	}
	gotHash, err := h.c.LoadTorrent(body, hash, saveDir)
	if err != nil {
		http.Error(w, "load failed", 422)
		return
	}
	h.live.notify()
	// best-effort: record enqueue history. a write failure here must not
	// fail the request — the torrent is already loaded into rtorrent.
	// X-Enqueue-Source distinguishes tmgr's rule matches ("auto") from
	// tmweb's user-driven picks ("manual"); absent or unrecognised values
	// fall back to auto (see itemsdb.ParseSource).
	if err := h.items.RecordEnqueue(r.Context(), itemsdb.Enqueue{
		InfoHash:   gotHash,
		SaveDir:    saveDir,
		Source:     source,
		EnqueuedAt: time.Now(),
	}); err != nil {
		slog.Warn("record enqueue", "hash", gotHash, "err", err)
	}
	writeJSON(w, 200, api.AddTorrentResponse{InfoHash: gotHash, Added: true})
}

func (h *handler) upsertItems(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
	var req api.ItemsUpsertRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	rows := make([]itemsdb.Item, 0, len(req.Items))
	for _, it := range req.Items {
		rows = append(rows, itemsdb.Item{
			FeedName:    it.FeedName,
			GUID:        it.GUID,
			Title:       it.Title,
			Link:        it.Link,
			InfoHash:    it.InfoHash,
			MatchedRule: it.MatchedRule,
			PublishedAt: it.PublishedAt,
			FirstSeenAt: time.Unix(it.FirstSeenAt, 0),
			LastSeenAt:  time.Unix(it.LastSeenAt, 0),
		})
	}
	if err := h.items.Upsert(r.Context(), rows); err != nil {
		slog.Error("upsert items", "err", err)
		http.Error(w, "internal", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, api.ItemsUpsertResponse{Upserted: len(rows)})
}

// parseEnqueuedFilter accepts the wire-side query-param value and returns the
// matching itemsdb constant. Unknown / empty values fall through to the zero
// value (FilterUnenqueued) so we never accidentally widen results when the
// caller sends garbage.
func parseEnqueuedFilter(s string) itemsdb.EnqueuedFilter {
	switch s {
	case string(itemsdb.FilterAll):
		return itemsdb.FilterAll
	case string(itemsdb.FilterEnqueued):
		return itemsdb.FilterEnqueued
	default:
		return itemsdb.FilterUnenqueued
	}
}

func (h *handler) listItems(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var sources map[string]string
	catalog := h.fetch.catalog.Load()
	if catalog != nil && isPhone(r) {
		sources = catalog.Sources
	}
	var feeds []string
	if source := q.Get("source"); source != "" {
		for name, label := range sources {
			if label == source {
				feeds = append(feeds, name)
			}
		}
		if len(feeds) == 0 {
			writeJSON(w, http.StatusOK, api.ItemsListResponse{Items: []api.ItemRecord{}, Sources: sources})
			return
		}
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	rows, total, err := h.items.List(r.Context(), itemsdb.ListQuery{
		Q:              q.Get("q"),
		Feed:           q.Get("feed"),
		Feeds:          feeds,
		GUID:           q.Get("guid"),
		InfoHash:       q.Get("info_hash"),
		EnqueuedFilter: parseEnqueuedFilter(q.Get("enqueued_filter")),
		SortField:      itemsdb.SortField(q.Get("sort_field")),
		SortDir:        itemsdb.SortDir(q.Get("sort_dir")),
		Limit:          limit,
		Offset:         offset,
	})
	if err != nil {
		slog.Error("list items", "err", err)
		http.Error(w, "internal", http.StatusInternalServerError)
		return
	}
	records := itemRowsToRecords(rows)
	var roots []string
	if isPhone(r) {
		roots = h.rootNames()
		// GUIDs can fall back to tracker URLs, including passkeys.
		for i := range records {
			records[i].Link, records[i].GUID = "", ""
			if catalog != nil {
				records[i].Category = catalog.Categories[records[i].FeedName]
				if records[i].Category == "tv" {
					records[i].ShowDir = catalog.Shows[records[i].MatchedRule]
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, api.ItemsListResponse{
		Items:   records,
		Total:   total,
		Sources: sources,
		Roots:   roots,
	})
}

func (h *handler) exportItems(w http.ResponseWriter, r *http.Request) {
	rows, err := h.items.Export(r.Context())
	if err != nil {
		slog.Error("export items", "err", err)
		http.Error(w, "internal", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, api.ItemsListResponse{Items: itemRowsToRecords(rows)})
}

// listDirs returns the names of immediate subdirectories under the configured
// root (skipping files and hidden entries). Used by tmweb's no-rule enqueue
// flow to feed Claude the list of show dirs already present on the seedbox.
//
//   - unknown / unconfigured root -> 404 (lets seedctl deploy without roots
//     configured and have tmweb degrade gracefully).
//   - configured root whose path doesn't exist on disk -> 200 with an empty
//     list, treating it as a fresh root the caller can drop into.
//   - optional sub=<rel/path> lists a nested dir under the root instead (used
//     by tmweb's save_dir completion to walk deeper than the first level).
//     sub must be a plain relative path — no "..", ".", empty or hidden
//     components — or the request is a 400. a sub that doesn't exist on disk
//     is a 200 with an empty list, same as a missing root.
//   - we never echo the absolute path back; only the basename of each subdir.
func (h *handler) listDirs(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("root")
	path, ok := h.roots[name]
	if !ok || path == "" {
		http.Error(w, "unknown root", http.StatusNotFound)
		return
	}
	if sub := r.URL.Query().Get("sub"); sub != "" {
		if !validSubdir(sub) || (isPhone(r) && !existingSubdir(path, sub)) {
			http.Error(w, "bad sub", http.StatusBadRequest)
			return
		}
		path = filepath.Join(path, filepath.FromSlash(sub))
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			writeJSON(w, http.StatusOK, api.DirsListResponse{Dirs: []string{}})
			return
		}
		slog.Error("list dirs", "root", name, "path", path, "err", err)
		http.Error(w, "internal", http.StatusInternalServerError)
		return
	}
	dirs := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		n := e.Name()
		if strings.HasPrefix(n, ".") {
			continue
		}
		dirs = append(dirs, n)
	}
	sort.Strings(dirs)
	writeJSON(w, http.StatusOK, api.DirsListResponse{Dirs: dirs})
}

// validSubdir reports whether sub is a plain slash-separated relative path
// whose every component is a real, non-hidden name. rejecting "..", "." and
// empty components up front keeps the join lexically inside the root.
func validSubdir(sub string) bool {
	if strings.HasPrefix(sub, "/") || strings.Contains(sub, "\\") {
		return false
	}
	for _, part := range strings.Split(sub, "/") {
		if part == "" || strings.HasPrefix(part, ".") {
			return false
		}
	}
	return true
}

func itemRowsToRecords(in []itemsdb.Item) []api.ItemRecord {
	out := make([]api.ItemRecord, 0, len(in))
	for _, it := range in {
		out = append(out, api.ItemRecord{
			ID:             it.ID,
			FeedName:       it.FeedName,
			GUID:           it.GUID,
			Title:          it.Title,
			Link:           it.Link,
			InfoHash:       it.InfoHash,
			MatchedRule:    it.MatchedRule,
			PublishedAt:    it.PublishedAt,
			FirstSeenAt:    it.FirstSeenAt.Unix(),
			LastSeenAt:     it.LastSeenAt.Unix(),
			Enqueued:       it.Enqueued,
			EnqueueSource:  string(it.EnqueueSource),
			EnqueueSaveDir: it.EnqueueSaveDir,
			Downloads:      it.Downloads,
			RemovedAt:      it.RemovedAt,
			TotalBytes:     it.TotalBytes,
			FileCount:      it.FileCount,
			DirCount:       it.DirCount,
		})
	}
	return out
}

// setItemMeta records the parsed-torrent meta for one item. Used by tmgr
// (auto-enqueue) and tmweb (manual enqueue / classify) so the next List
// returns the meta inline. No-op on the db side if the row hasn't been
// upserted yet — best-effort, never fail the caller.
func (h *handler) setItemMeta(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	var req api.ItemMetaRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if req.FeedName == "" || req.GUID == "" {
		http.Error(w, "feed_name and guid required", http.StatusBadRequest)
		return
	}
	if err := h.items.SetMeta(r.Context(), req); err != nil {
		slog.Error("set item meta", "feed", req.FeedName, "guid", req.GUID, "err", err)
		http.Error(w, "internal", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// adminRestart signals the main loop to gracefully shut down and re-exec the
// current binary in place. Returns 202 immediately; the actual exec happens
// after the response is flushed so callers see the ack. mTLS gates the route.
func (h *handler) adminRestart(w http.ResponseWriter, _ *http.Request) {
	if h.restartCh == nil {
		http.Error(w, "restart channel not wired", http.StatusInternalServerError)
		return
	}
	select {
	case h.restartCh <- struct{}{}:
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "restarting"})
	default:
		// already requested — idempotent ack.
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "restart already pending"})
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

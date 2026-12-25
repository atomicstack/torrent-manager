package main

import (
	"bytes"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/atomicstack/torrent-manager/internal/api"
	"github.com/atomicstack/torrent-manager/internal/itemsdb"
	"github.com/atomicstack/torrent-manager/internal/torrent"
)

// The TLS listener verifies the issuing CA before dispatch. Reserve ios-
// common names for device identities issued by scripts/pair-ios.sh.
func isPhone(r *http.Request) bool {
	return r.TLS != nil && len(r.TLS.PeerCertificates) > 0 && strings.HasPrefix(r.TLS.PeerCertificates[0].Subject.CommonName, "ios-")
}

func (h *handler) registerRemote(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/transfers", h.transfers)
	mux.HandleFunc("GET /v1/transfers/stream", h.transferStream)
	mux.HandleFunc("GET /v1/items", h.listItems)
	mux.HandleFunc("GET /v1/dirs", h.listDirs)
	mux.HandleFunc("GET /v1/disk", h.diskUsage)
	mux.HandleFunc("POST /v1/torrents/{hash}/start", h.setRunning(true))
	mux.HandleFunc("POST /v1/torrents/{hash}/stop", h.setRunning(false))
	mux.HandleFunc("POST /v1/import", h.importTorrent)
	mux.HandleFunc("POST /v1/items/{id}/enqueue", func(w http.ResponseWriter, r *http.Request) { h.feedItem(w, r, false) })
	mux.HandleFunc("POST /v1/items/{id}/layout", func(w http.ResponseWriter, r *http.Request) { h.feedItem(w, r, true) })
}

// Only accept existing directories the picker can list. Do not follow a
// symlink supplied in place of a directory component.
func existingSubdir(root, sub string) bool {
	for component := range strings.SplitSeq(sub, "/") {
		root = filepath.Join(root, component)
		info, err := os.Lstat(root)
		if err != nil || !info.IsDir() {
			return false
		}
	}
	return true
}

func (h *handler) transfers(w http.ResponseWriter, _ *http.Request) {
	rows, err := h.c.Transfers()
	if err != nil {
		http.Error(w, "could not read transfers", 502)
		return
	}
	writeJSON(w, 200, api.TransfersResponse{Transfers: rows, Roots: h.rootNames()})
}

func (h *handler) rootNames() []string {
	roots := make([]string, 0, len(h.roots))
	for name, path := range h.roots {
		if path != "" {
			roots = append(roots, name)
		}
	}
	sort.Strings(roots)
	return roots
}

func (h *handler) setRunning(running bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		hash := r.PathValue("hash")
		if _, err := hex.DecodeString(hash); len(hash) != 40 || err != nil {
			http.Error(w, "invalid info hash", 400)
			return
		}
		if err := h.c.SetRunning(strings.ToUpper(hash), running); err != nil {
			http.Error(w, "could not update transfer", 502)
			return
		}
		h.live.notify()
		w.WriteHeader(http.StatusNoContent)
	}
}

var (
	newShow   = regexp.MustCompile(`^[a-z0-9]+([.-][a-z0-9]+)*$`)
	newSeason = regexp.MustCompile(`^season(0|[1-9][0-9]{0,3})$`)
)

// New RSS paths are one show and optionally one season. Preserve the exact
// spelling of existing show folders. Reject links, including dangling ones.
func validTVPath(root, sub string) bool {
	if root == "" || !validSubdir(sub) {
		return false
	}
	show, season, nested := strings.Cut(sub, "/")
	if nested && !newSeason.MatchString(season) {
		return false
	}
	for i, part := range strings.Split(sub, "/") {
		root = filepath.Join(root, part)
		info, err := os.Lstat(root)
		if os.IsNotExist(err) {
			if i == 0 && (len(show) > 120 || !newShow.MatchString(show)) {
				return false
			}
		} else if err != nil || !info.IsDir() {
			return false
		}
	}
	return true
}

func (h *handler) destination(r *http.Request, rss bool) (string, bool) {
	q := r.URL.Query()
	root, sub := q.Get("root"), q.Get("sub")
	if q.Get("create") == "1" {
		if !rss || root != "tv" || !validTVPath(h.roots[root], sub) {
			return "", false
		}
		return filepath.Join(h.roots[root], sub), true
	}
	dir := ""
	if root != "" || sub != "" {
		dir = h.roots[root]
		if dir == "" || (sub != "" && (!validSubdir(sub) || !existingSubdir(dir, sub))) {
			return "", false
		}
		dir = filepath.Join(dir, sub)
	}
	return dir, true
}

// importTorrent accepts a file from an interactive client. Resolve the
// destination from server-owned roots and derive the hash from the file.
func (h *handler) importTorrent(w http.ResponseWriter, r *http.Request) {
	dir, ok := h.destination(r, false)
	if !ok {
		http.Error(w, "invalid destination", 400)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		http.Error(w, "file too large", 413)
		return
	}
	if err != nil {
		http.Error(w, "read body", 400)
		return
	}
	h.addFile(w, r, body, dir, nil, false)
}

func (h *handler) addFile(w http.ResponseWriter, r *http.Request, body []byte, dir string, item *itemsdb.Item, preview bool) {
	mi, err := metainfo.Load(bytes.NewReader(body))
	if err != nil || len(mi.InfoBytes) == 0 {
		http.Error(w, "invalid torrent", 400)
		return
	}
	if info, err := mi.UnmarshalInfo(); err != nil || info.BestName() == "" || info.PieceLength <= 0 {
		http.Error(w, "invalid torrent info", 400)
		return
	}
	hash := mi.HashInfoBytes().HexString()
	if item != nil {
		if item.InfoHash != "" && !strings.EqualFold(item.InfoHash, hash) {
			http.Error(w, "torrent does not match feed", 422)
			return
		}
		meta, err := torrent.Parse(body)
		if err != nil {
			http.Error(w, "invalid torrent layout", 422)
			return
		}
		if preview {
			sample := meta.Files[:min(30, len(meta.Files))]
			files := make([]string, 0, len(sample))
			for _, f := range sample {
				files = append(files, f.Path)
			}
			h.fetch.preview.Store(&previewFile{id: item.ID, link: item.Link, data: body, expires: time.Now().Add(5 * time.Minute)})
			writeJSON(w, 200, struct {
				Name       string   `json:"name"`
				SingleFile bool     `json:"single_file"`
				Files      []string `json:"files"`
			}{meta.Name, meta.SingleFile, files})
			return
		}
		if err := h.items.SetMeta(r.Context(), api.ItemMetaRequest{FeedName: item.FeedName, GUID: item.GUID, InfoHash: strings.ToUpper(hash), TotalBytes: meta.TotalBytes, FileCount: meta.FileCount, DirCount: meta.DirCount()}); err != nil {
			http.Error(w, "could not save torrent metadata", 500)
			return
		}
	}
	r.Header.Set("X-Info-Hash", hash)
	r.Header.Set("X-Save-Directory", dir)
	r.Header.Set(api.HeaderEnqueueSource, api.EnqueueSourceManual)
	r.Body = io.NopCloser(bytes.NewReader(body))
	h.postTorrent(w, r)
}
